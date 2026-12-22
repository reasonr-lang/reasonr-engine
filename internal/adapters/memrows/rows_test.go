package memrows_test

import (
	"context"
	"testing"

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
