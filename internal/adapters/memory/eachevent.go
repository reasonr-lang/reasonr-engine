package memory

import (
	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// EachEvent calls fn with every event of every entity of the tenant, its
// arguments decoded into a without personal values (the test runner's
// transition coverage, compiler plan 0031). The order of entities is not
// defined; an entity's events come in order.
func (s *Store) EachEvent(tenant port.Tenant, fn func(ti *reasonr.TypeInfo, mi *reasonr.MethodInfo, a *reasonr.Arena, args reasonr.Record)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.space(tenant)
	if err != nil {
		return err
	}
	a := reasonr.NewArena()
	for t, rows := range sp.rows {
		ti := sp.schema.Type(t)
		if ti == nil {
			continue
		}
		for _, r := range rows {
			for _, ev := range r.events {
				if int(ev.Name) >= len(ti.Methods) {
					continue
				}
				mi := &ti.Methods[ev.Name]
				a.Reset()
				args, err := sp.codec.DecodeFields(a, 0, mi.Params, ev.Args)
				if err != nil {
					return err
				}
				fn(ti, mi, a, args)
			}
		}
	}
	return nil
}
