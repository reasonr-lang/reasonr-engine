package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestBackupCommands: reasonrd export writes a tenant — its entities, its
// history, its timers — reasonrd import loads it into another
// environment's empty tenant, and reasonrd verify reads every entity
// there as the model's type.
func TestBackupCommands(t *testing.T) {
	model := testmodels.Dir("timerprepare")
	src := newEnv(t, model, servedBank)
	src.serving()
	const o1 = "00000000-0000-4000-8000-0000000000a1"
	src.ok("call", "--role", "clerk", "Tariff:t1.Set", `{"tariffPrice": 5}`)
	src.ok("call", "--role", "clerk", "Order:"+o1+".Place", `{"withTariff": "t1", "startPrice": 3}`)
	src.events(2)
	file := filepath.Join(src.dir, "default.jsonl")
	code, _, log := src.run("export", "--out", file)
	if code != 0 || !strings.Contains(log, "tenant default: 2 entities, 0 files, 2 events, 1 timers") {
		t.Fatalf("export: %d %s", code, log)
	}
	whole := src.ok("export")
	if data, _ := os.ReadFile(file); strings.Count(string(data), "\n") != strings.Count(whole, "\n") {
		t.Fatalf("the export to a file and to stdout differ:\n%s\n%s", data, whole)
	}

	dst := newEnv(t, model, "events: main\n")
	has(t, dst.ok("import", "--in", file), "tenant default: 2 entities, 0 files, 2 events, 1 timers")
	has(t, dst.ok("verify"), "tenant default: 2 entities, 0 problems")
	has(t, dst.ok("query", "[Order].limit(5)"), `"price":3`)
	has(t, dst.ok("export"), `"timer":`, `"event":"Order.placed"`)
	// an import again changes nothing: the entities put as they were, the
	// archived events kept once
	dst.ok("import", "--in", file)
	if code, _, log := dst.run("export", "--out", filepath.Join(dst.dir, "again.jsonl")); code != 0 || !strings.Contains(log, "2 entities, 0 files, 2 events, 1 timers") {
		t.Fatalf("after an import again: %d %s", code, log)
	}
	dst.fails(2, "reasonrd import:", "import", "--in", filepath.Join(src.dir, "none.jsonl"))
	dst.fails(2, "reasonrd export:", "export", "--out", filepath.Join(src.dir, "no", "such", "dir"))
}

// TestBackupOfContexts: a tenant whose bounded context keeps its own main
// store is exported from both — the entities, the history, the counters,
// the keys — and imported into an environment of the same layout.
func TestBackupOfContexts(t *testing.T) {
	model := testmodels.Dir("taxi")
	layout := "context_stores: [own]\ncontexts:\n  Dispatch: { main: own }\n"
	src := newEnv(t, model, servedBank)
	src.withStore("own", layout)
	src.serving()
	const (
		d1 = "00000000-0000-4000-8000-0000000000d1"
		c1 = "00000000-0000-4000-8000-0000000000c1"
	)
	src.ok("call", "--role", "admin", "Dispatch.Driver:"+d1+".Register", `{"driverName": "Dan", "driverCar": {"plate": "A1", "model": "Lada", "carClass": "economy"}}`)
	src.ok("call", "--as", "Ordering.Customer:"+c1, "Ordering.Customer:"+c1+".SignUp", `{"phoneNumber": "+79990000001"}`)
	src.events(1)
	for deadline := time.Now().Add(10 * time.Second); len(src.other("own").Events()) < 1; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("Dispatch's own store keeps no events")
		}
	}
	file := filepath.Join(src.dir, "default.jsonl")
	code, _, log := src.run("export", "--out", file)
	if code != 0 || !strings.Contains(log, "tenant default: 2 entities") || !strings.Contains(log, "2 events") {
		t.Fatalf("export: %d %s", code, log)
	}
	dst := newEnv(t, model, "events: main\n")
	dst.withStore("own", layout)
	has(t, dst.ok("import", "--in", file), "tenant default: 2 entities", "2 events")
	has(t, dst.ok("verify"), "tenant default: 2 entities, 0 problems")
	// Dispatch's history went to its own store
	var archived []string
	_ = dst.other("own").ArchivedEvents(t.Context(), "default", func(e port.EventRecord) error {
		archived = append(archived, e.Type+"."+e.Name)
		return nil
	})
	if len(archived) != 1 || !strings.HasPrefix(archived[0], "Dispatch.") {
		t.Fatalf("Dispatch's own store archived %v", archived)
	}
	if code, _, log := dst.run("export", "--out", filepath.Join(dst.dir, "again.jsonl")); code != 0 || !strings.Contains(log, "2 events") {
		t.Fatalf("export of the import: %d %s", code, log)
	}
	has(t, dst.ok("call", "--as", "Dispatch.Driver:"+d1, "Dispatch.Driver.MyState"), `"status":"offline"`)
	has(t, dst.ok("query", "[Ordering.Customer].limit(5)"), c1)
}
