package kernel

import (
	"context"
	"fmt"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/acting"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// callerBy translates a caller of another bounded context that acts as an
// actor of the method's access by a field of it (actor Customer = Auth.User
// by account, compiler plan 0050): the actor has an id of its own, so the
// engine finds the one whose field is the caller's id by its unique index,
// and the call is that actor's — me is its id. A caller with no such actor,
// or one the access admits as it is, stays as it is.
func callerBy(ctx context.Context, e reasonr.Env, s *reasonr.Schema, caller *reasonr.Caller, a *reasonr.Arena, ti *reasonr.TypeInfo, mi *reasonr.MethodInfo) error {
	if caller.Actor == 0 || mi == nil || acting.ByRole(*caller, mi) {
		return nil
	}
	for _, acc := range mi.Access {
		t := acc.Actor
		switch acc.Kind {
		case reasonr.AccessActor:
		case reasonr.AccessSelf:
			if ti == nil {
				continue
			}
			t = ti.Ref
		default:
			continue
		}
		if t == caller.Actor {
			return nil
		}
		at := s.Type(t)
		if at == nil || at.ActsAs(caller.Actor) {
			if at != nil {
				return nil
			}
			continue
		}
		by := at.By(caller.Actor)
		if by == nil || int(by.Field) >= len(at.Fields) {
			continue
		}
		id, found, err := actorBy(ctx, e, s, a, caller.Subject, caller.Actor, at, by)
		if err != nil {
			return err
		}
		if found {
			caller.Actor = t
			caller.Subject = id
			return nil
		}
	}
	return nil
}

// actorBy finds the actor at whose field by holds the id of caller actor
// from.
func actorBy(ctx context.Context, e reasonr.Env, s *reasonr.Schema, a *reasonr.Arena, subject reasonr.Value, from reasonr.TypeRef,
	at *reasonr.TypeInfo, by *reasonr.CallerBy) (reasonr.Value, bool, error) {
	c := codecs.JSONOf(s, codecs.Options{})
	raw, err := c.Append(nil, a, storekit.IDType(from), subject)
	if err != nil {
		return reasonr.None, false, fmt.Errorf("kernel: the caller's id: %w", err)
	}
	ft := at.Fields[by.Field].Type
	ft.Optional = false
	v, err := c.Decode(a, ft, raw)
	if err != nil {
		return reasonr.None, false, fmt.Errorf("kernel: the caller's id as %s.%s: %w", at.Name, at.Fields[by.Field].Name, err)
	}
	rows, err := e.Find(ctx, a, &reasonr.FindSpec{Type: at.Ref, Index: by.Index, Limit: 1, Cursor: reasonr.None,
		Where: []reasonr.Cond{{Field: reasonr.FieldPath{by.Field}, Op: reasonr.OpEq, Value: v}}})
	if err != nil {
		return reasonr.None, false, fmt.Errorf("kernel: the %s of the caller: %w", at.Name, err)
	}
	recs := a.Elems(rows.Records)
	if len(recs) == 0 {
		return reasonr.None, false, nil
	}
	fields := a.Elems(recs[0])
	if len(fields) == 0 {
		return reasonr.None, false, nil
	}
	return fields[len(fields)-1], true, nil
}

// callerOf translates the caller of method m of type t by a field of an
// actor of its access (callerBy).
func (k *Kernel) callerOf(ctx context.Context, interp reasonr.Interpreter, tenant port.Tenant, caller *reasonr.Caller, a *reasonr.Arena, t reasonr.TypeRef, m reasonr.MethodRef) error {
	if caller.Actor == 0 || caller.Kind != reasonr.CallerUser && caller.Kind != reasonr.CallerTest {
		return nil
	}
	s := interp.Schema()
	ti := s.Type(t)
	if ti == nil || int(m) >= len(ti.Methods) {
		return nil
	}
	return callerBy(ctx, &env{k: k, tenant: tenant, schema: s}, s, caller, a, ti, &ti.Methods[m])
}
