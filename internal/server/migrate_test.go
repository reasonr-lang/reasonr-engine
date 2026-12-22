package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// TestMigratePersonal: a field that becomes @sensitive is sealed in the
// rows already stored when reasonrd migrate brings the store to the model,
// and opened again when it stops being; its value reads the same.
func TestMigratePersonal(t *testing.T) {
	dir := t.TempDir()
	// model writes the client with its phone field named field, @sensitive
	// or not, renamed from was ("" — not renamed).
	model := func(sensitive bool, field, was string) {
		mark := map[bool]string{true: "@sensitive ", false: ""}[sensitive]
		if was != "" {
			mark += "@was(" + was + ") "
		}
		src := "role clerk\n\naggregate Client\n  id uuid\n  " + mark + field + " string?\n\n  @mcp(hidden)\n  command(clerk) Join(number string)\n    joined(number: number)\n\n  event joined(" + map[bool]string{true: "@sensitive ", false: ""}[sensitive] + "number string?)\n    " + field + " = number\n"
		if err := os.WriteFile(filepath.Join(dir, "m.rr"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	model(false, "phone", "")
	e := newEnv(t, dir, "")
	const c1 = "00000000-0000-4000-8000-0000000000c1"
	e.ok("call", "--role", "clerk", "Client:"+c1+".Join", `{"number": "+15550100"}`)
	if !strings.Contains(string(e.store.Dump()), "+15550100") {
		t.Fatal("the plain field is not in the store as it is")
	}
	// The unit's outbox entry is its history as it was written: only the
	// rows are brought to the model.
	if _, err := e.store.Trim(t.Context(), 1, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	model(true, "phone", "")
	e.fails(1, "E1109", "migrate")
	e.ok("migrate", "--stopped")
	if strings.Contains(string(e.store.Dump()), "+15550100") {
		t.Fatal("the field became @sensitive and the store keeps it in the clear")
	}
	has(t, e.ok("query", "[Client].limit(5)"), `"phone":"+15550100"`)
	// renamed, it is sealed again under its new name
	model(true, "mobile", "phone")
	e.ok("migrate", "--stopped")
	if strings.Contains(string(e.store.Dump()), "+15550100") {
		t.Fatal("the renamed field is in the clear")
	}
	has(t, e.ok("query", "[Client].limit(5)"), `"mobile":"+15550100"`)
	model(false, "mobile", "")
	e.ok("migrate", "--stopped")
	if !strings.Contains(string(e.store.Dump()), "+15550100") {
		t.Fatal("the field stopped being @sensitive and is still sealed")
	}
	has(t, e.ok("query", "[Client].limit(5)"), `"mobile":"+15550100"`)
}
