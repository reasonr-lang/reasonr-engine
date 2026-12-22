package host_test

import (
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/conformance"
	"github.com/reasonr-lang/reasonr-engine/internal/host"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
)

// tenantsApart is the layout of tenants' own main stores (compiler plan
// 0047, A8): both tenants in big, apart from the state's store; each
// store's effects are its own stream.
const tenantsApart = "stores:\n  main: { type: memory }\n  big: { type: memory }\nstate: main\nevents: main\nmain_stores: [big]\ntenants:\n  t1: { main: big }\n  t2: { main: big }\ncrypto:\n  kms: { type: memory }\n"

// routedEngine is the engine of the layout over the suite's catalog.
func routedEngine(t *testing.T, c kind.Catalog) *host.Engine {
	t.Helper()
	e, err := build(t, tenantsApart, c.(*kernel.Programs), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

// routed is the engine's main store of the layout: the router between the
// tenants' stores.
func routed(t *testing.T, c kind.Catalog) conformance.Stores {
	e := routedEngine(t, c)
	return conformance.Stores{Unit: e.Store, Timers: e.Store.(kind.TimerSource), Effects: e.Stores["big"].(kind.EffectSource)}
}

// TestRouterConformance: the main store of tenants placed apart keeps the
// stores' contract — units of work, the state's transfer, the entity sink,
// the personal data and its keys — as its tenants' store does; the
// requests are each store's own queue.
func TestRouterConformance(t *testing.T) {
	t.Run("UnitStore", func(t *testing.T) { conformance.RunUnitStore(t, routed) })
	t.Run("EntitySink", func(t *testing.T) { conformance.RunEntitySink(t, routed) })
	t.Run("StateTransfer", func(t *testing.T) { conformance.RunStateTransfer(t, routed, routed) })
	t.Run("Personal", func(t *testing.T) {
		conformance.RunPersonal(t, func(t *testing.T, c kind.Catalog) conformance.Stores {
			e := routedEngine(t, c)
			big := e.Stores["big"].(*memory.Store)
			return conformance.Stores{Unit: e.Store, Timers: e.Store.(kind.TimerSource), Effects: big, Dump: big.Dump,
				Separate: memory.NewStore(c), KMS: e.KMS}
		})
	})
}
