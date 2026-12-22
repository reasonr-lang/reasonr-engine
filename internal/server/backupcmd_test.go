package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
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
