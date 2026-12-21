package memory

import (
	"fmt"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Translate re-encodes the state of tenant t, kept in the numbers of
// schema tr.From(), into those of the schema the catalog gives the tenant
// now, tr.To() (kind.MemoryStore): an engine that changes a running
// tenant's program. The rows, their events, the timers, the external
// requests and the tenant's units in the outbox go by name; what the new
// schema no longer has is an error, and the state stays as it was.
func (s *Store) Translate(t port.Tenant, tr *reasonr.Translator) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.spaces[t]
	var ns *space
	if old != nil {
		delete(s.spaces, t)
		var err error
		if ns, err = s.space(t); err != nil {
			s.spaces[t] = old
			return err
		}
		if err := translateSpace(old, ns, tr); err != nil {
			s.spaces[t] = old
			return fmt.Errorf("memory: tenant %s: %w", t, err)
		}
	}
	outbox := make([]outboxEntry, len(s.outbox))
	for i := range s.outbox {
		outbox[i] = s.outbox[i]
		if s.outbox[i].unit.Tenant != t {
			continue
		}
		e, err := translateEntry(&s.outbox[i], tr)
		if err != nil {
			if old != nil {
				s.spaces[t] = old
			}
			return fmt.Errorf("memory: tenant %s, the unit at %d: %w", t, s.outbox[i].unit.Position, err)
		}
		outbox[i] = e
	}
	s.outbox = outbox
	if sp := s.spaces[t]; sp != nil {
		sp.recount() // the types' numbers and names are the new schema's
	}
	return nil
}

// translateSpace fills the new space ns with the state of old.
func translateSpace(old, ns *space, tr *reasonr.Translator) error {
	from := reasonr.NewRecordCodec(tr.From())
	for t, n := range old.seqs {
		if nt, ok := tr.Type(t); ok {
			ns.seqs[nt] = n
		}
	}
	for t, tab := range old.rows {
		nt, ok := tr.Type(t)
		if !ok {
			if len(tab) > 0 {
				return fmt.Errorf("%s is gone and has rows", old.typeName(t))
			}
			continue
		}
		oti, nti := tr.From().Type(t), tr.To().Type(nt)
		ntab := map[string]*row{}
		ns.rows[nt] = ntab
		for _, r := range tab {
			na := reasonr.NewArena()
			id, err := tr.Value(na, r.a, r.id)
			if err != nil {
				return err
			}
			st, err := tr.Value(na, r.a, r.state)
			if err != nil {
				return fmt.Errorf("a row of %s: %w", oti.Name, err)
			}
			data, err := ns.codec.AppendRecord(nil, na, st.Record())
			if err != nil {
				return err
			}
			key, err := ns.key(na, nt, id)
			if err != nil {
				return err
			}
			blind := make([]blindKey, 0, len(r.blind))
			for _, b := range r.blind {
				p, ok := tr.Path(t, b.path)
				if !ok {
					continue
				}
				blind = append(blind, blindKey{path: p, subject: b.subject, value: b.value, index: b.index})
			}
			nr := &row{t: nt, key: key}
			for _, e := range r.events {
				ne, err := translateStored(from, ns.codec, tr, t, e)
				if err != nil {
					return err
				}
				nr.events = append(nr.events, ne)
			}
			ntab[key] = nr
			if err := ns.store(nr, na, id, data, r.version, sealedFields(r.sealed, oti.Fields, nti.Fields), blind); err != nil {
				return err
			}
		}
	}
	for k, tm := range old.timers {
		nt, err := translateTimer(tm, tr)
		if err != nil {
			return err
		}
		ns.timers[k] = nt
	}
	if len(old.requests) > 0 {
		ns.requests = map[[16]byte]*request{}
	}
	for k, rq := range old.requests {
		a := reasonr.NewArena()
		x, sealed, err := translateRequest(a, rq.a, &rq.rq, rq.sealed, tr)
		if err != nil {
			return err
		}
		c := *rq
		c.a, c.rq, c.sealed = a, x, sealed
		ns.requests[k] = &c
	}
	for k, v := range old.keys {
		ns.keys[k] = v // canonical JSON: by name
	}
	ns.applied = old.applied
	for k, v := range old.deleted {
		if nt, ok := tr.Type(k.t); ok {
			ns.deleted[rowKey{t: nt, key: k.key}] = v
		}
	}
	return nil
}

// translateStored carries an event of an entity's journal: its arguments
// in the canonical encoding by the event's parameters.
func translateStored(from, to *reasonr.RecordCodec, tr *reasonr.Translator, owner reasonr.TypeRef, e storedEvent) (storedEvent, error) {
	fm, tm := tr.MethodInfo(owner, e.Name)
	if fm == nil || tm == nil {
		return e, fmt.Errorf("event %d of %s: %w", e.Name, tr.From().Type(owner).Name, reasonr.ErrTranslateGone)
	}
	a := reasonr.NewArena()
	args, err := from.DecodeFields(a, 0, fm.Params, e.Args)
	if err != nil {
		return e, err
	}
	na, err := tr.Args(a, a, fm.Params, tm.Params, args)
	if err != nil {
		return e, err
	}
	data, err := to.AppendFields(nil, a, tm.Params, na)
	if err != nil {
		return e, err
	}
	return storedEvent{Position: e.Position, At: e.At, Name: tm.Ref, Args: data, Sealed: sealedFields(e.Sealed, fm.Params, tm.Params)}, nil
}

// sealedFields carries the ciphertexts of personal values from fields
// from to fields to: a value keeps the name it was sealed under.
func sealedFields(ss []storekit.Sealed, from, to []reasonr.FieldInfo) []storekit.Sealed {
	if len(ss) == 0 {
		return nil
	}
	out := make([]storekit.Sealed, 0, len(ss))
	for _, s := range ss {
		if s.Field < 0 || s.Field >= len(from) {
			continue
		}
		k := -1
		for i := range to {
			if to[i].Name == from[s.Field].Name || to[i].WasName != "" && to[i].WasName == from[s.Field].Name {
				k = i
				break
			}
		}
		if k < 0 {
			continue // the field is gone: its value with it
		}
		if s.Member == "" {
			s.Member = from[s.Field].Name
		}
		if s.Member == to[k].Name {
			s.Member = ""
		}
		s.Field = k
		out = append(out, s)
	}
	return out
}

func translateTimer(tm *timer, tr *reasonr.Translator) (*timer, error) {
	nt, ok := tr.Type(tm.entity)
	if !ok {
		return nil, fmt.Errorf("a timer of %s: %w", tr.From().Type(tm.entity).Name, reasonr.ErrTranslateGone)
	}
	fm, mm := tr.MethodInfo(tm.entity, tm.command)
	if fm == nil || mm == nil {
		return nil, fmt.Errorf("a timer's command %d of %s: %w", tm.command, tr.From().Type(tm.entity).Name, reasonr.ErrTranslateGone)
	}
	a := reasonr.NewArena()
	c := *tm
	c.a = a
	c.id = a.Copy(tm.a, tm.id)
	c.entity, c.command = nt, mm.Ref
	var err error
	if c.entityID, err = tr.Value(a, tm.a, tm.entityID); err != nil {
		return nil, err
	}
	if c.args, err = tr.Args(a, tm.a, fm.Params, mm.Params, tm.args); err != nil {
		return nil, err
	}
	if len(tm.sealed) > 0 {
		ss, err := storekit.DecodeSealed(fm.Params, tm.sealed)
		if err != nil {
			return nil, err
		}
		if c.sealed, err = storekit.EncodeSealed(mm.Params, sealedFields(ss, fm.Params, mm.Params)); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

func translateRequest(a, src *reasonr.Arena, rq *reasonr.ExternalRequest, sealed []storekit.Sealed, tr *reasonr.Translator) (reasonr.ExternalRequest, []storekit.Sealed, error) {
	sys, ok := tr.Type(rq.System)
	fm, mm := tr.MethodInfo(rq.System, rq.Request)
	if !ok || fm == nil || mm == nil {
		return reasonr.ExternalRequest{}, nil, fmt.Errorf("request %d of %d: %w", rq.Request, rq.System, reasonr.ErrTranslateGone)
	}
	args, err := tr.Args(a, src, fm.Params, mm.Params, rq.Args)
	if err != nil {
		return reasonr.ExternalRequest{}, nil, err
	}
	key, err := tr.Value(a, src, rq.Key)
	if err != nil {
		return reasonr.ExternalRequest{}, nil, err
	}
	subjects, err := tr.Subjects(a, src, rq.System, rq.Request, rq.Subjects)
	if err != nil {
		return reasonr.ExternalRequest{}, nil, err
	}
	return reasonr.ExternalRequest{System: sys, Request: mm.Ref, Args: args, Key: key, Subjects: subjects}, sealedFields(sealed, fm.Params, mm.Params), nil
}

// translateEntry carries a unit of the outbox.
func translateEntry(e *outboxEntry, tr *reasonr.Translator) (outboxEntry, error) {
	u, src := &e.unit, e.unit.Arena
	a := reasonr.NewArena()
	out := outboxEntry{unit: kind.CommittedUnit{Arena: a, Tenant: u.Tenant, Position: u.Position, At: u.At, Contexts: u.Contexts, Keys: u.Keys, Trace: u.Trace, By: u.By, Call: u.Call}}
	n := 0
	for _, ee := range u.Entities {
		nt, ok := tr.Type(ee.Type)
		if !ok {
			return out, fmt.Errorf("events of type %d: %w", ee.Type, reasonr.ErrTranslateGone)
		}
		id, err := tr.Value(a, src, ee.ID)
		if err != nil {
			return out, err
		}
		ne := kind.EntityEvents{Type: nt, ID: id, Version: ee.Version}
		for _, ev := range ee.Events {
			fm, mm := tr.MethodInfo(ee.Type, ev.Name)
			if fm == nil || mm == nil {
				return out, fmt.Errorf("event %d of type %d: %w", ev.Name, ee.Type, reasonr.ErrTranslateGone)
			}
			args, err := tr.Args(a, src, fm.Params, mm.Params, ev.Args)
			if err != nil {
				return out, err
			}
			subjects, err := tr.Subjects(a, src, ee.Type, ev.Name, ev.Subjects)
			if err != nil {
				return out, err
			}
			ne.Events = append(ne.Events, reasonr.Event{Name: mm.Ref, Args: args, Seq: ev.Seq, Subjects: subjects})
			if n < len(e.events) {
				out.events = append(out.events, sealedFields(e.events[n], fm.Params, mm.Params))
			}
			n++
		}
		out.unit.Entities = append(out.unit.Entities, ne)
	}
	for i, op := range u.Projections {
		nt, ok := tr.Type(op.Projection)
		if !ok {
			return out, fmt.Errorf("projection %d: %w", op.Projection, reasonr.ErrTranslateGone)
		}
		id, err := tr.Value(a, src, op.ID)
		if err != nil {
			return out, err
		}
		nop := reasonr.ProjectionOp{Kind: op.Kind, Projection: nt, ID: id, Seq: op.Seq}
		// The ciphertexts name a value by its number in Set.
		moved := map[int]int{}
		for j, fv := range op.Set {
			f, ok := tr.Field(op.Projection, fv.Field)
			if !ok {
				continue
			}
			v, err := tr.Value(a, src, fv.Value)
			if err != nil {
				return out, err
			}
			moved[j] = len(nop.Set)
			nop.Set = append(nop.Set, reasonr.FieldValue{Field: f, Value: v})
		}
		out.unit.Projections = append(out.unit.Projections, nop)
		if i < len(e.ops) {
			var ss []storekit.Sealed
			for _, s := range e.ops[i] {
				if k, ok := moved[s.Field]; ok {
					s.Field = k
					ss = append(ss, s)
				}
			}
			out.ops = append(out.ops, ss)
		}
	}
	for i := range u.Requests {
		var sealed []storekit.Sealed
		if i < len(e.requests) {
			sealed = e.requests[i]
		}
		rq, ss, err := translateRequest(a, src, &u.Requests[i], sealed, tr)
		if err != nil {
			return out, err
		}
		out.unit.Requests = append(out.unit.Requests, rq)
		if i < len(e.requests) {
			out.requests = append(out.requests, ss)
		}
	}
	for _, f := range u.Forget {
		nt, ok := tr.Type(f.Type)
		if !ok {
			continue
		}
		id, err := tr.Value(a, src, f.ID)
		if err != nil {
			return out, err
		}
		out.unit.Forget = append(out.unit.Forget, reasonr.Subject{Type: nt, ID: id})
	}
	for _, c := range u.Calls {
		sys, ok1 := tr.Type(c.System)
		ent, ok2 := tr.Type(c.Entity)
		fm, mm := tr.MethodInfo(c.Entity, c.Command)
		if !ok1 || !ok2 || fm == nil || mm == nil {
			return out, fmt.Errorf("a fake's call %d of %d: %w", c.Command, c.Entity, reasonr.ErrTranslateGone)
		}
		id, err := tr.Value(a, src, c.ID)
		if err != nil {
			return out, err
		}
		args, err := tr.Args(a, src, fm.Params, mm.Params, c.Args)
		if err != nil {
			return out, err
		}
		out.unit.Calls = append(out.unit.Calls, reasonr.FakeCall{System: sys, Entity: ent, ID: id, Command: mm.Ref, Args: args})
	}
	return out, nil
}
