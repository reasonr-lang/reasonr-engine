package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	reasonr "github.com/tycheg/reasonr-compiler"
	kind "github.com/tycheg/reasonr-engine/internal/kindcore"
	"github.com/tycheg/reasonr-engine/port"
)

// Live queries (compiler plan 0027 §1): GET /api/{Type}/{Query} with
// Accept: text/event-stream streams the query's result, and again whenever
// a committed change touches the types the query reads; with ?diffs=rows a
// page or a list of rows comes as patches after its first result
// (rowdiff.go, plan 0049). Subscribers of the
// same query, arguments and caller share one rerun, debounced; over the
// limit, a subscription reruns on a timer instead.

// Live are the settings of live queries (ingress[].live).
type Live struct {
	Changes port.ChangeFeed // nil — no live queries
	// Debounce gathers the changes of this long into one rerun; 0 — 100 ms.
	Debounce time.Duration
	// Poll is the rerun interval of a subscription over the limit; 0 — 5 s.
	Poll time.Duration
	// Max is the most live queries (shared reruns) per tenant; 0 — 1000.
	Max int
	// Heartbeat is the interval of SSE comments that keep a connection; 0 — 25 s.
	Heartbeat time.Duration
}

func (l *Live) defaults() {
	if l.Debounce <= 0 {
		l.Debounce = 100 * time.Millisecond
	}
	if l.Poll <= 0 {
		l.Poll = 5 * time.Second
	}
	if l.Max <= 0 {
		l.Max = 1000
	}
	if l.Heartbeat <= 0 {
		l.Heartbeat = 25 * time.Second
	}
}

// liveKey is one shared rerun: a query, its arguments and its caller.
type liveKey struct {
	tenant port.Tenant
	query  string // Type.Query
	args   string // the arguments in canonical JSON
	caller string
}

// liveQuery is a shared live query: its latest result and its subscribers.
type liveQuery struct {
	key   liveKey
	reads []string
	run   func(ctx context.Context, after port.Position) ([]byte, error)

	mu    sync.Mutex
	last  []byte
	subs  map[chan []byte]bool
	dirty port.Position // the latest change that touches it; 0 — none
	timer *time.Timer
}

// lives is the registry of shared live queries and their change feed.
type lives struct {
	opts Live
	mu   sync.Mutex
	byID map[liveKey]*liveQuery
	n    map[port.Tenant]int
	feed bool // the feed is followed
	// subs counts the subscribers by query for reasonr_query_live_subscribers.
	subs  map[string]int
	gauge port.Gauge
}

// count moves the subscribers of a query by delta; under ls.mu.
func (ls *lives) count(query string, delta int) {
	ls.subs[query] += delta
	if ls.gauge != nil {
		ls.gauge.Set(float64(ls.subs[query]), query)
	}
}

func newLives(o Live) *lives {
	o.defaults()
	return &lives{opts: o, byID: map[liveKey]*liveQuery{}, n: map[port.Tenant]int{}, subs: map[string]int{}}
}

// follow reads the change feed for the life of the server, resubscribing
// when it closes, and marks the touched queries.
func (ls *lives) follow() {
	ls.mu.Lock()
	if ls.feed {
		ls.mu.Unlock()
		return
	}
	ls.feed = true
	ls.mu.Unlock()
	go func() {
		for {
			ch, err := ls.opts.Changes.Changes(context.Background())
			if err != nil {
				time.Sleep(time.Second)
				continue
			}
			for b := range ch {
				ls.changed(b)
			}
			// A lost batch: every query reruns, as if it changed.
			ls.changed(port.ChangeBatch{})
		}
	}()
}

// changed schedules a rerun of the queries a batch touches; a batch
// without a tenant touches all.
func (ls *lives) changed(b port.ChangeBatch) {
	ls.mu.Lock()
	var hit []*liveQuery
	for k, q := range ls.byID {
		if b.Tenant != "" && k.tenant != b.Tenant {
			continue
		}
		if b.Tenant == "" || len(q.reads) == 0 || slices.ContainsFunc(b.Types, func(t string) bool { return slices.Contains(q.reads, t) }) {
			hit = append(hit, q)
		}
	}
	ls.mu.Unlock()
	for _, q := range hit {
		q.touch(b.Position, ls.opts.Debounce)
	}
}

// touch schedules one rerun after the debounce, reading after position pos.
func (q *liveQuery) touch(pos port.Position, debounce time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if pos > q.dirty {
		q.dirty = pos
	}
	if q.timer == nil {
		q.timer = time.AfterFunc(debounce, q.rerun)
	}
}

// rerun runs the query and sends a changed result to the subscribers.
func (q *liveQuery) rerun() {
	q.mu.Lock()
	pos := q.dirty
	q.dirty, q.timer = 0, nil
	q.mu.Unlock()
	b, err := q.run(context.Background(), pos)
	if err != nil {
		return // the next change or poll tries again
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if bytes.Equal(b, q.last) {
		return
	}
	q.last = b
	for ch := range q.subs {
		select {
		case ch <- b:
		default: // a slow subscriber gets the next result instead
		}
	}
}

// join adds a subscriber to the shared query of key, creating it; poll is
// true when the tenant is over the limit and the subscriber reruns on a
// timer.
func (ls *lives) join(key liveKey, reads []string, run func(context.Context, port.Position) ([]byte, error), first []byte) (q *liveQuery, ch chan []byte, poll bool) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	q = ls.byID[key]
	if q == nil {
		if ls.n[key.tenant] >= ls.opts.Max {
			return nil, nil, true
		}
		q = &liveQuery{key: key, reads: reads, run: run, last: first, subs: map[chan []byte]bool{}}
		ls.byID[key] = q
		ls.n[key.tenant]++
	}
	ch = make(chan []byte, 1)
	q.mu.Lock()
	q.subs[ch] = true
	q.mu.Unlock()
	ls.count(key.query, 1)
	return q, ch, false
}

func (ls *lives) leave(q *liveQuery, ch chan []byte) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	q.mu.Lock()
	_, was := q.subs[ch]
	delete(q.subs, ch)
	empty := len(q.subs) == 0
	q.mu.Unlock()
	if was {
		ls.count(q.key.query, -1)
	}
	if empty && ls.byID[q.key] == q {
		delete(ls.byID, q.key)
		ls.n[q.key.tenant]--
	}
}

// live serves a query as a server-sent event stream: event result with
// the result's JSON, event error with business errors.
func (s *Server) live(w http.ResponseWriter, r *http.Request, tenant port.Tenant, caller reasonr.Caller, ca *reasonr.Arena, sc *reasonr.Schema,
	ti *reasonr.TypeInfo, mi *reasonr.MethodInfo, argsJSON []byte) {
	rc := http.NewResponseController(w) // through the middleware's writer
	if s.lives == nil {
		http.Error(w, "live queries are not served: no change feed", http.StatusNotImplemented)
		return
	}
	fl := flusher{rc}
	_ = rc.SetWriteDeadline(time.Time{}) // a stream outlives the server's write timeout
	// A shared rerun outlives this request: the caller's subject moves to
	// an arena of its own.
	own := reasonr.NewArena()
	subject := ""
	if caller.Subject.Ref.Len > 0 && caller.Subject.Kind != reasonr.KindRecord {
		subject = ca.Text(caller.Subject)
	}
	caller.Subject = own.Copy(ca, caller.Subject)
	codec := s.codecIn(sc, tenant)
	run := func(ctx context.Context, after port.Position) ([]byte, error) {
		a := reasonr.GetArena()
		defer reasonr.PutArena(a)
		args, err := codec.DecodeArgs(a, mi.Params, argsJSON)
		if err != nil {
			return nil, err
		}
		out, err := s.x.Query(ctx, &kind.QueryRequest{Tenant: tenant, After: after, Schema: sc,
			Call: reasonr.QueryCall{Type: ti.Ref, Query: mi.Ref, Args: args, Arena: a, Caller: caller}})
		if err != nil {
			return nil, err
		}
		defer out.Release()
		if len(out.Errors) > 0 {
			b := []byte("event: error\ndata: ")
			for i, be := range out.Errors {
				if i > 0 {
					b = append(b, ',')
				}
				if b, err = AppendError(b, codec, out.Arena, be); err != nil {
					return nil, err
				}
			}
			return append(b, "\n\n"...), nil
		}
		b, err := codec.Append([]byte("event: result\ndata: "), out.Arena, *mi.Result, out.Result)
		if err != nil {
			return nil, err
		}
		return append(b, "\n\n"...), nil
	}
	first, err := run(r.Context(), 0)
	if err != nil {
		s.fail(w, r, nil, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(first)
	fl.Flush()
	s.lives.follow()
	key := liveKey{tenant: tenant, query: ti.Name + "." + mi.Name, args: string(argsJSON), caller: callerKey(caller) + "/" + subject}
	q, ch, poll := s.lives.join(key, mi.Reads, run, first)
	heart := time.NewTicker(s.lives.opts.Heartbeat)
	defer heart.Stop()
	var tick <-chan time.Time
	if poll {
		t := time.NewTicker(s.lives.opts.Poll)
		defer t.Stop()
		tick = t.C
	} else {
		defer s.lives.leave(q, ch)
	}
	last := first
	// send writes a result, or with ?diffs=rows its patch from the last
	// one this subscriber got (rowdiff.go).
	rowField, page, rows := rowKey(sc, mi)
	diffs := rows && r.URL.Query().Get("diffs") == "rows"
	send := func(b []byte) bool {
		out := b
		if diffs {
			if prev, next := resultData(last), resultData(b); prev != nil && next != nil {
				if p, ok := rowPatch(prev, next, rowField, page); ok {
					out = p
				}
			}
		}
		last = b
		if _, err := w.Write(out); err != nil {
			return false
		}
		fl.Flush()
		return true
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			if !send(b) {
				return
			}
		case <-tick:
			b, err := run(r.Context(), 0)
			if err == nil && !bytes.Equal(b, last) && !send(b) {
				return
			}
		case <-heart.C:
			if _, err := w.Write([]byte(": keep\n\n")); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// flusher flushes through a response controller; an error ends the
// stream at the next write.
type flusher struct{ rc *http.ResponseController }

func (f flusher) Flush() { _ = f.rc.Flush() }

// callerKey tells callers apart for shared reruns: a scope or a
// permission may give two callers different results.
func callerKey(c reasonr.Caller) string {
	return fmt.Sprintf("%d/%d/%d/%d/%d/%v/%v", c.Kind, c.Actor, c.Subject.Kind, c.Subject.Lo, c.Subject.Hi, c.Roles, c.Features)
}
