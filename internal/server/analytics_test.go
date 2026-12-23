package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestAnalyticsCommands: reasonrd analytics rebuild takes a tenant's
// analytics rows anew from the event store, check compares the rollups with
// the rows, move builds the tenant's analytics in another store and then
// drops them in the one it left; bi is refused by a store without BI users.
func TestAnalyticsCommands(t *testing.T) {
	other := t.Name() + "-other"
	e := newEnv(t, testmodels.Dir("analytics"), servedBank+"analytics: main\n")
	data, _ := os.ReadFile(e.config)
	text := strings.Replace(string(data), "state: main", "  other: { type: shared, name: \""+other+"\" }\nstate: main", 1)
	if err := os.WriteFile(e.config, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shared.Delete(other) })
	e.serving()
	for i, c := range []string{"economy", "comfort", "economy"} {
		id := "00000000-0000-4000-8000-00000000000" + string(rune('1'+i))
		e.ok("call", "--role", "admin", "Ride:"+id+".Complete", `{"classCode": "`+c+`", "amount": "10", "minutesLate": 2, "driver": "d`+c+`"}`)
	}
	e.events(3)
	deadline := time.Now().Add(10 * time.Second)
	for {
		out := e.ok("call", "--role", "admin", "Ride.All")
		if strings.Contains(out, `"rides":3`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the analytics: %s", out)
		}
		time.Sleep(20 * time.Millisecond)
	}
	has(t, e.ok("analytics", "rebuild"), "tenant default: 3 rows")
	has(t, e.ok("analytics", "rebuild", "--tenant", "default"), "tenant default: 3 rows")
	has(t, e.ok("call", "--role", "admin", "Ride.All"), `"rides":3`)
	has(t, e.ok("analytics", "check"), "the rollups equal the rows")
	has(t, e.ok("analytics", "move", "--tenant", "default", "--to", "other"), "tenant default: 3 rows in other", "--drop-old")
	e.fails(1, "name the store it left", "analytics", "move", "--tenant", "default", "--to", "main", "--drop-old")
	// the switch: engine.yaml names the new store
	moved := strings.Replace(text, "  default: {}", "  default: { analytics: other }", 1)
	if err := os.WriteFile(e.config, []byte(moved), 0o644); err != nil {
		t.Fatal(err)
	}
	has(t, e.ok("analytics", "move", "--tenant", "default", "--to", "main", "--drop-old"), "its rows in main dropped")
	has(t, e.ok("call", "--role", "admin", "Ride.All"), `"rides":3`)
	// a stream's items, a line each
	export := e.ok("call", "--role", "admin", "Ride.Export")
	if strings.Count(export, "\n") != 2 || !strings.Contains(export, `"classCode":"economy"`) {
		t.Fatalf("a stream through reasonrd call: %q", export)
	}
	has(t, e.ok("analytics", "check"), "the rollups equal the rows")
	e.fails(1, "gives no BI users", "analytics", "bi", "--tenant", "default", "--out", filepath.Join(e.dir, "bi"))
	e.fails(2, "analytics rebuild --config", "analytics")
	e.fails(2, "analytics move --config", "analytics", "move")
	e.fails(1, `no store "none"`, "analytics", "move", "--tenant", "default", "--to", "none")
}

// TestAnalyticsStoreRequired: a model that searches aggregates of events
// does not start on stores without one for the analytics rows — every
// such query would fail — and says what to set.
func TestAnalyticsStoreRequired(t *testing.T) {
	e := newEnv(t, testmodels.Dir("analytics"), servedBank)
	e.fails(2, "set analytics: <store> in engine.yaml", "serve")
}
