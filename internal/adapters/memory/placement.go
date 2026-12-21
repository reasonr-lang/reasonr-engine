package memory

import (
	"context"
	"maps"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// A tenant moved between main stores (compiler plan 0047, A8): the store
// holds it, then refuses its units of work naming the store it went to.
// The store's lock orders a fence after the running commits.

var (
	_ port.TenantPlacement = (*Store)(nil)
	_ port.KeyTransfer     = (*Store)(nil)
)

// fenced is the refusal of a tenant held or moved, or of one of the
// bounded contexts cxs (compiler plan 0050, C5); s.mu is held.
func (s *Store) fenced(t port.Tenant, cxs ...string) error {
	if to, ok := s.fences[t]; ok {
		return &port.TenantMoved{Tenant: t, To: to}
	}
	for _, cx := range cxs {
		if cx == "" {
			continue
		}
		if to, ok := s.fences[port.ContextFence(cx)]; ok {
			return &port.TenantMoved{Tenant: port.ContextFence(cx), To: to}
		}
	}
	return nil
}

// typeContext is the bounded context of a type of the tenant's schema.
func (s *Store) typeContext(t port.Tenant, typ reasonr.TypeRef) string {
	if len(s.fences) == 0 {
		return ""
	}
	sc, err := s.catalog.Schema(t)
	if err != nil {
		return ""
	}
	if ti := sc.Type(typ); ti != nil {
		if cx, _, ok := strings.Cut(ti.Name, "."); ok {
			return cx
		}
	}
	return ""
}

// Fence — port.TenantPlacement.
func (s *Store) Fence(_ context.Context, t port.Tenant, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fences == nil {
		s.fences = map[port.Tenant]string{}
	}
	s.fences[t] = to
	return nil
}

// Unfence — port.TenantPlacement.
func (s *Store) Unfence(_ context.Context, t port.Tenant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.fences, t)
	return nil
}

// Fenced — port.TenantPlacement.
func (s *Store) Fenced(context.Context) (map[port.Tenant]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.fences), nil
}

// LastPosition — port.TenantPlacement.
func (s *Store) LastPosition(context.Context) (port.Position, error) { return s.Position(), nil }

// RaisePositions — port.TenantPlacement.
func (s *Store) RaisePositions(_ context.Context, after port.Position) error {
	s.StartPositions(after)
	return nil
}

// DropMoved — port.TenantPlacement: the analytics rows are apart.
func (s *Store) DropMoved(ctx context.Context, t port.Tenant) error { return s.DropTenant(ctx, t) }

// AllSubjectKeys — port.KeyTransfer.
func (s *Store) AllSubjectKeys(ctx context.Context, t port.Tenant) ([]port.WrappedKey, error) {
	return s.keys.AllSubjectKeys(ctx, t)
}

// PutKeys — port.KeyTransfer: the keys kept, the tenant's cached ones
// dropped.
func (s *Store) PutKeys(ctx context.Context, t port.Tenant, tenantKey []byte, subjects []port.WrappedKey) error {
	if err := s.keys.PutKeys(ctx, t, tenantKey, subjects); err != nil {
		return err
	}
	s.ring.DropTenant(t)
	return nil
}

// TenantKey is the tenant's wrapped key; nil — none yet.
func (s *Store) TenantKey(ctx context.Context, t port.Tenant) ([]byte, error) {
	return s.keys.TenantKey(ctx, t)
}

var _ port.KeyStore = (*Store)(nil)

// CreateTenantKey, SubjectKeys and CreateSubjectKey: the store's keys as a
// port.KeyStore, so the effect stream's stores read a tenant's keys from
// its main store.
func (s *Store) CreateTenantKey(ctx context.Context, t port.Tenant, wrapped []byte) ([]byte, error) {
	return s.keys.CreateTenantKey(ctx, t, wrapped)
}

func (s *Store) SubjectKeys(ctx context.Context, t port.Tenant, refs []port.SubjectRef) ([]port.WrappedKey, error) {
	return s.keys.SubjectKeys(ctx, t, refs)
}

func (s *Store) CreateSubjectKey(ctx context.Context, t port.Tenant, ref port.SubjectRef, wrapped []byte) (port.WrappedKey, error) {
	return s.keys.CreateSubjectKey(ctx, t, ref, wrapped)
}

var _ port.ContextDrop = (*Store)(nil)

// DropContext — port.ContextDrop: the rows, counters and timers of the
// context's types.
func (s *Store) DropContext(ctx context.Context, t port.Tenant, cx string) error {
	sc, err := s.catalog.Schema(t)
	if err != nil {
		return err
	}
	var types []reasonr.TypeRef
	for i := range sc.Types {
		if strings.HasPrefix(sc.Types[i].Name, cx+".") {
			types = append(types, sc.Types[i].Ref)
		}
	}
	return s.DropTypes(ctx, t, types)
}
