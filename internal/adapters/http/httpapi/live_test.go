package httpapi_test

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

const liveModel = `role admin

value Count
  n int

aggregate Job
  id uuid
  base string

  command(admin) Open(at string)
    opened(at: at)

  event opened(at string)
    base = at

  query(admin) Board(at string) Count
    let rows = [Job]
      .where(base == at)
      .limit(100)
    return Count(n: rows.count)

aggregate Note
  id uuid
  text string

  command(admin) Write(body string)
    written(body: body)

  event written(body string)
    text = body
`

// counting counts the queries an executor runs.
type counting struct {
	kind.Executor
	n atomic.Int32
}

func (c *counting) Query(ctx context.Context, r *kind.QueryRequest) (*reasonr.QueryOutcome, error) {
	c.n.Add(1)
	return c.Executor.Query(ctx, r)
}

// The live tests hold a thousand streams to one host: the default transport
// keeps them idle, set before any test dials (a later write races with the
// connections of the tests before).
func init() { http.DefaultTransport.(*http.Transport).MaxIdleConnsPerHost = 1000 }

// stream reads the result events of a live query.
func stream(t *testing.T, ctx context.Context, url string) <-chan string {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.Header.Set("Authorization", "Test role=admin")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("live query: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	out := make(chan string, 16)
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				out <- d
			}
		}
	}()
	return out
}

func next(t *testing.T, ch <-chan string, within time.Duration) string {
	t.Helper()
	select {
	case d := <-ch:
		return d
	case <-time.After(within):
		return ""
	}
}

// TestLive: a live query streams its result, again after a change of a
// type it reads and only then; subscribers of one query share a rerun, and
// over the limit a subscription polls (compiler plan 0027).
func TestLive(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(liveModel)}}, "m")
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
	s := httpapi.New(x, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}},
		httpapi.Options{AllPublic: true, Live: httpapi.Live{Changes: hub, Debounce: 20 * time.Millisecond, Poll: 100 * time.Millisecond, Max: 1}})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	post := func(path, body string) {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Test role=admin")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode >= 300 {
			t.Fatalf("POST %s: %v %v", path, err, resp)
		}
		resp.Body.Close()
	}
	one := stream(t, ctx, srv.URL+"/api/Job/Board?at=north")
	two := stream(t, ctx, srv.URL+"/api/Job/Board?at=north")
	if a, b := next(t, one, time.Second), next(t, two, time.Second); a != `{"n":0}` || b != `{"n":0}` {
		t.Fatalf("first results: %q %q", a, b)
	}
	before := x.n.Load()
	post("/api/Job/11111111-1111-1111-1111-111111111111/Open", `{"at":"north"}`)
	if a, b := next(t, one, time.Second), next(t, two, time.Second); a != `{"n":1}` || b != `{"n":1}` {
		t.Fatalf("after a change: %q %q", a, b)
	}
	if n := x.n.Load() - before; n != 1 {
		t.Errorf("two subscribers of one query: %d reruns, want 1", n)
	}
	post("/api/Note/22222222-2222-2222-2222-222222222222/Write", `{"body":"x"}`)
	if d := next(t, one, 200*time.Millisecond); d != "" {
		t.Errorf("a change of another type sent %q", d)
	}
	// Max is 1 shared query per tenant: another query polls.
	south := stream(t, ctx, srv.URL+"/api/Job/Board?at=south")
	if d := next(t, south, time.Second); d != `{"n":0}` {
		t.Fatalf("south: %q", d)
	}
	post("/api/Job/33333333-3333-3333-3333-333333333333/Open", `{"at":"south"}`)
	if d := next(t, south, time.Second); d != `{"n":1}` {
		t.Fatalf("south over the limit, polling: %q", d)
	}
}

const boardModel = `role admin

value Row
  jobId Job.Id
  base string
  stage string

aggregate Job
  id uuid
  base string
  stage string

  index byStage(stage)

  @mcp(hidden)
  command(admin) Open(at string)
    opened(at: at)

  @mcp(hidden)
  command(admin) Move(to string)
    moved(to: to)

  @mcp(hidden)
  command(admin) Close()
    closed()

  event opened(at string)
    base = at
    stage = "open"

  event moved(to string)
    stage = to

  event closed()
    stage = "closed"

  @mcp(hidden)
  query(admin) Board() list<Row>
    let jobs = [Job]
      .where(stage in ["open", "on the way"])
      .limit(100)
    let rows list<Row> = []
    for j in jobs
      rows = rows.with(Row(jobId: j.id, base: j.base, stage: j.stage))
    return rows
`

// TestLiveRowDiffs: a thousand watchers of a live board share one rerun
// per change, and with ?diffs=rows each gets a patch — the changed row,
// the row that left — after its first whole result (plan 0049, T4).
func TestLiveRowDiffs(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(boardModel)}}, "m")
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
	s := httpapi.New(x, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}},
		httpapi.Options{AllPublic: true, Live: httpapi.Live{Changes: hub, Debounce: 20 * time.Millisecond}})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	post := func(path, body string) {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Test role=admin")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode >= 300 {
			t.Fatalf("POST %s: %v %v", path, err, resp)
		}
		resp.Body.Close()
	}
	const j1, j2 = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	post("/api/Job/"+j1+"/Open", `{"at":"north"}`)
	post("/api/Job/"+j2+"/Open", `{"at":"south"}`)
	const watchers = 1000
	subs := make([]<-chan string, watchers)
	for i := range subs {
		subs[i] = stream(t, ctx, srv.URL+"/api/Job/Board?diffs=rows")
	}
	for i, ch := range subs {
		if d := next(t, ch, 5*time.Second); !strings.Contains(d, `"jobId":"`+j1+`"`) || !strings.Contains(d, j2) {
			t.Fatalf("watcher %d, its first result: %q", i, d)
		}
	}
	before := x.n.Load()
	post("/api/Job/"+j1+"/Move", `{"to":"on the way"}`)
	want := `{"key":"jobId","upsert":[{"jobId":"` + j1 + `","base":"north","stage":"on the way"}],"remove":[]}`
	for i, ch := range subs {
		if d := next(t, ch, 5*time.Second); d != want {
			t.Fatalf("watcher %d, the patch: %q, want %q", i, d, want)
		}
	}
	if n := x.n.Load() - before; n != 1 {
		t.Errorf("%d watchers: %d reruns, want 1", watchers, n)
	}
	post("/api/Job/"+j2+"/Close", ``)
	if d := next(t, subs[0], 5*time.Second); d != `{"key":"jobId","upsert":[],"remove":["`+j2+`"]}` {
		t.Fatalf("a row that left: %q", d)
	}
}
