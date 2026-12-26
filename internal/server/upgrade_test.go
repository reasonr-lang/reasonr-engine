package server

import (
	"bytes"
	"context"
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
