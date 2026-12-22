package kernel

import (
	"context"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/acting"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// permitted checks a call of a configurable actor (compiler plan 0029): a
// public method is admitted when the actor's effective permissions, which
// its grants query gives, hold its path or a group with it. The access in
// parentheses is checked by the interpreter as for any actor. A caller that
// acts as the configurable actor through an ACL (actor Employee =
// Auth.User) is checked as that actor.
func (k *Kernel) permitted(ctx context.Context, interp reasonr.Interpreter, tenant port.Tenant, caller reasonr.Caller, a *reasonr.Arena,
	now time.Time, t reasonr.TypeRef, m reasonr.MethodRef) (bool, error) {
	if caller.Kind != reasonr.CallerUser && caller.Kind != reasonr.CallerTest || caller.Actor == 0 {
		return true, nil
	}
	s := interp.Schema()
	ti := s.Type(t)
	if ti == nil || int(m) >= len(ti.Methods) || !ti.Methods[m].Public {
		return true, nil
	}
	if acting.ByRole(caller, &ti.Methods[m]) {
		return true, nil // a role the caller holds admits it: no actor's permissions
	}
	caller = acting.As(s, caller, ti, &ti.Methods[m])
	g, err := k.grantsOf(ctx, interp, &env{k: k, tenant: tenant, schema: s}, tenant, caller, a, now)
	if err != nil || g == nil {
		return g == nil && err == nil, err
	}
	return s.Permits(g.perms, ti, &ti.Methods[m]), nil
}

// actingFor is the caller of method m of type t as the actor whose scopes
// restrict the call: the actor it acts as through an ACL (package acting);
// none when a role the caller holds admits it — a role has no scopes.
func actingFor(s *reasonr.Schema, caller reasonr.Caller, t reasonr.TypeRef, m reasonr.MethodRef) reasonr.Caller {
	ti := s.Type(t)
	if ti == nil || int(m) >= len(ti.Methods) {
		return caller
	}
	if acting.ByRole(caller, &ti.Methods[m]) {
		caller.Actor = 0
		return caller
	}
	return acting.As(s, caller, ti, &ti.Methods[m])
}
