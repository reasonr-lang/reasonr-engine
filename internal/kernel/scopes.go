package kernel

import (
	"context"
	"errors"
	"fmt"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// scopes restricts what one call of an actor sees (compiler plan 0029). For
// each type the call reads, it runs the type's default scopes for the
// caller's actor type once, with the unrestricted env, and keeps the
// result: nothing, everything, or conditions with their constants.
type scopes struct {
	k      *Kernel
	tenant port.Tenant
	interp reasonr.Interpreter
	env    reasonr.Env // the unrestricted env the scope queries read with
	caller reasonr.Caller
	arena  *reasonr.Arena // holds the caller's subject
	now    time.Time
	byType map[reasonr.TypeRef]*filter
	held   map[string]bool // the granted scopes the caller holds; nil until read
	reads  []string        // the read sets of the queries run for the filter being built
}

// filter is the restriction of one type: deny, or conditions all rows
// match. It does not change once built, so the admission cache shares it.
type filter struct {
	consts *reasonr.Arena // the constants of the conditions
	deny   bool
	conds  []reasonr.Cond // values in consts
	// any are the granted scopes the caller holds, joined with ||: a row
	// matches one group of conditions (plan 0029); nil — no restriction.
	any [][]reasonr.Cond
}

// newScopes returns the restriction of a call, or nil when the caller's
// actor type has no scopes.
func (k *Kernel) newScopes(interp reasonr.Interpreter, tenant port.Tenant, env reasonr.Env, caller reasonr.Caller, a *reasonr.Arena, now time.Time) *scopes {
	if caller.Kind != reasonr.CallerUser && caller.Kind != reasonr.CallerTest || caller.Actor == 0 {
		return nil
	}
	has := false
	for i := range interp.Schema().Scopes {
		if sc := &interp.Schema().Scopes[i]; sc.Actor == caller.Actor {
			has = true
		}
	}
	if !has {
		return nil
	}
	return &scopes{k: k, tenant: tenant, interp: interp, env: env, caller: caller, arena: a, now: now, byType: map[reasonr.TypeRef]*filter{}}
}

// of returns the filter of type t, or nil when t is not restricted.
func (s *scopes) of(ctx context.Context, t reasonr.TypeRef) (*filter, error) {
	if f, ok := s.byType[t]; ok {
		return f, nil
	}
	cache := s.k.admission
	key, cached := cache.key(s.interp.Schema(), s.tenant, s.caller, s.arena)
	var token uint64
	if cached {
		if f, ok := cache.filter(filterKey{key, t}); ok {
			s.byType[t] = f
			return f, nil
		}
		token, cached = cache.begin()
	}
	s.reads = nil
	f, err := s.build(ctx, t)
	if err != nil {
		return nil, err
	}
	if cached {
		cache.putFilter(filterKey{key, t}, f, s.reads, token)
	}
	s.byType[t] = f
	return f, nil
}

// build runs the scopes of type t for the caller.
func (s *scopes) build(ctx context.Context, t reasonr.TypeRef) (*filter, error) {
	var f *filter
	var granted []*reasonr.ScopeInfo
	for _, sc := range s.interp.Schema().ScopesFor(s.caller.Actor, t) {
		if !sc.Default {
			granted = append(granted, sc)
			continue
		}
		if f == nil {
			f = &filter{consts: reasonr.NewArena()}
		}
		if err := s.run(ctx, sc, f); err != nil {
			return nil, err
		}
	}
	if len(granted) > 0 {
		// Granted scopes (plan 0029): the caller's join with ||; holding none
		// of them shows nothing.
		if f == nil {
			f = &filter{consts: reasonr.NewArena()}
		}
		held, err := s.holds(ctx)
		if err != nil {
			return nil, err
		}
		all := false
		for _, sc := range granted {
			if !held[sc.Name] {
				continue
			}
			g := &filter{consts: f.consts}
			if err := s.run(ctx, sc, g); err != nil {
				return nil, err
			}
			switch {
			case g.deny:
			case len(g.conds) == 0:
				all = true
			default:
				f.any = append(f.any, g.conds)
			}
		}
		switch {
		case all:
			f.any = nil
		case len(f.any) == 0:
			f.deny = true
		}
	}
	return f, nil
}

// holds reads the granted scopes the caller holds: the field scopes
// set<string> of its grants query, if its actor is configurable.
func (s *scopes) holds(ctx context.Context) (map[string]bool, error) {
	if s.held != nil {
		return s.held, nil
	}
	g, err := s.k.grantsOf(ctx, s.interp, s.env, s.tenant, s.caller, s.arena, s.now)
	if err != nil {
		return nil, err
	}
	s.held = map[string]bool{}
	if g != nil {
		s.held = g.scopes
		s.reads = append(s.reads, g.reads...)
	}
	return s.held, nil
}

// matchesAny reports whether a row matches the granted scopes of f.
func (s *scopes) matchesAny(f *filter, ra *reasonr.Arena, state, id reasonr.Value, a *reasonr.Arena) bool {
	if f.any == nil {
		return true
	}
	for _, g := range f.any {
		conds := make([]reasonr.Cond, len(g))
		for i, c := range g {
			c.Value = a.Copy(f.consts, c.Value)
			conds[i] = c
		}
		if storekit.Matches(ra, state, id, a, conds) {
			return true
		}
	}
	return false
}

// run runs a scope's query and joins its result to f with &&.
func (s *scopes) run(ctx context.Context, sc *reasonr.ScopeInfo, f *filter) error {
	a := s.arena
	args := a.End(reasonr.KindRecord, 0, a.Mark()).Record()
	caller := s.caller
	caller.Kind = reasonr.CallerMigration // the scope's query is private: no access check; me is the caller
	out, err := s.interp.Query(ctx, reasonr.QueryCall{Type: sc.Type, Query: sc.Query, Args: args, Arena: a, Caller: caller, Now: s.now}, s.env)
	if err != nil {
		return fmt.Errorf("scope %s: %w", sc.Name, err)
	}
	defer out.Release()
	if len(out.Errors) > 0 || out.Result.Kind != reasonr.KindRecord {
		f.deny = true
		return nil
	}
	if ti := s.interp.Schema().Type(sc.Type); ti != nil && int(sc.Query) < len(ti.Methods) {
		s.reads = append(s.reads, ti.Methods[sc.Query].Reads...)
	}
	vals := out.Arena.Elems(out.Result)
	switch vals[0].Int() {
	case reasonr.ScopeAll:
	case reasonr.ScopeFilter:
		for _, c := range sc.Conds {
			v := vals[c.Const+1]
			if v.Kind == reasonr.KindNone && c.Op == reasonr.OpIn {
				v = f.consts.End(reasonr.KindSet, 0, f.consts.Mark())
			} else {
				v = f.consts.Copy(out.Arena, v)
			}
			f.conds = append(f.conds, reasonr.Cond{Field: c.Field, Op: c.Op, Value: v})
		}
	default:
		f.deny = true
	}
	return nil
}

// where returns the conditions of f with their values copied into a.
func (s *scopes) where(f *filter, a *reasonr.Arena) []reasonr.Cond {
	out := make([]reasonr.Cond, len(f.conds))
	for i, c := range f.conds {
		c.Value = a.Copy(f.consts, c.Value)
		out[i] = c
	}
	return out
}

// visible reports whether a record of type t in arena a passes the filter.
func (s *scopes) visible(ctx context.Context, a *reasonr.Arena, t reasonr.TypeRef, state reasonr.Record, id reasonr.Value) (bool, error) {
	f, err := s.of(ctx, t)
	if err != nil || f == nil {
		return err == nil, err
	}
	if f.deny {
		return false, nil
	}
	return storekit.Matches(a, state.Value(), id, a, s.where(f, a)) && s.matchesAny(f, a, state.Value(), id, a), nil
}

// scopedEnv is the env of a call restricted by scopes: searches get the
// filter's conditions, a record outside the filter does not exist.
type scopedEnv struct {
	reasonr.Env
	s *scopes
}

func (e *scopedEnv) Find(ctx context.Context, a *reasonr.Arena, q *reasonr.FindSpec) (reasonr.Rows, error) {
	f, err := e.s.of(ctx, q.Type)
	if err != nil {
		return reasonr.Rows{}, err
	}
	if f == nil {
		return e.Env.Find(ctx, a, q)
	}
	if f.deny {
		return reasonr.Rows{Records: a.End(reasonr.KindList, 0, a.Mark()), Next: reasonr.None}, nil
	}
	sq := *q
	sq.Where = append(append([]reasonr.Cond(nil), q.Where...), e.s.where(f, a)...)
	rows, err := e.Env.Find(ctx, a, &sq)
	if err != nil || f.any == nil || rows.Records.Kind != reasonr.KindList {
		return rows, err
	}
	// Granted scopes join with ||, which a search cannot say: the rows of
	// the page are filtered here, so a page may come out shorter (plan 0029).
	m := a.Mark()
	for _, r := range a.Elems(rows.Records) {
		fields := a.Elems(r)
		if len(fields) == 0 {
			continue
		}
		sm := a.Mark()
		for _, x := range fields[:len(fields)-1] {
			a.Push(x)
		}
		state := a.End(reasonr.KindRecord, r.Type, sm)
		if e.s.matchesAny(f, a, state, fields[len(fields)-1], a) {
			a.Push(r)
		}
	}
	rows.Records = a.End(reasonr.KindList, 0, m)
	return rows, nil
}

// Aggregate runs an aggregate search (compiler plan 0047) over the rows
// of the entities the caller's scopes let it see — by their current
// fields, as a search finds them (decision D8).
func (e *scopedEnv) Aggregate(ctx context.Context, a *reasonr.Arena, s *reasonr.AggSpec) (reasonr.AggRows, error) {
	ae, ok := e.Env.(reasonr.AnalyticsEnv)
	if !ok {
		return reasonr.AggRows{}, errors.New("an aggregate search: the env has no analytics")
	}
	scoped, err := e.aggScope(ctx, a, s)
	if err != nil {
		return reasonr.AggRows{}, err
	}
	return ae.Aggregate(ctx, a, scoped)
}

// AggregateStream runs a stream's search under the caller's scopes.
func (e *scopedEnv) AggregateStream(ctx context.Context, a *reasonr.Arena, s *reasonr.AggSpec, fn func(ga *reasonr.Arena, group reasonr.Value) error) error {
	se, ok := e.Env.(reasonr.StreamEnv)
	if !ok {
		return errors.New("an aggregate search: the env has no streams")
	}
	scoped, err := e.aggScope(ctx, a, s)
	if err != nil {
		return err
	}
	return se.AggregateStream(ctx, a, scoped, fn)
}

// aggScope is the search with the caller's scopes on its type. A scope
// over a sensitive field cannot be kept beside the analytics rows, so such
// a report is refused for the caller.
func (e *scopedEnv) aggScope(ctx context.Context, a *reasonr.Arena, s *reasonr.AggSpec) (*reasonr.AggSpec, error) {
	f, err := e.s.of(ctx, s.Type)
	if err != nil || f == nil {
		return s, err
	}
	if s.Rollup != "" {
		// A rollup's groups mix the entities: it is not read under scopes.
		return nil, fmt.Errorf("rollup %s: its groups mix the entities the caller's scopes tell apart; read the rows", s.Rollup)
	}
	sc := &reasonr.AggScope{Deny: f.deny, Conds: e.s.where(f, a)}
	for _, g := range f.any {
		conds := make([]reasonr.Cond, len(g))
		for i, c := range g {
			c.Value = a.Copy(f.consts, c.Value)
			conds[i] = c
		}
		sc.Any = append(sc.Any, conds)
	}
	ti := e.s.interp.Schema().Type(s.Type)
	check := func(conds []reasonr.Cond) error {
		for _, c := range conds {
			if len(c.Field) > 0 && int(c.Field[0]) < len(ti.Fields) && ti.Fields[c.Field[0]].Personal != nil {
				return fmt.Errorf("%s: the caller's scope reads the sensitive field %s, which the analytics do not keep", ti.Name, ti.Fields[c.Field[0]].Name)
			}
		}
		return nil
	}
	if err := check(sc.Conds); err != nil {
		return nil, err
	}
	for _, g := range sc.Any {
		if err := check(g); err != nil {
			return nil, err
		}
	}
	out := *s
	out.Scope = sc
	return &out, nil
}

func (e *scopedEnv) Load(ctx context.Context, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value) (reasonr.Record, uint64, bool, error) {
	state, version, exists, err := e.Env.Load(ctx, a, t, id)
	if err != nil || !exists {
		return state, version, exists, err
	}
	ok, err := e.s.visible(ctx, a, t, state, id)
	if err != nil {
		return state, 0, false, err
	}
	if !ok {
		return state, 0, false, nil
	}
	return state, version, true, nil
}

// History is the history of a visible record only.
func (e *scopedEnv) History(ctx context.Context, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value, size int, cursor string) ([]reasonr.HistoryEntry, string, error) {
	h, ok := e.Env.(reasonr.HistoryEnv)
	if !ok {
		return nil, "", fmt.Errorf("history: the env keeps no history")
	}
	if _, _, exists, err := e.Load(ctx, a, t, id); err != nil || !exists {
		return nil, "", err
	}
	return h.History(ctx, a, t, id, size, cursor)
}

// scoped checks a command against the caller's scopes on its entity (plan
// 0029): a command on an existing record outside the filter is forbidden.
// It returns nil when the command may run.
func (k *Kernel) scoped(ctx context.Context, interp reasonr.Interpreter, tenant port.Tenant, call reasonr.CommandCall) (*kind.CommandResult, error) {
	e := &env{k: k, tenant: tenant, schema: interp.Schema()}
	s := k.newScopes(interp, tenant, e, actingFor(interp.Schema(), call.Caller, call.Entity, call.Command), call.Arena, call.Now)
	if s == nil || call.Event {
		return nil, nil
	}
	if f, err := s.of(ctx, call.Entity); err != nil || f == nil {
		return nil, err
	}
	a := reasonr.GetArena()
	state, _, exists, err := e.Load(ctx, a, call.Entity, a.Copy(call.Arena, call.ID))
	if err != nil || !exists {
		reasonr.PutArena(a)
		return nil, err
	}
	ok, err := s.visible(ctx, a, call.Entity, state, a.Copy(call.Arena, call.ID))
	if err != nil || ok {
		reasonr.PutArena(a)
		return nil, err
	}
	reasonr.PutArena(a)
	return forbidden(), nil
}

// forbidden is the response of a call the admission rejects.
func forbidden() *kind.CommandResult {
	a := reasonr.GetArena()
	return &kind.CommandResult{Arena: a, ID: reasonr.None, Errors: []reasonr.BusinessError{{Name: "forbidden", Args: a.Record(0)}}}
}

// Admit is the admission check of a command before it runs (compiler plan
// 0029): the caller's scopes on the command's entity. A kind that runs
// commands outside the kernel calls it first; a non-nil result is the
// command's response (forbidden), and the command does not run.
func (k *Kernel) Admit(ctx context.Context, req *kind.CommandRequest) (*kind.CommandResult, error) {
	interp, err := k.cfg.Programs.Interpreter(req.Tenant)
	if err != nil {
		return nil, err
	}
	call := req.Call
	call.Caller.Tenant = string(req.Tenant)
	call.Now = k.clock.Now(req.Tenant).Add(port.Offset(ctx))
	if ok, err := k.permitted(ctx, interp, req.Tenant, call.Caller, call.Arena, call.Now, call.Entity, call.Command); err != nil {
		return nil, err
	} else if !ok {
		return forbidden(), nil
	}
	if call.ID.Kind != reasonr.KindNone {
		if res, err := k.scoped(ctx, interp, req.Tenant, call); res != nil || err != nil {
			return res, err
		}
	}
	if res, err := k.files(ctx, interp, req.Tenant, &call); res != nil || err != nil {
		return res, err
	}
	// prepare (plan 0026): its result goes into the request, so the command
	// and its journal entry carry the prepared values.
	if res, err := k.prepare(ctx, interp, req.Tenant, &call); res != nil || err != nil {
		return res, err
	}
	req.Call.Args = call.Args
	if f := kind.AfterPrepare(ctx); f != nil {
		f() // a test holds the command between its checks and its unit of work
	}
	return nil, nil
}

var _ kind.Admitter = (*Kernel)(nil)
