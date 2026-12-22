package memory

import (
	"bytes"
	"context"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/bus"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

var _ kind.History = (*Store)(nil)

// History reads an entity's events newest first (kind.History, compiler
// plan 0028): from the event journal when the store is an event store
// (events:, written by the effect stream), else from the events the row
// keeps, so a query sees the events of units already committed. Personal
// arguments read as empty, as in the event log of PostgreSQL.
func (s *Store) History(_ context.Context, tenant port.Tenant, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value, size int, cursor string) ([]reasonr.HistoryEntry, string, error) {
	before, err := kind.ParseHistoryCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	if units := s.events.Units(tenant); len(units) > 0 {
		return s.journalHistory(tenant, units, a, t, id, size, before)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.space(tenant)
	if err != nil {
		return nil, "", err
	}
	r, _, err := sp.row(a, t, id)
	if err != nil || r == nil {
		return nil, "", err
	}
	ti := sp.schema.Type(t)
	enc := bus.NewEncoder(sp.schema)
	var recs []port.EventRecord
	for i := len(r.events) - 1; i >= 0 && len(recs) <= size; i-- {
		ev := &r.events[i]
		if !before.Before(ev.Position, i) {
			continue
		}
		mi := &ti.Methods[ev.Name]
		args, err := sp.codec.DecodeFields(a, 0, mi.Params, ev.Args)
		if err != nil {
			return nil, "", err
		}
		rec, err := enc.Event(tenant, ev.Position, ev.At, a, t, id, &reasonr.Event{Name: ev.Name, Args: args})
		if err != nil {
			return nil, "", err
		}
		rec.Seq, rec.By = i, ev.By
		recs = append(recs, rec)
	}
	return kind.HistoryPage(s.withArchive(tenant, t, reasonr.AppendValue(nil, a, id), before, recs, size), size)
}

// journalHistory reads an entity's events newest first from the units of
// the event journal.
func (s *Store) journalHistory(tenant port.Tenant, units []kind.CommittedUnit, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value, size int, before port.HistoryCursor) ([]reasonr.HistoryEntry, string, error) {
	s.mu.Lock()
	sp, err := s.space(tenant)
	s.mu.Unlock()
	if err != nil {
		return nil, "", err
	}
	key := reasonr.AppendValue(nil, a, id)
	enc := bus.NewEncoder(sp.schema)
	var recs []port.EventRecord
	for ui := len(units) - 1; ui >= 0 && len(recs) <= size; ui-- {
		u := &units[ui]
		for ei := len(u.Entities) - 1; ei >= 0 && len(recs) <= size; ei-- {
			ee := &u.Entities[ei]
			if ee.Type != t || !bytes.Equal(reasonr.AppendValue(nil, u.Arena, ee.ID), key) {
				continue
			}
			for k := len(ee.Events) - 1; k >= 0 && len(recs) <= size; k-- {
				ev := &ee.Events[k]
				if !before.Before(u.Position, int(ev.Seq)) {
					continue
				}
				rec, err := enc.Event(tenant, u.Position, u.At, u.Arena, t, ee.ID, ev)
				if err != nil {
					return nil, "", err
				}
				rec.Seq, rec.By = int(ev.Seq), u.By
				recs = append(recs, rec)
			}
		}
	}
	return kind.HistoryPage(s.withArchive(tenant, t, key, before, recs, size), size)
}

var _ kind.EventReader = (*Store)(nil)

// EntityEvents reads an entity's events oldest first from its row
// (kind.EventReader, compiler plan 0051): the personal arguments opened
// with their subjects' keys when open.
func (s *Store) EntityEvents(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value, before port.Position, open bool) ([]kind.UnitEvent, error) {
	s.mu.Lock()
	sp, err := s.space(tenant)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	r, _, err := sp.row(a, t, id)
	if err != nil || r == nil {
		s.mu.Unlock()
		return nil, err
	}
	events := append([]storedEvent(nil), r.events...)
	s.mu.Unlock()
	ti := sp.schema.Type(t)
	seal := s.ring.Sealer(tenant)
	var out []kind.UnitEvent
	for i, ev := range events {
		if before > 0 && ev.Position >= before {
			break
		}
		mi := &ti.Methods[ev.Name]
		args, err := sp.codec.DecodeFields(a, 0, mi.Params, ev.Args)
		if err != nil {
			return nil, err
		}
		if open && len(ev.Sealed) > 0 {
			if err := sp.crypto.Open(ctx, seal, a, ti.Name+"."+mi.Name, mi.Params, args.Value(), ev.Sealed); err != nil {
				return nil, err
			}
		}
		ue := kind.UnitEvent{Position: ev.Position, Seq: i, Event: reasonr.Event{Name: ev.Name, Args: args, Seq: uint32(i)}}
		vals := a.Elems(args.Value())
		for _, sv := range ev.Sealed {
			if sv.Field < len(vals) && vals[sv.Field].Kind == reasonr.KindNone {
				ue.Missing = append(ue.Missing, mi.Params[sv.Field].Name)
			}
		}
		out = append(out, ue)
	}
	return out, nil
}
