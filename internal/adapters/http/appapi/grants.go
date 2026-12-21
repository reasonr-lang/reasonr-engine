package appapi

import (
	"slices"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/acting"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
)

// What the UI hides beyond access (compiler plans 0029 and 0031): the
// nodes whose method a configurable actor holds no permission for, and
// the commands a @when guard does not admit in the state of the record
// the node shows. The engine checks both anyway; hiding spares the
// user a button that would fail.

// permitted reports whether the caller holds the permission of method mi
// of ti: always for a caller that is not a configurable actor. A caller
// that acts as a configurable actor through an ACL (actor Employee =
// Auth.User) holds that actor's permissions, as the kernel checks.
func (l *loader) permitted(ti *reasonr.TypeInfo, mi *reasonr.MethodInfo) bool {
	if acting.ByRole(l.q.caller, mi) {
		return true // a role the caller holds admits it, as the kernel checks
	}
	held := l.grants(acting.As(l.q.sc, l.q.caller, ti, mi))
	return held == nil || !mi.Public || l.q.sc.Permits(held, ti, mi)
}

// grants are the permissions and groups caller holds, read once per
// request and actor type by the actor's grants query; nil when the caller
// is not a configurable actor or the query fails (the engine still checks).
func (l *loader) grants(c reasonr.Caller) map[string]bool {
	if c.Kind != reasonr.CallerUser && c.Kind != reasonr.CallerTest || c.Actor == 0 {
		return nil
	}
	if held, ok := l.held[c.Actor]; ok {
		return held
	}
	if l.held == nil {
		l.held = map[reasonr.TypeRef]map[string]bool{}
	}
	l.held[c.Actor] = nil
	q := l.q
	at := q.sc.Type(c.Actor)
	if at == nil || at.Grants == "" {
		return nil
	}
	m := at.Method(at.Grants)
	if m == nil {
		return nil
	}
	actor := c.Actor
	c.Kind = reasonr.CallerMigration // the grants query is private
	out, err := l.s.x.Query(l.ctx, &kind.QueryRequest{Tenant: q.tenant, Schema: q.sc,
		Call: reasonr.QueryCall{Type: actor, Query: m.Ref, Args: q.a.Record(0, c.Subject), Arena: q.a, Caller: c}})
	if err != nil {
		return nil
	}
	defer out.Release()
	held := map[string]bool{}
	if len(out.Errors) == 0 && out.Result.Kind == reasonr.KindRecord {
		if vt := q.sc.Type(out.Result.Type); vt != nil {
			if f := vt.Field("permissions"); f != nil {
				for _, p := range out.Arena.Elems(out.Arena.Elems(out.Result)[f.Ref]) {
					held[out.Arena.Text(p)] = true
				}
			}
		}
	}
	l.held[actor] = held
	return held
}

// guarded reports whether command b may run on record rec by the @when
// guards of its type: false when a machine field of rec is in a state
// the command's guard does not list. A record without the field admits it.
func (l *loader) guarded(b *reasonr.UIBind, rec *typed) bool {
	if b == nil || !b.Command || rec == nil || rec.t.Kind != reasonr.KindRecord {
		return true
	}
	sc, a := l.q.sc, l.q.a
	ti := sc.Lookup(b.Type)
	rt := sc.Type(rec.t.Ref)
	if ti == nil || rt == nil || rec.v.Kind != reasonr.KindRecord {
		return true
	}
	for _, mc := range ti.Machines {
		for _, g := range mc.Guards {
			if g.Command != b.Method {
				continue
			}
			f, mf := rt.Field(mc.Field), ti.Field(mc.Field)
			if f == nil || mf == nil || f.Type.Kind != reasonr.KindEnum || f.Type.Ref != mf.Type.Ref {
				continue // the record does not show the machine's state
			}
			v := a.Elems(rec.v)[f.Ref]
			et := sc.Type(f.Type.Ref)
			if v.Kind != reasonr.KindEnum || et == nil || int(v.Lo) >= len(et.Enum) {
				continue
			}
			if !slices.Contains(g.States, et.Enum[v.Lo]) {
				return false
			}
		}
	}
	return true
}

// screenAllowed reports whether a menu entry to screen name stays: a
// screen whose queries the caller may run none of is hidden (plan 0029).
// A screen without queries, a form, is hidden when the caller may run none
// of its commands; a screen with neither stays.
func (l *loader) screenAllowed(name string) bool {
	sc := l.q.model.UI().Screen(name)
	if sc == nil {
		return true
	}
	queries, allowedQueries, commands, allowedCommands := 0, 0, 0, 0
	var walk func([]reasonr.UINode)
	walk = func(nodes []reasonr.UINode) {
		for i := range nodes {
			n := &nodes[i]
			if n.Bind != nil {
				if _, mi := methodOf(l.q.sc, n.Bind); mi != nil {
					ok := l.allowed(n.Bind)
					switch {
					case !n.Bind.Command:
						queries++
						if ok {
							allowedQueries++
						}
						continue
					default:
						commands++
						if ok {
							allowedCommands++
						}
					}
				} else if !n.Bind.Command {
					continue // an external system's query
				}
			}
			walk(n.Children)
		}
	}
	walk(sc.Nodes)
	switch {
	case queries > 0:
		return allowedQueries > 0
	case commands > 0:
		return allowedCommands > 0 // a form: shown when one of its commands is
	}
	return true
}
