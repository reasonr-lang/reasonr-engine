package rows

import (
	"context"
	"fmt"
	"slices"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

var _ kind.EventReader = (*Store)(nil)

// EntityEvents reads an entity's events from the event log oldest first
// (kind.EventReader, compiler plan 0051): the personal arguments opened
// with their subjects' keys when open.
func (s *Store) EntityEvents(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value, before port.Position, open bool) ([]kind.UnitEvent, error) {
	eh, ok := s.db.(port.EventHistory)
	if !ok {
		return nil, errNoPort("event history")
	}
	m, err := s.model(tenant)
	if err != nil {
		return nil, err
	}
	ti := m.s.Type(t)
	if ti == nil {
		return nil, fmt.Errorf("rows: no type %d", t)
	}
	idJSON, err := m.json.Append(nil, a, storekit.IDType(t), id)
	if err != nil {
		return nil, err
	}
	var recs []port.EventRecord
	cur := port.HistoryCursor{}
	if before > 0 {
		cur = port.HistoryCursor{Position: before}
	}
	for {
		page, err := eh.History(ctx, tenant, ti.Name, idJSON, cur, 500)
		if err != nil {
			return nil, err
		}
		recs = append(recs, page...)
		if len(page) < 500 {
			break
		}
		last := page[len(page)-1]
		cur = port.HistoryCursor{Position: last.Position, Seq: last.Seq}
		if last.Position == 0 {
			break // the archive's end
		}
	}
	slices.Reverse(recs)
	seal := s.ring.Sealer(tenant)
	out := make([]kind.UnitEvent, 0, len(recs))
	for _, r := range recs {
		name := r.Name
		mi := ti.Method(name)
		if mi == nil {
			continue // an event that left the model
		}
		args, err := m.json.DecodeFields(a, 0, mi.Params, r.Args)
		if err != nil {
			return nil, err
		}
		ue := kind.UnitEvent{Position: r.Position, Seq: r.Seq, Event: reasonr.Event{Name: mi.Ref, Args: args, Seq: uint32(r.Seq)}}
		sealed, err := storekit.DecodeSealed(mi.Params, r.Sealed)
		if err != nil {
			return nil, err
		}
		if open && len(sealed) > 0 {
			if err := m.crypto.Open(ctx, seal, a, ti.Name+"."+mi.Name, mi.Params, args.Value(), sealed); err != nil {
				return nil, err
			}
		}
		vals := a.Elems(args.Value())
		for _, sv := range sealed {
			if sv.Field < len(vals) && vals[sv.Field].Kind == reasonr.KindNone {
				ue.Missing = append(ue.Missing, mi.Params[sv.Field].Name)
			}
		}
		out = append(out, ue)
	}
	return out, nil
}
