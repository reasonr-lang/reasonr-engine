package memrows_test

import (
	"context"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/internal/testrun"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memrows"
	"github.com/reasonr-lang/reasonr-engine/internal/conformance"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/pii"
	"github.com/reasonr-lang/reasonr-engine/internal/rows"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The engine's conformance suites through the rows layer (internal/rows)
// on the row store in memory: what the SQL and document stores share, run
// in the engine's own tests (compiler plan 0064, E1).

var testKMS = pii.NewMemoryKMS()

func wrap(s *memrows.Store, c kind.Catalog) *rows.Store {
	return rows.New(s, c, rows.Options{KMS: testKMS})
}

func newStore(t *testing.T, c kind.Catalog) (*rows.Store, *memrows.Store) {
	t.Helper()
	m := memrows.New()
	s := wrap(m, c)
	sc, err := c.Schema(conformance.T1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureSchema(context.Background(), "base", sc, []port.Tenant{conformance.T1, conformance.T2}); err != nil {
		t.Fatal(err)
	}
	return s, m
}

func stores(t *testing.T, c kind.Catalog) conformance.Stores {
	s, _ := newStore(t, c)
	return conformance.Stores{Unit: s, Timers: s, Effects: s}
}

func TestUnitStore(t *testing.T) { conformance.RunUnitStore(t, stores) }

func TestRequests(t *testing.T) { conformance.RunRequests(t, stores) }

func TestPersonal(t *testing.T) {
	conformance.RunPersonal(t, func(t *testing.T, c kind.Catalog) conformance.Stores {
		s, m := newStore(t, c)
		sep, _ := newStore(t, c)
		return conformance.Stores{Unit: s, Timers: s, Effects: s, Dump: m.Dump, Twin: wrap(m, c), Separate: sep, KMS: testKMS}
	})
}

func TestProjectionStore(t *testing.T) {
	conformance.RunProjectionStore(t, func(t *testing.T, c kind.Catalog) kind.ProjectionStore {
		s, _ := newStore(t, c)
		return s
	})
}

func TestEntitySink(t *testing.T) { conformance.RunEntitySink(t, stores) }

func TestStateTransfer(t *testing.T) {
	mem := func(_ *testing.T, c kind.Catalog) conformance.Stores {
		s := memory.NewStore(c)
		return conformance.Stores{Unit: s, Timers: s, Effects: s}
	}
	t.Run("rows→memory", func(t *testing.T) { conformance.RunStateTransfer(t, stores, mem) })
	t.Run("memory→rows", func(t *testing.T) { conformance.RunStateTransfer(t, mem, stores) })
}

// TestScenarios: the acceptance tests of the RFC examples and of the
// engine's models pass on the kernel over the rows layer and memrows as
// in memory, their analytics searched in memrows' analytics store.
func TestScenarios(t *testing.T) {
	for _, c := range []struct{ dir, tenant string }{{"taxi", ""}, {"taxi", "acme"}, {"bank", ""}, {"scopes", ""}, {"rolescopes", ""},
		{"aclroles", ""}, {"textsearch", ""}, {"files", ""}, {"totals", ""}, {"sorts", ""}, {"filters", ""}, {"zones", ""}, {"analytics", ""}} {
		t.Run(c.dir+c.tenant, func(t *testing.T) {
			m, err := reasonr.Build(testmodels.Dir(c.dir), reasonr.Options{Extension: c.tenant, Test: true})
			if err != nil {
				t.Fatalf("model: %v", err)
			}
			backend := func(cat kind.Catalog) memory.Backend {
				sc, err := cat.Schema(port.DefaultTenant)
				if err != nil {
					t.Fatal(err)
				}
				s := wrap(memrows.New(), cat)
				if err := s.EnsureSchema(context.Background(), "base", sc, []port.Tenant{port.DefaultTenant}); err != nil {
					t.Fatal(err)
				}
				return s
			}
			rep, err := testrun.Run(context.Background(), m, testrun.Options{CheckDeterminism: true, Backend: backend})
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Tests) == 0 || rep.Failed() > 0 {
				var b strings.Builder
				_ = testrun.WriteText(&b, rep, true)
				t.Fatalf("tests %d, failed %d:\n%s", len(rep.Tests), rep.Failed(), b.String())
			}
		})
	}
}
