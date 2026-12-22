package memrows

import (
	"bytes"
	"context"
	"maps"
	"strings"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// A tenant or a bounded context moved between main stores (compiler plans
// 0047, A8, and 0050, C5): the store holds it, then refuses its units of
// work naming the store it went to. The store's lock orders a fence after
// the running commits.

var (
	_ port.TenantPlacement = (*Store)(nil)
	_ port.KeyTransfer     = (*Store)(nil)
	_ port.ContextDrop     = (*Store)(nil)
)

// fenced is the refusal of a tenant held or moved, or of one of the
// bounded contexts cxs; s.mu is held.
func (s *Store) fenced(t port.Tenant, cxs ...string) error {
	if to, ok := s.fences[t]; ok {
		return &port.TenantMoved{Tenant: t, To: to}
	}
	for _, cx := range cxs {
		if to, ok := s.fences[port.ContextFence(cx)]; ok && cx != "" {
			return &port.TenantMoved{Tenant: port.ContextFence(cx), To: to}
		}
	}
	return nil
}

// typeContext is the bounded context of a type's name ("" — none).
func typeContext(typ string) string {
	cx, _, _ := strings.Cut(typ, ".")
	if cx == typ {
		return ""
	}
	return cx
}

// Fence holds a tenant, or refuses it naming the store it went to.
func (s *Store) Fence(_ context.Context, t port.Tenant, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fences[t] = to
	return nil
}

// Unfence lets a tenant in again.
func (s *Store) Unfence(_ context.Context, t port.Tenant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.fences, t)
	return nil
}

// Fenced are the tenants the store refuses, by the store each went to.
func (s *Store) Fenced(context.Context) (map[port.Tenant]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.fences), nil
}

// LastPosition is the position of the store's last unit of work.
func (s *Store) LastPosition(context.Context) (port.Position, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return port.Position(s.pos), nil
}

// RaisePositions numbers the next units above after.
func (s *Store) RaisePositions(_ context.Context, after port.Position) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pos = max(s.pos, int64(after))
	return nil
}

// DropMoved deletes what the store keeps for a tenant as its main store
// but its fence and its analytics.
func (s *Store) DropMoved(_ context.Context, t port.Tenant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop(t, func(string) bool { return true })
	for k := range s.requests {
		if k.tenant == t {
			delete(s.requests, k)
		}
	}
	for k := range s.skeys {
		if k.tenant == t {
			delete(s.skeys, k)
		}
	}
	for k := range s.idem {
		if strings.HasPrefix(k, string(t)+"\x00") {
			delete(s.idem, k)
		}
	}
	for k := range s.calls {
		if k.tenant == t {
			delete(s.calls, k)
		}
	}
	delete(s.tkeys, t)
	delete(s.archive, t)
	delete(s.applied, t)
	return nil
}

// DropContext deletes a tenant's rows, counters, timers and events of a
// bounded context's types but its fence.
func (s *Store) DropContext(_ context.Context, t port.Tenant, cx string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop(t, func(typ string) bool { return strings.HasPrefix(typ, cx+".") })
	return nil
}

// drop deletes a tenant's tables, counters, timers, deletion marks and
// events of the types of; s.mu is held.
func (s *Store) drop(t port.Tenant, of func(typ string) bool) {
	prefix := string(t) + "\x00"
	for k := range s.tables {
		if typ, ok := strings.CutPrefix(k, prefix); ok && of(typ) {
			delete(s.tables, k)
		}
	}
	for k := range s.deleted {
		if typ, ok := strings.CutPrefix(k, prefix); ok && of(typ) {
			delete(s.deleted, k)
		}
	}
	for k := range s.counters {
		if typ, ok := strings.CutPrefix(k, "seq:"+string(t)+":"); ok && of(typ) {
			delete(s.counters, k)
		}
	}
	for k, tm := range s.timers {
		if k.tenant == t && of(tm.rec.Entity) {
			delete(s.timers, k)
		}
	}
	for k, e := range s.events {
		if e.Tenant == t && of(e.Type) {
			delete(s.events, k)
		}
	}
}

// AllSubjectKeys are a tenant's subject keys and tombstones.
func (s *Store) AllSubjectKeys(_ context.Context, t port.Tenant) ([]port.WrappedKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []port.WrappedKey
	for k, rec := range s.skeys {
		if k.tenant == t {
			out = append(out, port.WrappedKey{Subject: k.ref, Version: rec.version, Wrapped: bytes.Clone(rec.wrapped)})
		}
	}
	return out, nil
}

// PutKeys keeps a tenant's key unless it has one, and its subject keys: a
// newer version or a tombstone replaces the kept one.
func (s *Store) PutKeys(_ context.Context, t port.Tenant, tenantKey []byte, subjects []port.WrappedKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.tkeys[t]; !ok && tenantKey != nil {
		s.tkeys[t] = bytes.Clone(tenantKey)
	}
	for _, k := range subjects {
		sk := subjectKey{t, k.Subject}
		cur := s.skeys[sk]
		if cur == nil || k.Version > cur.version || k.Version == cur.version && k.Wrapped == nil {
			s.skeys[sk] = &subjectKeyRec{version: k.Version, wrapped: bytes.Clone(k.Wrapped)}
		}
	}
	return nil
}
