package httpapi

import (
	"context"
	"sort"
	"strings"
	"sync"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// subscribe subscribes a caller to its actor's notifications and to the
// notifications to each of its roles (to: role(r), compiler plan 0027): a
// role's notifications are addressed to the role's name.
//
// With changes, it also subscribes to the tenant's change signals (compiler
// plan 0027): a client that shows live screens asks for them (?changes=1).
func (s *Server) subscribe(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, actor reasonr.Value, roles []string, changes bool) (kind.Subscription, error) {
	var subs []kind.Subscription
	add := func(to reasonr.Value) error {
		sub, err := s.x.Subscribe(ctx, tenant, a, to)
		if err == nil {
			subs = append(subs, sub)
		}
		return err
	}
	if actor.Kind != reasonr.KindNone {
		if err := add(actor); err != nil {
			return nil, err
		}
	}
	keys := append([]string(nil), roles...)
	if changes {
		keys = append(keys, kind.ChangesKey)
	}
	for _, r := range keys {
		if err := add(a.String(r)); err != nil {
			for _, sub := range subs {
				_ = sub.Close()
			}
			return nil, err
		}
	}
	if len(subs) == 1 {
		return subs[0], nil
	}
	return merge(subs), nil
}

// rolesKey is the sorted roles of a caller, for keys.
func rolesKey(roles []string) string {
	r := append([]string(nil), roles...)
	sort.Strings(r)
	return strings.Join(r, ",")
}

// merged is several subscriptions read as one.
type merged struct {
	subs []kind.Subscription
	ch   chan kind.Delivery
	done chan struct{}
	once sync.Once
	wg   sync.WaitGroup
}

func merge(subs []kind.Subscription) *merged {
	m := &merged{subs: subs, ch: make(chan kind.Delivery, 16), done: make(chan struct{})}
	m.wg.Add(len(subs))
	for _, sub := range subs {
		go func() {
			defer m.wg.Done()
			for d := range sub.C() {
				select {
				case m.ch <- d:
				case <-m.done:
					return
				}
			}
		}()
	}
	go func() {
		m.wg.Wait()
		close(m.ch)
	}()
	return m
}

func (m *merged) C() <-chan kind.Delivery { return m.ch }

func (m *merged) Close() error {
	m.once.Do(func() {
		close(m.done)
		for _, sub := range m.subs {
			_ = sub.Close()
		}
	})
	return nil
}

// delivered counts a notification that reached, or failed to reach, its
// subscriber in the app; the change signals are not counted.
func (s *Server) delivered(t port.Tenant, sc *reasonr.Schema, n reasonr.Notification, outcome string) {
	if n.Owner == 0 || sc == nil {
		return
	}
	if ti := sc.Type(n.Owner); ti != nil && int(n.Name) < len(ti.Methods) {
		s.meter.Add(obs.NotificationsTotal, t, 1, ti.Name+"."+ti.Methods[n.Name].Name, "app", outcome)
	}
}
