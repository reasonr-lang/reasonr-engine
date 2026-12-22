package memory_test

import (
	"cmp"
	"sync"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/port"
	"github.com/reasonr-lang/reasonr-engine/port/porttest"
)

// TestBusPorts: the memory bus keeps the bus's contract as the plugins'
// buses are checked (port/porttest): the messages as published, by key in
// order, a repeated batch again.
func TestBusPorts(t *testing.T) {
	porttest.RunPublisher(t, func(t *testing.T) (port.Publisher, func(t *testing.T, n int) []porttest.Received) {
		b := &memory.Bus{}
		var mu sync.Mutex
		seen := 0
		return b, func(t *testing.T, n int) []porttest.Received {
			mu.Lock()
			defer mu.Unlock()
			msgs := b.Messages()
			if len(msgs) < seen+n {
				t.Fatalf("%d messages, %d wanted", len(msgs)-seen, n)
			}
			var out []porttest.Received
			for _, m := range msgs[seen : seen+n] {
				attrs := map[string]string{}
				for _, a := range m.Attributes {
					attrs[a.Name] = a.Value
				}
				out = append(out, porttest.Received{Attributes: attrs, ContentType: cmp.Or(m.ContentType, "application/json"), Key: m.Subject, Data: m.Data})
			}
			seen += n
			return out
		}
	})
}
