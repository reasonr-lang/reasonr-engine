package kernel_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/entitycache"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
	"github.com/reasonr-lang/reasonr-engine/port/flags"
)

const cacheModel = `role admin

value Card
  title string
  n int

aggregate Note
  id uuid
  title string
  n int

  @create
  command(admin) Write(text string)
    written(text: text)

  command(admin) Retitle(text string)
    written(text: text)

  command(admin) Check(want string)
    if title != want
      notThat()
      return
    checked()

  query(admin) Show(note Note.Id) Card
    return Card(title: [note]?.title ?? "", n: [note]?.n ?? 0)

  event written(text string)
    title = text

  event checked()
    n = n + 1

  error notThat
`

// TestEntityCache: two instances over one store and hub, each with its
// entity cache (compiler plan 0058): a record read on the second is served
// from its memory; a change on the first reaches it through the feed and
// is not read stale; a command on the second that only reads a stale
// record (it raises an error) is caught by the version probe and runs
// again from the store; without the change keys the types drop it.
func TestEntityCache(t *testing.T) {
	for _, keys := range []bool{true, false} {
		t.Run(map[bool]string{true: "keys", false: "types"}[keys], func(t *testing.T) {
			flags.Override(t, port.ChangeKeys, keys)
			m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(cacheModel)}}, "m")
			if err != nil {
				t.Fatal(err)
			}
			mach, err := m.Build(reasonr.Options{Test: true})
			if err != nil {
				t.Fatal(err)
			}
			programs := kernel.NewPrograms()
			programs.Set(tenant, mach)
			store := memory.NewStore(programs)
			hub := memory.NewHub(false)
			var caches []*entitycache.Cache
			server := func() *httptest.Server {
				c := entitycache.New(1 << 20)
				caches = append(caches, c)
				k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: hub, Changes: hub, Cache: c,
					Clock: memory.NewClock(memory.DefaultNow)})
				if err != nil {
					t.Fatal(err)
				}
				return httptest.NewServer(httpapi.New(k, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}}, httpapi.Options{AllPublic: true}).Handler())
			}
			one, two := server(), server()
			defer one.Close()
			defer two.Close()
			do := func(srv *httptest.Server, method, path, body string) (int, string) {
				t.Helper()
				req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
				req.Header.Set("Authorization", "Test role=admin")
				req.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(resp.Body)
				return resp.StatusCode, string(b)
			}
			const note = "/api/Note/33333333-3333-3333-3333-333333333333"
			if code, body := do(one, "POST", note+"/Write", `{"text":"a"}`); code != 200 {
				t.Fatalf("write: %d %s", code, body)
			}
			show := func(srv *httptest.Server) string {
				t.Helper()
				code, body := do(srv, "GET", "/api/Note/Show?note=33333333-3333-3333-3333-333333333333", "")
				if code != 200 {
					t.Fatalf("show: %d %s", code, body)
				}
				return body
			}
			show(two)
			if body := show(two); !strings.Contains(body, `"title":"a"`) {
				t.Fatalf("the second read: %s", body)
			}
			if st := caches[1].Stats(); st.Hits == 0 {
				t.Fatalf("the second read missed the cache: %+v", st)
			}
			// A change on the first instance reaches the second's cache.
			if code, body := do(one, "POST", note+"/Retitle", `{"text":"b"}`); code != 200 {
				t.Fatalf("retitle: %d %s", code, body)
			}
			for deadline := time.Now().Add(2 * time.Second); !strings.Contains(show(two), `"title":"b"`); {
				if time.Now().After(deadline) {
					t.Fatal("the second instance reads the old title")
				}
				time.Sleep(5 * time.Millisecond)
			}
			// A stale record a command only reads: a third instance with no
			// hub changes it unseen; the second's command reads the old title,
			// would refuse, and the version probe runs it again from the store.
			k3, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Clock: memory.NewClock(memory.DefaultNow)})
			if err != nil {
				t.Fatal(err)
			}
			three := httptest.NewServer(httpapi.New(k3, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}}, httpapi.Options{AllPublic: true}).Handler())
			defer three.Close()
			if code, body := do(three, "POST", note+"/Retitle", `{"text":"c"}`); code != 200 {
				t.Fatalf("retitle unseen: %d %s", code, body)
			}
			if body := show(two); !strings.Contains(body, `"title":"b"`) {
				t.Fatalf("the unseen change is read: %s", body) // the cache's old record, as expected
			}
			code, body := do(two, "POST", note+"/Check", `{"want":"c"}`)
			if code != 200 || strings.Contains(body, "notThat") {
				t.Fatalf("the check against the store's title: %d %s", code, body)
			}
			if st := caches[1].Stats(); st.Dropped[entitycache.DropStale] == 0 {
				t.Errorf("no stale record dropped: %+v", st)
			}
			// A forgotten subject drops its tenant's records on every instance.
			show(two)
			if err := hub.PublishForgotten(context.Background(), tenant, []port.SubjectRef{{Type: "Note", ID: "x"}}); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(2 * time.Second); caches[1].Stats().Dropped[entitycache.DropForget] == 0; {
				if time.Now().After(deadline) {
					t.Fatal("the forgotten subject's tenant kept its records")
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}
