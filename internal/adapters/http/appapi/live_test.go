package appapi_test

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/appapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/livehub"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// boardScreenModel is a screen with a live board.
const boardScreenModel = `role admin

value Row
  jobId Job.Id
  stage string

aggregate Job
  id uuid
  stage string

  index byStage(stage, id)

  @mcp(hidden)
  command(admin) Open()
    opened()

  @mcp(hidden)
  command(admin) Move(to string)
    moved(to: to)

  @mcp(hidden)
  command(admin) Close()
    closed()

  event opened()
    stage = "open"

  event moved(to string)
    stage = to

  event closed()
    stage = "closed"

  @mcp(hidden)
  query(admin) Board(pageReq PageRequest) page<Row>
    return [Job]
      .where(stage in ["open", "on the way"])
      .sort(stage)
      .page(pageReq)
      .select(Row(jobId: id, stage: stage))

screen Dispatch
  Table(Job.Board, live: true)

actor Staff
  id uuid

app(Staff, admin) Office
  Menu
    Dispatch
`

// The live tests hold a thousand streams to one host: the default transport
// keeps them idle, set before any test dials (a later write races with the
// connections of the tests before).
func init() { http.DefaultTransport.(*http.Transport).MaxIdleConnsPerHost = 1000 }

// TestLiveScreen: a thousand watchers of a live screen get its data, read
// about once, then, after a change, a patch of the board's rows — the
// changed row, the row that left — from one rerun of the screen (compiler
// plan 0049, T4).
func TestLiveScreen(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(boardScreenModel)}}, "m")
	if err != nil {
		t.Fatal(err)
	}
	mach, err := m.Build(reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	programs := kernel.NewPrograms()
	programs.Set(port.DefaultTenant, mach)
	store := memory.NewStore(programs)
	hub := memory.NewHub(false)
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: hub, Clock: memory.NewClock(memory.DefaultNow)})
	if err != nil {
		t.Fatal(err)
	}
	x := &counting{Executor: k}
	cat := catalog{mach.Schema(): mach}
	app := func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
		return appapi.New(x, deps, appapi.Options{Catalog: cat, Live: livehub.Options{Changes: hub, Debounce: 20 * time.Millisecond}}).Handler()
	}
	deps := ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}}
	srv := httptest.NewServer(httpapi.New(x, deps,
		httpapi.Options{AllPublic: true, Handlers: map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": app}}).Handler())
	defer srv.Close()
	const admin = "Test actor=Staff:" + s1 + ", role=admin"
	post := func(path string) {
		t.Helper()
		body := `{}`
		if strings.HasSuffix(path, "/Move") {
			body = `{"to":"on the way"}`
		}
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", admin)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode >= 300 {
			t.Fatalf("POST %s: %v %v", path, err, resp)
		}
		resp.Body.Close()
	}
	const j1, j2 = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	post("/api/Job/" + j1 + "/Open")
	post("/api/Job/" + j2 + "/Open")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watch := func() <-chan string {
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/app/Office/Dispatch", nil)
		req.Header.Set("Authorization", admin)
		req.Header.Set("Accept", "text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			t.Fatalf("live screen: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		out := make(chan string, 16)
		go func() {
			defer resp.Body.Close()
			sc := bufio.NewScanner(resp.Body)
			sc.Buffer(nil, 1<<20)
			event := ""
			for sc.Scan() {
				if e, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
					event = e
				} else if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
					out <- event + " " + d
				}
			}
		}()
		return out
	}
	next := func(ch <-chan string) string {
		select {
		case d := <-ch:
			return d
		case <-time.After(5 * time.Second):
			return ""
		}
	}
	const watchers = 1000
	subs := make([]<-chan string, watchers)
	opening := x.queries.Load()
	for i := range subs {
		subs[i] = watch()
	}
	for i, ch := range subs {
		if d := next(ch); !strings.HasPrefix(d, "data ") || !strings.Contains(d, j1) || !strings.Contains(d, j2) {
			t.Fatalf("watcher %d, its data: %q", i, d)
		}
	}
	// The watchers that join a running screen start from its latest data.
	if n := x.queries.Load() - opening; n > 10 {
		t.Errorf("%d watchers opening: %d queries", watchers, n)
	}
	before := x.queries.Load()
	post("/api/Job/" + j1 + "/Move")
	moved := `"upsert":[{"jobId":"` + j1 + `","stage":"on the way"}],"remove":[]`
	for i, ch := range subs {
		if d := next(ch); !strings.HasPrefix(d, "patch ") || !strings.Contains(d, `"rows":{"key":"jobId",`+moved) {
			t.Fatalf("watcher %d, the patch: %q", i, d)
		}
	}
	if n := x.queries.Load() - before; n != 1 {
		t.Errorf("%d watchers: %d queries after a change, want 1", watchers, n)
	}
	post("/api/Job/" + j2 + "/Close")
	if d := next(subs[0]); !strings.Contains(d, `"upsert":[],"remove":["`+j2+`"]`) {
		t.Fatalf("a row that left: %q", d)
	}
}
