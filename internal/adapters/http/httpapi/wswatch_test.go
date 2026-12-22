package httpapi_test

import (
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

type uiCatalog map[*reasonr.Schema]*reasonr.Model

func (c uiCatalog) UI(sc *reasonr.Schema) *reasonr.Model { return c[sc] }

const watchModel = `role admin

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

  event opened()
    stage = "open"

  event moved(to string)
    stage = to

  @mcp(hidden)
  query(admin) Board(pageReq PageRequest) page<Row>
    return [Job]
      .where(stage in ["open", "on the way"])
      .sort(stage)
      .page(pageReq)
      .select(Row(jobId: id, stage: stage))

screen Dispatch
  Table(Job.Board, live: true)

screen Still
  Table(Job.Board)

actor Staff
  id uuid
`

// TestWatchScreen: the web runtime watches its live screens over its one
// WebSocket — a browser's six connections to a host would not hold an
// event stream per screen: the screen's data, then a patch after a change,
// until it unwatches; a screen that does not stream answers its status.
func TestWatchScreen(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{
		"contexts/Ops/m.rr":  {Data: []byte(watchModel)},
		"apps/Office/app.rr": {Data: []byte("app(Ops.Staff, admin) Office\n  Menu\n    Dispatch\n    Still\n")},
	}, "m")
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
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: hub, Changes: hub, Clock: memory.NewClock(memory.DefaultNow)})
	if err != nil {
		t.Fatal(err)
	}
	cat := uiCatalog{mach.Schema(): mach}
	app := func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
		return appapi.New(x, deps, appapi.Options{Catalog: cat, Live: livehub.Options{Changes: hub, Debounce: 20 * time.Millisecond}}).Handler()
	}
	deps := ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}}
	srv := httptest.NewServer(httpapi.New(k, deps, httpapi.Options{AllPublic: true, PingInterval: time.Minute,
		Handlers: map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": app}}).Handler())
	defer srv.Close()
	const admin = "Test role=admin"
	post := func(path, body string) {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", admin)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode >= 300 {
			t.Fatalf("POST %s: %v %v", path, err, resp)
		}
		resp.Body.Close()
	}
	const j1 = "11111111-1111-1111-1111-111111111111"
	post("/api/Ops.Job/"+j1+"/Open", `{}`)

	read, send, closeWS, err := httpapi.DialWebSocketSend(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/ws",
		http.Header{"Authorization": {admin}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeWS()
	next := func() string {
		t.Helper()
		got := make(chan string, 1)
		go func() {
			b, err := read()
			if err != nil {
				got <- "error: " + err.Error()
				return
			}
			got <- string(b)
		}()
		select {
		case s := <-got:
			return s
		case <-time.After(5 * time.Second):
			return ""
		}
	}
	if err := send([]byte(`{"watch":"w1","path":"/app/Office/Ops.Dispatch"}`)); err != nil {
		t.Fatal(err)
	}
	if d := next(); !strings.HasPrefix(d, `{"watch":"w1","event":"data","data":{`) || !strings.Contains(d, j1) {
		t.Fatalf("the screen's data: %q", d)
	}
	post("/api/Ops.Job/"+j1+"/Move", `{"to":"on the way"}`)
	if d := next(); !strings.HasPrefix(d, `{"watch":"w1","event":"patch","data":{`) || !strings.Contains(d, `"stage":"on the way"`) {
		t.Fatalf("the patch: %q", d)
	}
	if err := send([]byte(`{"watch":"w2","path":"/app/Office/Ops.Still"}`)); err != nil {
		t.Fatal(err)
	}
	if d := next(); d != `{"watch":"w2","status":200}` {
		t.Fatalf("a screen that does not stream: %q", d)
	}
	if err := send([]byte(`{"watch":"w3","path":"/api/Ops.Job/Board"}`)); err != nil {
		t.Fatal(err)
	}
	if d := next(); d != `{"watch":"w3","status":400}` {
		t.Fatalf("not an app's screen: %q", d)
	}
	if err := send([]byte(`{"unwatch":"w1"}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	post("/api/Ops.Job/"+j1+"/Move", `{"to":"open"}`)
	if d := next(); d != "" {
		t.Fatalf("after unwatching: %q", d)
	}
}
