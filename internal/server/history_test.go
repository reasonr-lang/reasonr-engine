package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestHistoryFromEventStore: with an event store of its own (events:), an
// entity's history comes from it — the effect stream writes the events
// after commit, and a query with after waits for them, so a test sees the
// events of the command it just ran.
func TestHistoryFromEventStore(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "engine.yaml")
	if err := os.WriteFile(cfg, []byte(`
stores:
  main: { type: memory }
  audit: { type: memory }
state: main
events: audit
ingress:
  - { type: http, listen: "127.0.0.1:0" }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := testmodels.Dir("history")
	base, stop := server(t, "--config", cfg, "--model", dir, "--test")
	defer stop()
	for range 5 {
		runHTTP(t, base, dir, "")
	}
}
