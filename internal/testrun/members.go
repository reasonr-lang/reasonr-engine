package testrun

import (
	"context"
	"strconv"
	"strings"
	"sync"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
)

// members collects the coverage of the model (--coverage model): the
// public commands and queries the tests' steps called and the errors they
// expected (reasonr.TestResult.Touched), the commands fakes called, and the
// events the units of work raised, read from a test's in-memory store.
type members struct {
	mu      sync.Mutex
	touched map[string]bool // Type.member
	raised  map[string]bool // Type.event
}

func newMembers() *members {
	return &members{touched: map[string]bool{}, raised: map[string]bool{}}
}

// touch records the members a test touched.
func (m *members) touch(s *reasonr.Schema, ts []reasonr.Touch) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range ts {
		if ti := s.Type(t.Type); ti != nil {
			m.touched[ti.Name+"."+t.Name] = true
		}
	}
}

// collect records the events in the entity journals of a test's engine
// and the commands fakes called (CommittedUnit.Calls): a test that makes
// the payment system decline a card calls its Declined.
func (m *members) collect(e *memory.Engine) {
	st, ok := e.Store().(*memory.Store)
	if !ok {
		return
	}
	s := e.Schema()
	units, _ := st.Read(context.Background(), 0, 0)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range units {
		for _, c := range u.Calls {
			if ti := s.Type(c.Entity); ti != nil && int(c.Command) < len(ti.Methods) {
				m.touched[ti.Name+"."+ti.Methods[c.Command].Name] = true
			}
		}
	}
	_ = st.EachEvent(memory.Tenant, func(ti *reasonr.TypeInfo, mi *reasonr.MethodInfo, _ *reasonr.Arena, _ reasonr.Record) {
		m.raised[ti.Name+"."+mi.Name] = true
	})
}

// uncovered lists, in declaration order, the public commands and queries
// no test calls, the events no test raises and the errors no test
// expects. A trait's member counts once, wherever a test touches one of
// its copies; the members of external systems, of the modules the model
// requires and the ones the framework writes (machine checks, fan-outs)
// are not counted.
func (m *members) uncovered(s *reasonr.Schema) (out []string, total int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	type item struct {
		kind, name string
		types      int
		covered    bool
	}
	var items []*item
	traits := map[string]*item{}
	for i := range s.Types {
		ti := &s.Types[i]
		if ti.Kind == reasonr.TypeExternal || ti.Module != "" {
			continue // an external system; a module the model requires has its own tests
		}
		for j := range ti.Methods {
			mi := &ti.Methods[j]
			if mi.Generated || strings.HasPrefix(mi.Name, "_") {
				continue
			}
			key := ti.Name + "." + mi.Name
			var kind string
			var covered bool
			switch mi.Kind {
			case reasonr.MethodCommand, reasonr.MethodQuery:
				if !mi.Public {
					continue
				}
				kind, covered = "command", m.touched[key]
				if mi.Kind == reasonr.MethodQuery {
					kind = "query"
				}
			case reasonr.MethodEvent:
				kind, covered = "event", m.raised[key]
			case reasonr.MethodError:
				kind, covered = "error", m.touched[key]
				if mi.Invariant {
					// It guards an invariant: no test can reach it, and one
					// that does shows the invariant does not hold.
					if covered {
						items = append(items, &item{kind: "invariant", name: key})
					}
					continue
				}
			default:
				continue
			}
			if mi.Trait == "" {
				items = append(items, &item{kind: kind, name: key, covered: covered})
				continue
			}
			it := traits[mi.Trait]
			if it == nil {
				it = &item{kind: kind, name: mi.Name + " (" + mi.Trait + ")"}
				traits[mi.Trait] = it
				items = append(items, it)
			}
			it.types++
			it.covered = it.covered || covered
		}
	}
	out = []string{}
	for _, it := range items {
		if it.kind != "invariant" {
			total++
		}
		if it.covered {
			continue
		}
		name := it.name
		if it.types > 1 {
			name = strings.TrimSuffix(name, ")") + ", " + strconv.Itoa(it.types) + " types)"
		}
		switch it.kind {
		case "event":
			out = append(out, "event "+name+": no test raises it")
		case "error":
			out = append(out, "error "+name+": no test expects it")
		case "invariant":
			out = append(out, "error "+name+": @invariant, but a test gets it")
		default:
			out = append(out, it.kind+" "+name+": no test calls it")
		}
	}
	return out, total
}
