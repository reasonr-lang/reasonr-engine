package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/config"
	"github.com/reasonr-lang/reasonr-engine/internal/registry"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// broker is a bus in the test's process shared by name (type: sharedbus):
// what one process publishes, every subscriber reads, each from the start
// of its topics; a message its handler fails is delivered again.
type broker struct {
	mu     sync.Mutex
	topics map[string][]port.Message
}

var brokers sync.Map // name → *broker

func init() {
	registry.RegisterPublisher("sharedbus", func(n *config.Node, _ registry.Deps) (port.Publisher, error) {
		if err := n.Only("type", "name"); err != nil {
			return nil, err
		}
		name, err := n.String("name", "")
		if err != nil || name == "" {
			return nil, fmt.Errorf("sharedbus: name")
		}
		b, _ := brokers.LoadOrStore(name, &broker{topics: map[string][]port.Message{}})
		return b.(*broker), nil
	})
}

func (b *broker) Publish(_ context.Context, msgs []port.Message) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, m := range msgs {
		b.topics[m.Topic] = append(b.topics[m.Topic], m)
	}
	return nil
}

func (b *broker) Subscribe(ctx context.Context, _ string, topics []string, handle func(context.Context, *port.Message, string) error) error {
	next := map[string]int{}
	for ctx.Err() == nil {
		for _, topic := range topics {
			b.mu.Lock()
			queue := b.topics[topic]
			b.mu.Unlock()
			for next[topic] < len(queue) {
				m := queue[next[topic]]
				id := ""
				for _, a := range m.Attributes {
					if a.Name == "id" {
						id = a.Value
					}
				}
				if err := handle(ctx, &m, id); err != nil {
					break // again on the next round
				}
				next[topic]++
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
	return nil
}

func (b *broker) Close() error { return nil }

// TestContextsOverTheBus: two processes serve one bounded context each,
// their events reach the other's ACL over the bus (compiler plan 0050,
// C2): an order placed in Ordering's process opens its trip in Dispatch's,
// the trip's offers come back to the order.
func TestContextsOverTheBus(t *testing.T) {
	model := testmodels.Dir("taxi")
	bus := t.Name() + "-bus"
	t.Cleanup(func() { brokers.Delete(bus) })
	// Each process its own store, its own context; only the bus between.
	served := func(own, other string) *env {
		e := newEnv(t, model, "events: main\nbus: { type: sharedbus, name: "+bus+" }\n"+
			"contexts:\n  "+own+": {}\n  "+other+": { serve: false, bus: true }\n"+
			"ingress:\n  - { type: http, listen: \"127.0.0.1:0\", drain: 0s }\n")
		e.serving()
		return e
	}
	ordering, dispatch := served("Ordering", "Dispatch"), served("Dispatch", "Ordering")

	const (
		c1 = "00000000-0000-4000-8000-0000000000c1"
		o1 = "00000000-0000-4000-8000-0000000000a1"
	)
	ordering.ok("call", "--as", "Ordering.Customer:"+c1, "Ordering.Customer:"+c1+".SignUp", `{"phoneNumber": "+79990000001"}`)
	ordering.ok("call", "--as", "Ordering.Customer:"+c1, "Ordering.Customer:"+c1+".OrderTaxi",
		`{"orderId": "`+o1+`", "orderRoute": {"from": {"lat": 55.75, "lon": 37.62}, "to": {"lat": 55.8, "lon": 37.6}, "distanceKm": 10}, "requestedClass": "economy"}`)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		out := dispatch.ok("query", "[Dispatch.Trip].limit(5)")
		if strings.Contains(out, o1) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no trip in Dispatch's process: %q", out)
		}
	}
	if out := ordering.ok("query", "[Dispatch.Trip].limit(5)"); out != "" {
		t.Fatalf("Ordering's store keeps Dispatch's trip: %s", out)
	}
}
