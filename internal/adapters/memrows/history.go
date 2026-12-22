package memrows

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// An entity's history (port.EventHistory) over the event store, with the
// events a logical import brought kept apart (port.HistoryArchive).

var (
	_ port.EventHistory     = (*Store)(nil)
	_ port.HistoryArchive   = (*Store)(nil)
	_ port.TenantKeyRotator = (*Store)(nil)
)

// History returns up to limit events of the entity older than before,
// newest first: the tenant's own events, then the archived ones.
func (s *Store) History(_ context.Context, tenant port.Tenant, typ string, id []byte, before port.HistoryCursor, limit int) ([]port.EventRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []port.EventRecord
	if before.Position != 0 || before.Seq == 0 {
		for _, e := range s.events {
			if e.Tenant == tenant && e.Type == typ && bytes.Equal(e.ID, id) && before.Before(e.Position, e.Seq) {
				out = append(out, e)
			}
		}
		slices.SortFunc(out, func(a, b port.EventRecord) int {
			if a.Position != b.Position {
				return int(b.Position - a.Position)
			}
			return b.Seq - a.Seq
		})
	}
	arch := s.archive[tenant]
	for i := len(arch) - 1; i >= 0; i-- {
		e := arch[i]
		if e.Type == typ && bytes.Equal(e.ID, id) && (before.Position != 0 || before.Seq == 0 || e.Seq < before.Seq) {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ArchiveEvents adds events to their tenants' archives in the order of
// the numbers; a repeated number is skipped.
func (s *Store) ArchiveEvents(_ context.Context, events []port.EventRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range events {
		arch := s.archive[e.Tenant]
		i, found := slices.BinarySearchFunc(arch, e.Seq, func(a port.EventRecord, seq int) int { return a.Seq - seq })
		if found {
			continue
		}
		e.Position = 0
		s.archive[e.Tenant] = slices.Insert(arch, i, e)
	}
	return nil
}

// ArchivedEvents passes a tenant's archive to fn in the order of the numbers.
func (s *Store) ArchivedEvents(_ context.Context, tenant port.Tenant, fn func(port.EventRecord) error) error {
	s.mu.Lock()
	arch := slices.Clone(s.archive[tenant])
	s.mu.Unlock()
	for _, e := range arch {
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

// TenantKeys returns the wrapped keys of every tenant (port.TenantKeyRotator).
func (s *Store) TenantKeys(_ context.Context) (map[port.Tenant][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[port.Tenant][]byte, len(s.tkeys))
	for t, k := range s.tkeys {
		out[t] = bytes.Clone(k)
	}
	return out, nil
}

// ReplaceTenantKey replaces a tenant's wrapped key if it is still old.
func (s *Store) ReplaceTenantKey(_ context.Context, tenant port.Tenant, old, wrapped []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.tkeys[tenant]
	if !ok || !bytes.Equal(k, old) {
		return false, nil
	}
	s.tkeys[tenant] = bytes.Clone(wrapped)
	return true, nil
}

var _ port.CallLog = (*Store)(nil)

// AppendCalls keeps the units' calls (port.CallLog); a call kept again
// stays as it was.
func (s *Store) AppendCalls(_ context.Context, calls []port.CallRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range calls {
		k := callKey{c.Tenant, c.Position}
		if _, ok := s.calls[k]; !ok {
			s.calls[k] = c
		}
	}
	return nil
}

// ReadCalls reads a unit's call, or an entity's or a type's calls newest
// first, up to the limit (0 — 100).
func (s *Store) ReadCalls(_ context.Context, tenant port.Tenant, q port.CallQuery) ([]port.CallRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []port.CallRecord
	for k, c := range s.calls {
		switch {
		case k.tenant != tenant:
		case q.Position != 0:
			if c.Position == q.Position {
				out = append(out, c)
			}
		case q.Type != "" && (c.Type != q.Type || len(q.ID) > 0 && !bytes.Equal(c.ID, q.ID)):
		default:
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b port.CallRecord) int { return int(b.Position - a.Position) })
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// DropCalls deletes the calls of the units before the moment.
func (s *Store) DropCalls(_ context.Context, before time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k, c := range s.calls {
		if c.At.Before(before) {
			delete(s.calls, k)
			n++
		}
	}
	return n, nil
}

type callKey struct {
	tenant port.Tenant
	pos    port.Position
}
