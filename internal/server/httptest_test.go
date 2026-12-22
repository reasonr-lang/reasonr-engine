package server

import (
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestScenariosHTTP: the RFC example tests pass through the HTTP API on
// memory adapters (reasonrd test --driver api).
func TestScenariosHTTP(t *testing.T) {
	for _, mod := range []struct {
		dir     string
		tenants []string
	}{{"taxi", []string{"", "acme"}}, {"bank", []string{""}}, {"analytics", []string{""}}} {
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
