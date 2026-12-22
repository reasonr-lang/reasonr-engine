package kernel

import (
	"context"
	"fmt"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// prepare runs the prepare block of a command (compiler plan 0026): the
// query MethodInfo.Prepare of the command's type, with the command's
// arguments, before the unit of work. Its result replaces the last argument,
// _prepared, so a client cannot pass its own. A non-nil result is the
// command's response: the errors prepare raised.
func (k *Kernel) prepare(ctx context.Context, interp reasonr.Interpreter, tenant port.Tenant, call *reasonr.CommandCall) (*kind.CommandResult, error) {
	s := interp.Schema()
	ti := s.Type(call.Entity)
	if ti == nil || int(call.Command) >= len(ti.Methods) || call.Event {
		return nil, nil
	}
	mi := &ti.Methods[call.Command]
	if mi.Prepare == "" {
		return nil, nil
	}
	q := ti.Method(mi.Prepare)
	if q == nil || len(mi.Params) != len(q.Params)+1 {
		return nil, fmt.Errorf("kernel: %s.%s: no prepare query %s", ti.Name, mi.Name, mi.Prepare)
	}
	a := call.Arena
	vals := a.Elems(call.Args.Value())
	if len(vals) != len(mi.Params) {
		return nil, fmt.Errorf("kernel: %s.%s: %d arguments, %d parameters", ti.Name, mi.Name, len(vals), len(mi.Params))
	}
	m := a.Mark()
	for _, v := range vals[:len(q.Params)] {
		a.Push(v)
	}
	args := a.End(reasonr.KindRecord, 0, m).Record()
	caller := actingAs(s, mi, call.Entity, call.Caller)
	caller.Kind = reasonr.CallerMigration // the query is private: no access check; me is the caller
	out, err := interp.Query(ctx, reasonr.QueryCall{Type: call.Entity, Query: q.Ref, Args: args, Arena: a, Caller: caller, Now: call.Now},
		&env{k: k, tenant: tenant, schema: s})
	if err != nil {
		return nil, fmt.Errorf("prepare %s.%s: %w", ti.Name, mi.Name, err)
	}
	defer out.Release()
	if len(out.Errors) > 0 {
		ra := reasonr.GetArena()
		errs := make([]reasonr.BusinessError, len(out.Errors))
		for i, e := range out.Errors {
			e.Args = ra.Copy(out.Arena, e.Args.Value()).Record()
			errs[i] = e
		}
		return &kind.CommandResult{Arena: ra, ID: reasonr.None, Errors: errs}, nil
	}
	prepared := a.Copy(out.Arena, out.Result)
	vals = a.Elems(call.Args.Value())
	m = a.Mark()
	for _, v := range vals[:len(vals)-1] {
		a.Push(v)
	}
	a.Push(prepared)
	call.Args = a.End(reasonr.KindRecord, 0, m).Record()
	return nil, nil
}

// actingAs is the caller as the command's actor: a caller of another
// bounded context that acts as an actor of the access list through an ACL
// (actor Rider = Auth.User) is that actor with the same id, so me in
// prepare is what it is in the command's body.
func actingAs(s *reasonr.Schema, mi *reasonr.MethodInfo, entity reasonr.TypeRef, caller reasonr.Caller) reasonr.Caller {
	if caller.Actor == 0 {
		return caller
	}
	for _, acc := range mi.Access {
		t := acc.Actor
		if acc.Kind == reasonr.AccessSelf {
			t = entity
		} else if acc.Kind != reasonr.AccessActor {
			continue
		}
		if t == caller.Actor {
			return caller
		}
		if ti := s.Type(t); ti != nil && ti.ActsAs(caller.Actor) {
			caller.Subject.Type = t
			caller.Actor = t
			return caller
		}
	}
	return caller
}
