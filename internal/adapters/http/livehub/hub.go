package livehub

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Live queries (compiler plan 0027 §1) and live screens: a query or a
// screen streamed again whenever a committed change touches the types it
// reads. Subscribers of the same query, arguments and caller share one
// rerun, debounced; over the limit, a subscription reruns on a timer
// instead. The HTTP API serves live queries through it, the apps' API
// live screens.

// Live are the settings of live queries (ingress[].live).
type Options struct {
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

func (l *Options) defaults() {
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

// Key is one shared rerun: a query, its arguments and its caller.
type Key struct {
	Tenant port.Tenant
	Query  string // Type.Query, or an app's screen
	Args   string // the arguments in canonical JSON
	Caller string
}

// Query is a shared live query: its latest result and its subscribers.
type Query struct {
	key   Key
	reads []string
	run   func(ctx context.Context, after port.Position) ([]byte, error)

	mu    sync.Mutex
	last  []byte
	subs  map[chan []byte]bool
	dirty port.Position // the latest change that touches it; 0 — none
	timer *time.Timer
}

// lives is the registry of shared live queries and their change feed.
type Hub struct {
	opts Options
	mu   sync.Mutex
	byID map[Key]*Query
	n    map[port.Tenant]int
	feed bool // the feed is followed
	// subs counts the subscribers by query for reasonr_query_live_subscribers.
	subs  map[string]int
	gauge port.Gauge
}

// count moves the subscribers of a query by delta; under ls.mu.
func (ls *Hub) count(query string, delta int) {
	ls.subs[query] += delta
	if ls.gauge != nil {
		ls.gauge.Set(float64(ls.subs[query]), query)
	}
}

func New(o Options) *Hub {
	o.defaults()
	return &Hub{opts: o, byID: map[Key]*Query{}, n: map[port.Tenant]int{}, subs: map[string]int{}}
}

// Follow reads the change feed for the life of the server, resubscribing
// when it closes, and marks the touched queries.
func (ls *Hub) Follow() {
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
func (ls *Hub) changed(b port.ChangeBatch) {
	ls.mu.Lock()
	var hit []*Query
	for k, q := range ls.byID {
		if b.Tenant != "" && k.Tenant != b.Tenant {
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
func (q *Query) touch(pos port.Position, debounce time.Duration) {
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
func (q *Query) rerun() {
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

// Join adds a subscriber to the shared query of key, creating it; poll is
// true when the tenant is over the limit and the subscriber reruns on a
// timer.
func (ls *Hub) Join(key Key, reads []string, run func(context.Context, port.Position) ([]byte, error), first []byte) (q *Query, ch chan []byte, poll bool) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	q = ls.byID[key]
	if q == nil {
		if ls.n[key.Tenant] >= ls.opts.Max {
			return nil, nil, true
		}
		q = &Query{key: key, reads: reads, run: run, last: first, subs: map[chan []byte]bool{}}
		ls.byID[key] = q
		ls.n[key.Tenant]++
	}
	ch = make(chan []byte, 1)
	q.mu.Lock()
	q.subs[ch] = true
	q.mu.Unlock()
	ls.count(key.Query, 1)
	return q, ch, false
}

// Last is the latest result of the shared query of key; nil — none runs.
// A watcher that joins one starts from it, so a thousand watchers opening
// a screen at once (a reconnect after a rolling update) read it once; a
// change pending its rerun reaches them with it.
func (ls *Hub) Last(key Key) []byte {
	ls.mu.Lock()
	q := ls.byID[key]
	ls.mu.Unlock()
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.last
}

// Leave removes a subscriber of a shared query.
func (ls *Hub) Leave(q *Query, ch chan []byte) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	q.mu.Lock()
	_, was := q.subs[ch]
	delete(q.subs, ch)
	empty := len(q.subs) == 0
	q.mu.Unlock()
	if was {
		ls.count(q.key.Query, -1)
	}
	if empty && ls.byID[q.key] == q {
		delete(ls.byID, q.key)
		ls.n[q.key.Tenant]--
	}
}

// Opts are the hub's settings.
func (ls *Hub) Opts() Options { return ls.opts }

// SetGauge counts the subscribers by query in g.
func (ls *Hub) SetGauge(g port.Gauge) { ls.gauge = g }

// Flusher flushes through a response controller; an error ends the
// stream at the next write.
type Flusher struct{ RC *http.ResponseController }

func (f Flusher) Flush() { _ = f.RC.Flush() }

// CallerKey tells callers apart for shared reruns: a scope or a
// permission may give two callers different results.
func CallerKey(c reasonr.Caller) string {
	return fmt.Sprintf("%d/%d/%d/%d/%d/%v/%v", c.Kind, c.Actor, c.Subject.Kind, c.Subject.Lo, c.Subject.Hi, c.Roles, c.Features)
}
