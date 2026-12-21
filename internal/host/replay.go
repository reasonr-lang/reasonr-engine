package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/rows"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Replay (reasonrd replay, compiler plan 0051, G2): a unit of work's call
// read from the call journal and run again on the state its entities had
// before it — folded from their events — with the journaled inputs: the
// clock, prepare's values in the arguments, the identifiers it issued. The
// events it makes are compared with the ones kept: the same, or the first
// difference named. Without the keys (Keys false) the sealed personal
// values stay sealed, and the replay stops at the first one the call
// depends on, naming it, never running on an empty value.

// ReplayOptions choose the unit and how it is replayed.
type ReplayOptions struct {
	Tenant   port.Tenant
	Position port.Position
	// Entity and Event find the unit instead: the last one that made the
	// event of the entity ("Booking.Ride", its id as text).
	Type, ID, Event string
	// Keys opens the personal values with their subjects' keys; false —
	// as a package without them has them.
	Keys bool
}

// ReplayResult is what a replay found.
type ReplayResult struct {
	Position port.Position
	Call     string // Booking.Ride.Complete on Booking.Ride:…
	By       string
	Program  string // the program's hash the unit ran on
	Same     bool   // the program now is the one it ran on
	Kept     []string
	Made     []string
	Exact    bool
	// Difference is the first difference of the events made and kept;
	// Stopped the input the replay could not read without its key.
	Difference string
	Stopped    string
	Errors     []string // the business errors the replay raised
}

// Replay replays a unit of work (see above).
func (e *Engine) Replay(ctx context.Context, o ReplayOptions) (*ReplayResult, error) {
	j := e.CallJournal()
	if j == nil {
		return nil, errors.New("no call journal: the event store keeps it (events:, telemetry.calls not off)")
	}
	reader, ok := e.History.(kind.EventReader)
	if !ok {
		if reader, ok = rows.As[kind.EventReader](e.History); !ok {
			return nil, errors.New("the event store reads no entity's events for a replay")
		}
	}
	interp, err := e.Programs.Interpreter(o.Tenant)
	if err != nil {
		return nil, err
	}
	s := interp.Schema()
	vals := codecs.JSONOf(s, codecs.Options{})
	a := reasonr.NewArena()
	if o.Position == 0 {
		if o.Position, err = e.findUnit(ctx, j, vals, a, o); err != nil {
			return nil, err
		}
	}
	calls, err := j.Calls(ctx, o.Tenant, a, port.CallQuery{Position: o.Position})
	if err != nil {
		return nil, err
	}
	if len(calls) == 0 {
		return nil, fmt.Errorf("no call of unit %d in the journal (journaled since plan 0051, kept for telemetry.calls.retention)", o.Position)
	}
	jc := calls[0]
	uc := jc.Call
	ti := s.Type(uc.Entity)
	mi := &ti.Methods[uc.Method]
	res := &ReplayResult{Position: o.Position, By: jc.By, Program: uc.Program}
	idText, _ := vals.Append(nil, a, storekit.IDType(uc.Entity), uc.ID)
	res.Call = fmt.Sprintf("%s.%s on %s:%s (%s)", ti.Name, mi.Name, ti.Name, strings.Trim(string(idText), `"`), uc.Kind)
	if h, ok := interp.(interface{ ProgramHash() string }); ok {
		res.Same = h.ProgramHash() == uc.Program
	}
	if !o.Keys && len(jc.Missing) == 0 {
		// Without the keys, the call's own sealed arguments are none too.
		for i, p := range mi.Params {
			if v := a.Elems(uc.Args.Value()); p.Personal != nil && i < len(v) && v[i].Kind != reasonr.KindNone {
				res.Stopped = fmt.Sprintf("the argument %s of %s.%s is sealed with a subject's key", p.Name, ti.Name, mi.Name)
				return res, nil
			}
		}
	}
	if len(jc.Missing) > 0 {
		res.Stopped = fmt.Sprintf("the argument %s of %s.%s is sealed with a key not here (a forgotten subject, or a store that keeps none)", jc.Missing[0], ti.Name, mi.Name)
		return res, nil
	}
	env := &replayEnv{e: e, tenant: o.Tenant, s: s, reader: reader, interp: interp, before: o.Position, keys: o.Keys, vals: vals, ids: uc.IDs}
	call := reasonr.CommandCall{Entity: uc.Entity, ID: uc.ID, Command: uc.Method, Args: uc.Args, Arena: a, Now: uc.Now,
		Contexts: uc.Contexts, Event: uc.Kind == kind.CallReaction, Caller: replayCaller(s, vals, a, uc)}
	out, err := interp.Execute(ctx, call, env)
	if env.stopped != "" {
		res.Stopped = env.stopped
		return res, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the replay: %w", err)
	}
	defer out.Release()
	for _, be := range out.Errors {
		res.Errors = append(res.Errors, be.Name+" "+out.Arena.Format(be.Args.Value()))
	}
	if out.Work != nil {
		if res.Made, err = madeEvents(s, vals, out); err != nil {
			return nil, err
		}
	}
	if res.Kept, err = e.keptEvents(ctx, s, o.Tenant, o.Position); err != nil {
		return nil, err
	}
	res.Exact = slices.Equal(res.Made, res.Kept)
	if !res.Exact {
		for i := 0; i < max(len(res.Made), len(res.Kept)); i++ {
			made, kept := "(none)", "(none)"
			if i < len(res.Made) {
				made = res.Made[i]
			}
			if i < len(res.Kept) {
				kept = res.Kept[i]
			}
			if made != kept {
				res.Difference = fmt.Sprintf("event %d: made %s, kept %s", i+1, made, kept)
				break
			}
		}
	}
	return res, nil
}

// findUnit is the position of the last unit that made an entity's event.
func (e *Engine) findUnit(ctx context.Context, j kind.CallJournal, vals *codecs.Values, a *reasonr.Arena, o ReplayOptions) (port.Position, error) {
	interp, err := e.Programs.Interpreter(o.Tenant)
	if err != nil {
		return 0, err
	}
	s := interp.Schema()
	ti := s.Lookup(o.Type)
	if ti == nil || o.ID == "" {
		return 0, errors.New("name the unit: --position p, or --entity Type:id with --event name")
	}
	id, err := parseID(vals, a, ti.Ref, o.ID)
	if err != nil {
		return 0, err
	}
	reader, ok := e.History.(kind.EventReader)
	if !ok {
		if reader, ok = rows.As[kind.EventReader](e.History); !ok {
			return 0, errors.New("the event store reads no entity's events")
		}
	}
	evs, err := reader.EntityEvents(ctx, o.Tenant, a, ti.Ref, id, 0, false)
	if err != nil {
		return 0, err
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if o.Event == "" || ti.Methods[evs[i].Event.Name].Name == o.Event {
			if evs[i].Position == 0 {
				break // an imported history's: no unit
			}
			return evs[i].Position, nil
		}
	}
	return 0, fmt.Errorf("%s:%s has no event %s with a unit of work", o.Type, o.ID, o.Event)
}

// parseID reads an identifier's text: a uuid, a number, a string, or its
// canonical JSON.
func parseID(vals *codecs.Values, a *reasonr.Arena, t reasonr.TypeRef, text string) (reasonr.Value, error) {
	if v, err := vals.Decode(a, storekit.IDType(t), []byte(text)); err == nil {
		return v, nil
	}
	return vals.Decode(a, storekit.IDType(t), []byte(`"`+strings.ReplaceAll(text, `"`, `\"`)+`"`))
}

// replayCaller is the journaled caller as the interpreter takes it.
func replayCaller(s *reasonr.Schema, vals *codecs.Values, a *reasonr.Arena, uc *kind.UnitCall) reasonr.Caller {
	c := reasonr.Caller{Kind: kernel.CallerKind(uc.CallerKind), Roles: uc.Roles, Zone: uc.Zone, Subject: reasonr.None}
	if uc.Kind == kind.CallTimer {
		c.Kind = reasonr.CallerTimer
	}
	caller, _, _ := strings.Cut(uc.Caller, kind.ByOperator)
	if typ, id, ok := strings.Cut(caller, ":"); ok && !strings.HasPrefix(caller, "role ") {
		if ti := s.Lookup(typ); ti != nil {
			if v, err := parseID(vals, a, ti.Ref, id); err == nil {
				c.Actor, c.Subject = ti.Ref, v
			}
		}
	}
	for i := range s.Features {
		if slices.Contains(uc.Features, s.Features[i].Name) {
			c.Features.Set(i)
		}
	}
	return c
}

// madeEvents are the events a replay made, as the comparison reads them.
func madeEvents(s *reasonr.Schema, vals *codecs.Values, out *reasonr.Outcome) ([]string, error) {
	type ev struct {
		seq  uint32
		text string
	}
	var evs []ev
	for i := range out.Work.Entities {
		ch := &out.Work.Entities[i]
		ti := s.Type(ch.Type)
		id, err := vals.Append(nil, out.Arena, storekit.IDType(ch.Type), ch.ID)
		if err != nil {
			return nil, err
		}
		for _, e := range ch.Events {
			mi := &ti.Methods[e.Name]
			args, err := eventArgs(vals, out.Arena, mi, e.Args)
			if err != nil {
				return nil, err
			}
			evs = append(evs, ev{e.Seq, ti.Name + ":" + string(id) + " " + mi.Name + args})
		}
	}
	slices.SortStableFunc(evs, func(x, y ev) int { return int(x.seq) - int(y.seq) })
	out2 := make([]string, len(evs))
	for i, e := range evs {
		out2[i] = e.text
	}
	return out2, nil
}

// eventArgs is an event's arguments as the comparison reads them: the
// personal ones null, as the event store keeps them.
func eventArgs(vals *codecs.Values, a *reasonr.Arena, mi *reasonr.MethodInfo, args reasonr.Record) (string, error) {
	vs := slices.Clone(a.Elems(args.Value()))
	for i := range mi.Params {
		if mi.Params[i].Personal != nil && i < len(vs) {
			vs[i] = reasonr.None
		}
	}
	b, err := vals.AppendFields(nil, a, mi.Params, a.Record(args.Type, vs...))
	return string(b), err
}

// keptEvents are the events the event store keeps for a unit.
func (e *Engine) keptEvents(ctx context.Context, s *reasonr.Schema, tenant port.Tenant, pos port.Position) ([]string, error) {
	feed, ok := rows.As[port.EventFeed](e.History)
	if !ok {
		return nil, errors.New("the event store reads no unit's events")
	}
	recs, err := feed.ReadEvents(ctx, pos-1, pos, 0)
	if err != nil {
		return nil, err
	}
	vals := codecs.JSONOf(s, codecs.Options{IgnoreUnknown: true})
	a := reasonr.NewArena()
	// In the order the unit made them, as the replay's.
	slices.SortStableFunc(recs, func(x, y port.EventRecord) int { return x.Seq - y.Seq })
	var out []string
	for _, r := range recs {
		if r.Tenant != tenant || r.Position != pos {
			continue
		}
		ti := s.Lookup(r.Type)
		if ti == nil {
			continue
		}
		mi := ti.Method(r.Name)
		if mi == nil {
			continue
		}
		args, err := vals.DecodeFields(a, 0, mi.Params, r.Args)
		if err != nil {
			return nil, err
		}
		text, err := eventArgs(vals, a, mi, args)
		if err != nil {
			return nil, err
		}
		id, err := vals.Decode(a, storekit.IDType(ti.Ref), r.ID)
		if err != nil {
			return nil, err
		}
		idJSON, err := vals.Append(nil, a, storekit.IDType(ti.Ref), id)
		if err != nil {
			return nil, err
		}
		out = append(out, ti.Name+":"+string(idJSON)+" "+mi.Name+text)
	}
	return out, nil
}

// replayEnv is the interpreter's environment of a replay: an entity's
// state folded from its events before the unit, the journaled identifiers.
type replayEnv struct {
	e       *Engine
	tenant  port.Tenant
	s       *reasonr.Schema
	reader  kind.EventReader
	interp  reasonr.Interpreter
	before  port.Position
	keys    bool
	vals    *codecs.Values
	ids     []string
	next    int
	stopped string
}

func (r *replayEnv) Load(ctx context.Context, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value) (reasonr.Record, uint64, bool, error) {
	evs, err := r.reader.EntityEvents(ctx, r.tenant, a, t, id, r.before, r.keys)
	if err != nil {
		return reasonr.Record{}, 0, false, err
	}
	folder, ok := r.interp.(interface {
		Fold(ctx context.Context, a, src *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value, events []reasonr.Event) (reasonr.Record, error)
	})
	if !ok {
		return reasonr.Record{}, 0, false, errors.New("the interpreter folds no events")
	}
	ti := r.s.Type(t)
	events := make([]reasonr.Event, 0, len(evs))
	versions := map[port.Position]bool{}
	for _, ue := range evs {
		if len(ue.Missing) > 0 && r.stopped == "" {
			r.stopped = fmt.Sprintf("the state of %s needs %s of its event %s, sealed with a subject's key this run has not", ti.Name,
				ue.Missing[0], ti.Methods[ue.Event.Name].Name)
			return reasonr.Record{}, 0, false, errors.New(r.stopped)
		}
		events = append(events, ue.Event)
		versions[ue.Position] = true
	}
	st, err := folder.Fold(ctx, a, a, t, id, events)
	if err != nil {
		return reasonr.Record{}, 0, false, err
	}
	return st, uint64(len(versions)), len(events) > 0, nil
}

func (r *replayEnv) Find(context.Context, *reasonr.Arena, *reasonr.FindSpec) (reasonr.Rows, error) {
	return reasonr.Rows{}, errors.New("replay: a command searched (its prepare's values are in its arguments)")
}

func (r *replayEnv) NewID(_ context.Context, a *reasonr.Arena, t reasonr.TypeRef) (reasonr.Value, error) {
	if r.next >= len(r.ids) {
		return reasonr.None, errors.New("replay: an identifier the unit did not issue")
	}
	typ := reasonr.Type{Kind: reasonr.KindID, Ref: t}
	if t == 0 {
		typ = reasonr.Type{Kind: reasonr.KindTimerID}
	}
	v, err := r.vals.Decode(a, typ, []byte(r.ids[r.next]))
	r.next++
	return v, err
}
