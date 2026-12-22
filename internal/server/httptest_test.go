package server

import (
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestScenariosHTTP: the RFC example tests and the engine's models' pass
// through the HTTP API on memory adapters (reasonrd test --driver api); the
// natives' model needs its native package linked.
func TestScenariosHTTP(t *testing.T) {
	type model struct {
		dir     string
		tenants []string
	}
	models := []model{{"taxi", []string{"", "acme"}}, {"bank", []string{""}}}
	for _, name := range []string{"aclqueries", "aclroles", "analytics", "externals", "fanout", "files", "filters", "history", "invariants", "machines",
		"meanwhile", "rolenotes", "roles", "rolescopes", "scopes", "sorts", "stdroles", "textsearch", "timerprepare", "totals", "traits", "zones"} {
		models = append(models, model{name, []string{""}})
	}
	for _, mod := range models {
		dir := testmodels.Dir(mod.dir)
		base, stop := server(t, "--model", dir, "--test")
		for _, tn := range mod.tenants {
			runHTTP(t, base, dir, tn)
		}
		stop()
	}
}

// TestScenariosRows: the tests of the models that read the event store —
// an entity's history, the analytics — pass through the HTTP API on a test
// mode server over the rows layer (memrows), its dispatcher keeping the
// events.
func TestScenariosRows(t *testing.T) {
	for _, name := range []string{"history", "analytics", "bank"} {
		t.Run(name, func(t *testing.T) {
			dir := testmodels.Dir(name)
			e := newEnv(t, dir, "events: main\nanalytics: main\nlimits: { consistency_wait: 5s }\n")
			base, stop := server(t, "--config", e.config, "--model", dir, "--test")
			defer stop()
			runHTTP(t, base, dir, "")
		})
	}
}

// TestLayouts: the acceptance tests of the examples pass through the HTTP
// API on the engine's layouts (compiler plans 0047, 0050) — a bounded
// context's own main store, tenants' own main stores — on memory stores
// and on the rows layer.
func TestLayouts(t *testing.T) {
	const (
		ownContext = "context_stores: [own]\ncontexts:\n  Dispatch: { main: own }\n"
		ownTenants = "main_stores: [big]\ntenants:\n  default: { main: big }\n  acme: {}\n"
	)
	for _, c := range []struct {
		name, stores, layout string
	}{
		{"context on memory", "stores:\n  main: { type: memory }\n  own: { type: memory }\nstate: main\nevents: main\n", ownContext},
		{"tenants on memory", "stores:\n  main: { type: memory }\n  big: { type: memory }\nstate: main\nevents: main\n", ownTenants},
		{"context on rows", "", ownContext},
		{"tenants on rows", "", ownTenants},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := testmodels.Dir("taxi")
			e := newEnv(t, dir, "events: main\n")
			if c.stores != "" {
				e.write(c.stores + c.layout)
			} else {
				name := map[bool]string{true: "own", false: "big"}[strings.Contains(c.layout, "own")]
				text := e.withStore(name, "")
				if strings.Contains(c.layout, "tenants:") {
					text = strings.Replace(text, "tenants:\n  default: {}\n", "", 1)
				}
				e.write(text + c.layout)
			}
			base, stop := server(t, "--config", e.config, "--model", dir, "--test")
			defer stop()
			runHTTP(t, base, dir, "")
			runHTTP(t, base, dir, "acme")
		})
	}
}
