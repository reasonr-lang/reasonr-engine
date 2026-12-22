package hub_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/conformance"
	"github.com/reasonr-lang/reasonr-engine/internal/hub"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
	"github.com/reasonr-lang/reasonr-engine/port/porttest"
)

// network is the infrastructure of in-process links: what one sends,
// every one listening gets, the sender included.
type network struct {
	mu    sync.Mutex
	links []*link
}

type link struct {
	net     *network
	mu      sync.Mutex
	deliver func([]byte)
	closed  bool
}

func (n *network) open() *link {
	l := &link{net: n}
	n.mu.Lock()
	n.links = append(n.links, l)
	n.mu.Unlock()
	return l
}

func (l *link) Send(_ context.Context, msg []byte) error {
	l.net.mu.Lock()
	links := append([]*link(nil), l.net.links...)
	l.net.mu.Unlock()
	for _, o := range links {
		o.mu.Lock()
		if o.deliver != nil && !o.closed {
			o.deliver(bytes.Clone(msg))
		}
		o.mu.Unlock()
	}
	return nil
}

func (l *link) Listen(_ context.Context, deliver func([]byte)) error {
	l.mu.Lock()
	l.deliver = deliver
	l.mu.Unlock()
	return nil
}

func (l *link) Close() error {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	return nil
}

// TestLinkHub: the hub over a link passes the notification hub set — the
// notifications, the forgotten subjects and the rollout changes go through
// the link's bytes — and the link the set runs on keeps the link's contract.
func TestLinkHub(t *testing.T) {
	net := &network{}
	porttest.RunHubLink(t, func(*testing.T) port.HubLink { return net.open() })
	conformance.RunHub(t, func(*testing.T) kind.NotificationHub { return hub.New((&network{}).open(), nil) })
}

// TestTwoInstances: what one instance's hub publishes the other's
// subscribers get.
func TestTwoInstances(t *testing.T) {
	net := &network{}
	a, b := hub.New(net.open(), nil), hub.New(net.open(), nil)
	ctx := t.Context()
	if err := b.Listen(ctx); err != nil {
		t.Fatal(err)
	}
	var forgot []port.SubjectRef
	features := 0
	b.OnForgotten(func(_ port.Tenant, s []port.SubjectRef) { forgot = s })
	b.OnFeatures(func() { features++ })
	if err := a.PublishForgotten(ctx, "t1", []port.SubjectRef{{Type: "Client", ID: `"c1"`}}); err != nil {
		t.Fatal(err)
	}
	if err := a.PublishFeatures(ctx); err != nil {
		t.Fatal(err)
	}
	if len(forgot) != 1 || forgot[0].ID != `"c1"` || features != 1 {
		t.Fatalf("forgotten %v, features %d", forgot, features)
	}
	if ch, err := b.Changes(ctx); err != nil || ch == nil {
		t.Fatalf("Changes: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestCorruptMessages: a message the hub cannot read is logged and
// dropped; the hub keeps delivering.
func TestCorruptMessages(t *testing.T) {
	net := &network{}
	var log strings.Builder
	h := hub.New(net.open(), slog.New(slog.NewTextHandler(&log, nil)))
	if err := h.Listen(t.Context()); err != nil {
		t.Fatal(err)
	}
	sender := net.open()
	for _, msg := range [][]byte{nil, {'x'}, {'n'}, {'n', 5, 'a'}, {'n', 1, 'a', 0x80}, {'f', '{'}, {'n', 1, 'a', 1, 1, 9}} {
		if err := sender.Send(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(log.String(), "a message cannot be read"); n != 7 {
		t.Fatalf("%d messages logged:\n%s", n, log.String())
	}
}
