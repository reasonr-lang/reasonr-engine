// Package streams passes the text of external systems' streams (compiler
// plan 0065) to their subscribers: a system posts chunks for a record
// (POST /api/_streams/{System}/{stream}), an app's primitive subscribes to
// that record's stream (GET /app/{app}/_streams/{System}/{stream}). Nothing
// is stored: a chunk nobody listens to is dropped, a subscriber gets the
// chunks from when it subscribes, and a slow one loses chunks rather than
// holding the system back — the system's answer command keeps the whole
// text. The hub is the process's: the system posts to the process (a
// gateway) the apps watch through.
package streams

import (
	"sync"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// Buffer is how many chunks wait for a subscriber before later ones are
// dropped.
const Buffer = 256

// Key names a record's stream: the tenant, System.stream and the key's
// canonical JSON.
type Key struct {
	Tenant port.Tenant
	Stream string
	ID     string
}

// Hub fans chunks out to subscribers.
type Hub struct {
	mu   sync.Mutex
	subs map[Key]map[*sub]struct{}
}

type sub struct{ ch chan string }

// New returns an empty hub.
func New() *Hub { return &Hub{subs: map[Key]map[*sub]struct{}{}} }

// Publish passes text to the stream's subscribers and returns how many got
// it.
func (h *Hub) Publish(k Key, text string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for s := range h.subs[k] {
		select {
		case s.ch <- text:
			n++
		default: // a slow subscriber loses the chunk
		}
	}
	return n
}

// Subscribe returns the stream's chunks and the function that ends the
// subscription; the channel is closed then.
func (h *Hub) Subscribe(k Key) (<-chan string, func()) {
	s := &sub{ch: make(chan string, Buffer)}
	h.mu.Lock()
	if h.subs[k] == nil {
		h.subs[k] = map[*sub]struct{}{}
	}
	h.subs[k][s] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	return s.ch, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs[k], s)
			if len(h.subs[k]) == 0 {
				delete(h.subs, k)
			}
			h.mu.Unlock()
			close(s.ch)
		})
	}
}

// Subscribers is how many subscriptions the hub has.
func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.subs {
		n += len(m)
	}
	return n
}
