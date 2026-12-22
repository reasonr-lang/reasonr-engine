package memory

import (
	"bytes"
	"context"
	"sort"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/bus"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The archived history (RFC §32): the events a logical import brought,
// read after a tenant's own events and seen by nothing else.

var _ kind.HistoryImporter = (*Store)(nil)

type archived struct {
	t   reasonr.TypeRef
	key []byte // the entity id's value encoding
	rec port.EventRecord
}

// ImportHistory archives the history (kind.HistoryImporter): personal
// arguments are not kept.
func (s *Store) ImportHistory(_ context.Context, tenant port.Tenant, a *reasonr.Arena, events []kind.ImportedEvent) error {
	s.mu.Lock()
	sp, err := s.space(tenant)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	enc := bus.NewEncoder(sp.schema)
	var add []archived
	for _, ev := range events {
		mi := &sp.schema.Type(ev.Type).Methods[ev.Event]
		vals := a.Elems(ev.Args)
		out := make([]reasonr.Value, len(vals))
		copy(out, vals)
		for i := range mi.Params {
			if i < len(out) && mi.Params[i].Personal != nil {
				out[i] = reasonr.None
			}
		}
		rec, err := enc.Event(tenant, 0, ev.At, a, ev.Type, ev.ID, &reasonr.Event{Name: ev.Event, Args: a.Record(0, out...)})
		if err != nil {
			return err
		}
		rec.Seq = ev.Seq
		add = append(add, archived{t: ev.Type, key: reasonr.AppendValue(nil, a, ev.ID), rec: rec})
	}
	s.archMu.Lock()
	defer s.archMu.Unlock()
	if s.archive == nil {
		s.archive = map[port.Tenant][]archived{}
	}
	list := append(s.archive[tenant], add...)
	sort.SliceStable(list, func(i, j int) bool { return list[i].rec.Seq < list[j].rec.Seq })
	s.archive[tenant] = list
	return nil
}

// withArchive adds to recs, the newest first, the archived events of the
// entity older than before, up to size+1 in all.
func (s *Store) withArchive(tenant port.Tenant, t reasonr.TypeRef, key []byte, before port.HistoryCursor, recs []port.EventRecord, size int) []port.EventRecord {
	s.archMu.Lock()
	defer s.archMu.Unlock()
	list := s.archive[tenant]
	for i := len(list) - 1; i >= 0 && len(recs) <= size; i-- {
		e := &list[i]
		if e.t == t && bytes.Equal(e.key, key) && before.Before(0, e.rec.Seq) {
			recs = append(recs, e.rec)
		}
	}
	return recs
}

// ExportHistory passes the tenant's archive, then its own events by
// position (kind.HistoryImporter): from the event journal, else from the
// events the rows keep.
func (s *Store) ExportHistory(ctx context.Context, tenant port.Tenant, fn func(port.EventRecord) error) error {
	s.archMu.Lock()
	list := append([]archived(nil), s.archive[tenant]...)
	s.archMu.Unlock()
	for _, e := range list {
		if err := fn(e.rec); err != nil {
			return err
		}
	}
	if units := s.events.Units(tenant); len(units) > 0 {
		recs, err := s.ReadEvents(ctx, 0, units[len(units)-1].Position, 0)
		if err != nil {
			return err
		}
		for _, r := range recs {
			if r.Tenant == tenant {
				if err := fn(r); err != nil {
					return err
				}
			}
		}
		return nil
	}
	s.mu.Lock()
	sp, err := s.space(tenant)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	enc := bus.NewEncoder(sp.schema)
	var recs []port.EventRecord
	for t, rows := range sp.rows {
		ti := sp.schema.Type(t)
		for _, r := range rows {
			for i := range r.events {
				ev := &r.events[i]
				args, err := sp.codec.DecodeFields(r.a, 0, ti.Methods[ev.Name].Params, ev.Args)
				if err != nil {
					s.mu.Unlock()
					return err
				}
				rec, err := enc.Event(tenant, ev.Position, ev.At, r.a, t, r.id, &reasonr.Event{Name: ev.Name, Args: args})
				if err != nil {
					s.mu.Unlock()
					return err
				}
				rec.Seq = i
				recs = append(recs, rec)
			}
		}
	}
	s.mu.Unlock()
	sort.SliceStable(recs, func(i, j int) bool {
		if recs[i].Position != recs[j].Position {
			return recs[i].Position < recs[j].Position
		}
		return recs[i].Seq < recs[j].Seq
	})
	for _, r := range recs {
		if err := fn(r); err != nil {
			return err
		}
	}
	return nil
}
