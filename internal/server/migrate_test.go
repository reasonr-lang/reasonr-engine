package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestMigrateCommand: reasonrd migrate brings the store to the models,
// --run runs a manual migration over the tenants whose model has it, a
// migration no model has is refused; --plan reports a store that cannot
// plan its change.
func TestMigrateCommand(t *testing.T) {
	e := newEnv(t, testmodels.Dir("constructs"), "telemetry:\n  logs: { level: info }\n")
	const (
		b1 = "00000000-0000-4000-8000-0000000000b1"
		k1 = "00000000-0000-4000-8000-0000000000c1"
	)
	e.ok("call", "--role", "admin", "Box:"+b1+".Create", `{"keeper": "`+k1+`"}`)
	has(t, e.ok("export"), `"entity":"Box","id":"`+b1+`","version":1`)
	code, _, log := e.run("migrate")
	if code != 0 || !strings.Contains(log, "the store schema is brought up to the models") {
		t.Fatalf("migrate: %d %s", code, log)
	}
	code, _, log = e.run("migrate", "--run", "retouch", "--tenant", "default")
	if code != 0 || !strings.Contains(log, "migration done") {
		t.Fatalf("migrate --run: %d %s", code, log)
	}
	has(t, e.ok("export"), `"entity":"Box","id":"`+b1+`","version":2`)
	code, _, _ = e.run("migrate", "--finish")
	if code != 0 {
		t.Fatalf("migrate --finish: %d", code)
	}
	has(t, e.ok("migrate", "--plan"), "store main, model", "the store cannot plan its change")
	e.fails(1, `no migration "nothing"`, "migrate", "--run", "nothing")
	e.fails(1, `no migration "retouch"`, "migrate", "--run", "retouch", "--tenant", "acme")
}

// TestTopicsCommand: reasonrd topics lists the broker topics the
// configuration needs, as names or as JSON.
func TestTopicsCommand(t *testing.T) {
	e := newEnv(t, testmodels.Dir("taxi"), "")
	e.ok("topics")
	var js struct {
		Version int
		Topics  []struct{ Name, Component string }
	}
	if err := json.Unmarshal([]byte(e.ok("topics", "--format", "json", "--test")), &js); err != nil || js.Version != 1 {
		t.Fatalf("topics json: %+v %v", js, err)
	}
	e.fails(2, `unknown format "xml"`, "topics", "--format", "xml")
}
