package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestTelemetrySwitches: reasonrd telemetry set keeps a switch in the main
// store for the scope asked, show lists it beside the values in effect,
// reset removes it and log keeps both changes with the operator; a key, a
// value, a tenant, a context or a method the environment has not is
// refused.
func TestTelemetrySwitches(t *testing.T) {
	e := newEnv(t, testmodels.Dir("bank"), "")
	has(t, e.ok("telemetry", "set", "logs.level=debug", "--for", "2h"), "logs.level=debug for", "until ")
	has(t, e.ok("telemetry", "set", "traces.sample=100%", "--context", "Accounts", "--for", "0"), "traces.sample=100% for", "no expiry")
	has(t, e.ok("telemetry", "set", "logs.level=warn", "--tenant", "default", "--method", "Accounts.Account.Transfer"), "logs.level=warn")
	show := e.ok("telemetry", "show")
	has(t, show, "KEY", "logs.level", "debug", "traces.sample", "100%", "never", "In effect for the environment:", "logs.level=debug")
	var js struct {
		Switches []struct {
			Key, Value string
		}
		Environment []struct{ Key, Value, From string }
	}
	if err := json.Unmarshal([]byte(e.ok("telemetry", "show", "--format", "json")), &js); err != nil || len(js.Switches) != 3 || len(js.Environment) != 2 {
		t.Fatalf("show --format json: %+v %v", js, err)
	}
	has(t, e.ok("telemetry", "reset", "logs.level"), "reset: logs.level of")
	has(t, e.ok("telemetry", "reset", "--context", "Accounts"), "reset: every switch of")
	log := e.ok("telemetry", "log")
	has(t, log, "AT", operator(), "logs.level=debug", "reset logs.level", "reset")
	if n := strings.Count(log, "\n"); n != 6 {
		t.Fatalf("the journal: %d lines\n%s", n, log)
	}

	e.fails(2, "key=value", "telemetry", "set", "logs.level")
	e.fails(2, "telemetry set logs.level", "telemetry", "set")
	e.fails(2, "", "telemetry", "set", "logs.level=loud")
	e.fails(2, "", "telemetry", "set", "nothing=1")
	e.fails(2, "", "telemetry", "reset", "nothing")
	e.fails(2, `tenant "acme" is not in tenants`, "telemetry", "set", "logs.level=info", "--tenant", "acme")
	e.fails(2, `no bounded context "Nowhere"`, "telemetry", "set", "logs.level=info", "--context", "Nowhere")
	e.fails(2, `no method "Accounts.Account.Fly"`, "telemetry", "set", "logs.level=info", "--method", "Accounts.Account.Fly")
	e.fails(2, "reasonrd: telemetry metrics", "telemetry")
	e.fails(2, "reasonrd: telemetry metrics", "telemetry", "fly")
}

// TestTelemetryCatalog: the metrics' catalog, the rule file of the
// models' objectives and Grafana's dashboards of their public methods.
func TestTelemetryCatalog(t *testing.T) {
	e := newEnv(t, testmodels.Dir("bank"), "")
	var out, errOut strings.Builder
	if code := telemetryCommand(t.Context(), []string{"metrics"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "|") {
		t.Fatalf("metrics: %d %s", code, errOut.String())
	}
	out.Reset()
	if code := telemetryCommand(t.Context(), []string{"metrics", "--format", "json"}, &out, &errOut); code != 0 || !json.Valid([]byte(out.String())) {
		t.Fatalf("metrics json: %d %s", code, errOut.String())
	}
	if code := telemetryCommand(t.Context(), []string{"metrics", "--format", "xml"}, &out, &errOut); code != 2 {
		t.Fatalf("metrics xml: %d", code)
	}
	if code := telemetryCommand(t.Context(), []string{"metrics", "extra"}, &out, &errOut); code != 2 {
		t.Fatalf("metrics extra: %d", code)
	}
	out.Reset()
	if code := telemetryCommand(t.Context(), []string{"rules"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "groups:") {
		t.Fatalf("rules: %d %s %s", code, out.String(), errOut.String())
	}
	out.Reset()
	if code := telemetryCommand(t.Context(), []string{"rules", "--config", e.config}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "groups:") {
		t.Fatalf("rules --config: %d %s", code, errOut.String())
	}
	has(t, e.ok("telemetry", "rules"), "groups:")
	if code := telemetryCommand(t.Context(), []string{"rules", "--config", filepath.Join(e.dir, "none.yaml")}, &out, &errOut); code != 2 {
		t.Fatalf("rules of no configuration: %d", code)
	}
	dir := filepath.Join(e.dir, "dash")
	listed := e.ok("telemetry", "dashboards", "--out", dir)
	files, _ := os.ReadDir(dir)
	if len(files) == 0 || strings.Count(listed, "\n") != len(files) {
		t.Fatalf("dashboards: %v\n%s", files, listed)
	}
	for _, f := range files {
		data, _ := os.ReadFile(filepath.Join(dir, f.Name()))
		if !json.Valid(data) {
			t.Fatalf("%s: not JSON", f.Name())
		}
	}
	e.fails(2, "--out <dir>", "telemetry", "dashboards")
}
