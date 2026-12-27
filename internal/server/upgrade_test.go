package server

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestUpgradeTrial: reasonrd upgrade trial loads a tenant's export into a
// stand with the model it runs, brings the stand to the new model and
// reads every record as the new model's (compiler plan 0068).
func TestUpgradeTrial(t *testing.T) {
	model := testmodels.Dir("timerprepare")
	src := newEnv(t, model, servedBank)
	src.serving()
	src.ok("call", "--role", "clerk", "Tariff:t1.Set", `{"tariffPrice": 5}`)
	src.ok("call", "--role", "clerk", "Order:00000000-0000-4000-8000-0000000000a1.Place", `{"withTariff": "t1", "startPrice": 3}`)
	src.events(2)
	file := filepath.Join(src.dir, "default.jsonl")
	if code, _, log := src.run("export", "--out", file); code != 0 {
		t.Fatalf("export: %d %s", code, log)
	}
	stand := newEnv(t, model, "events: main\n")
	var out, errOut bytes.Buffer
	code := upgradeCommand(context.Background(), []string{"trial", "--config", stand.config, "--in", file, "--from", model, "--to", model}, &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "reasonrd upgrade trial: ok") || !strings.Contains(out.String(), "0 problems") {
		t.Fatalf("trial: %d\n%s\n%s", code, out.String(), errOut.String())
	}
}

// TestImportHistory: an import keeps who made each event in its source,
// when it was moved in and whether it was reconstructed of a state; a
// record that came without its history gets the start entry (compiler plan
// 0068).
func TestImportHistory(t *testing.T) {
	model := testmodels.Dir("timerprepare")
	src := newEnv(t, model, servedBank)
	src.serving()
	src.ok("call", "--role", "clerk", "Tariff:t1.Set", `{"tariffPrice": 5}`)
	src.ok("call", "--role", "clerk", "Order:00000000-0000-4000-8000-0000000000a1.Place", `{"withTariff": "t1", "startPrice": 3}`)
	src.events(2)
	file := filepath.Join(src.dir, "default.jsonl")
	if code, _, log := src.run("export", "--out", file); code != 0 {
		t.Fatalf("export: %d %s", code, log)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		switch {
		case strings.HasPrefix(l, `{"event":"Tariff.`):
			continue // the tariff comes without its history
		case strings.HasPrefix(l, `{"event":`):
			l = strings.TrimSuffix(l, "}") + `,"by":"role clerk","reconstructed":true}`
		}
		lines = append(lines, l)
	}
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := newEnv(t, model, "events: main\n")
	dst.ok("import", "--in", file)
	out := dst.ok("export")
	for _, want := range []string{`"event":"Order.placed"`, `"by":"role clerk"`, `"reconstructed":true`, `"moved":"`, `"event":"Tariff._moved"`} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in the export after the import:\n%s", want, out)
		}
	}
}
