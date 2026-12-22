package testrun

import (
	"strings"
	"sync"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
)

// moves collects the transitions of state machines the tests went through
// (compiler plan 0031): a machine's lowering raises _<field>Entered(from,
// next) on every transition, so they are read from the entity journals of
// a test's in-memory store.
type moves struct {
	mu   sync.Mutex
	seen map[string]bool
}

// moveKey names a transition: Trip.stage: offered → assigned.
func moveKey(typ, field, from, to string) string {
	return typ + "." + field + ": " + from + " → " + to
}

// collect records the transitions in the event journal of a test's engine.
func (m *moves) collect(e *memory.Engine) {
	st, ok := e.Store().(*memory.Store)
	if !ok {
		return
	}
	s := e.Schema()
	m.mu.Lock()
	defer m.mu.Unlock()
	_ = st.EachEvent(memory.Tenant, func(ti *reasonr.TypeInfo, mi *reasonr.MethodInfo, a *reasonr.Arena, args reasonr.Record) {
		field, ok := strings.CutPrefix(mi.Name, "_")
		if !ok {
			return
		}
		if field, ok = strings.CutSuffix(field, "Entered"); !ok {
			return
		}
		f := a.Fields(args)
		if len(f) < 2 || f[0].Kind != reasonr.KindEnum || f[1].Kind != reasonr.KindEnum {
			return // the initial state is entered, not moved to
		}
		names := s.Type(f[1].Type).Enum
		if int(f[0].Lo) >= len(names) || int(f[1].Lo) >= len(names) {
			return
		}
		if m.seen == nil {
			m.seen = map[string]bool{}
		}
		m.seen[moveKey(ti.Name, field, names[f[0].Lo], names[f[1].Lo])] = true
	})
}

// uncovered lists the transitions of the model's machines no test went
// through, in declaration order.
func (m *moves) uncovered(s *reasonr.Schema) (out []string, total int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out = []string{}
	for i := range s.Types {
		ti := &s.Types[i]
		for _, mc := range ti.Machines {
			for _, mv := range mc.Moves {
				total++
				if k := moveKey(ti.Name, mc.Field, mv.From, mv.To); !m.seen[k] {
					out = append(out, k)
				}
			}
		}
	}
	return out, total
}
