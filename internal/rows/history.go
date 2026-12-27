package rows

import (
	"context"
	"math"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

var _ kind.HistoryImporter = (*Store)(nil)

// ImportHistory archives the history a logical import brings
// (kind.HistoryImporter, RFC §32): personal arguments are not kept.
func (s *Store) ImportHistory(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, events []kind.ImportedEvent) error {
	ar, ok := s.db.(port.HistoryArchive)
	if !ok {
		return errNoPort("history archive")
	}
	m, err := s.model(tenant)
	if err != nil {
		return err
	}
	recs := make([]port.EventRecord, 0, len(events))
	for _, ev := range events {
		ti := m.s.Type(ev.Type)
		id, err := m.json.Append(nil, a, storekit.IDType(ev.Type), ev.ID)
		if err != nil {
			return err
		}
		if ev.Start {
			// A record without its history: the start entry (compiler plan 0068).
			recs = append(recs, port.EventRecord{Tenant: tenant, Seq: ev.Seq, Type: ti.Name, ID: id,
				Name: reasonr.MovedEvent, Args: []byte("{}"), At: ev.At, Moved: ev.Moved, Reconstructed: true})
			continue
		}
		mi := &ti.Methods[ev.Event]
		args, err := m.json.AppendFields(nil, a, mi.Params, impersonal(a, mi.Params, ev.Args))
		if err != nil {
			return err
		}
		recs = append(recs, port.EventRecord{Tenant: tenant, Seq: ev.Seq, Type: ti.Name, ID: id,
			Name: mi.Name, Args: args, At: ev.At, By: ev.By, Moved: ev.Moved, Reconstructed: ev.Reconstructed})
	}
	return ar.ArchiveEvents(ctx, recs)
}

// ExportHistory passes the tenant's archive, then its own events by
// position (kind.HistoryImporter).
func (s *Store) ExportHistory(ctx context.Context, tenant port.Tenant, fn func(port.EventRecord) error) error {
	if ar, ok := s.db.(port.HistoryArchive); ok {
		if err := ar.ArchivedEvents(ctx, tenant, fn); err != nil {
			return err
		}
	}
	feed, ok := s.db.(port.EventFeed)
	if !ok {
		return errNoPort("event feed")
	}
	// Whole units, a window of positions at a time: the next event shows
	// where the window starts.
	after := port.Position(0)
	for {
		next, err := feed.ReadEvents(ctx, after, math.MaxInt64, 1)
		if err != nil || len(next) == 0 {
			return err
		}
		upto := next[0].Position + 1000
		recs, err := feed.ReadEvents(ctx, after, upto, 0)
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
		after = upto
	}
}

// impersonal is the arguments of an event with the personal ones none.
func impersonal(a *reasonr.Arena, params []reasonr.FieldInfo, args reasonr.Value) reasonr.Record {
	vals := a.Elems(args)
	out := make([]reasonr.Value, len(vals))
	copy(out, vals)
	for i := range params {
		if i < len(out) && params[i].Personal != nil {
			out[i] = reasonr.None
		}
	}
	return a.Record(0, out...)
}
