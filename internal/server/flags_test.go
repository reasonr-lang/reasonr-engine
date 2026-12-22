package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/port/flags"
)

var testFlag = flags.Declare(&flags.Flag{Name: "test.commands", Owner: "reasonr-engine", Since: "0.8.0", On: "0.8.1", Remove: "0.8.3",
	Doc: "A flag of the commands' tests"})

// TestFlagsCommand: reasonrd flags lists the run-time flags with their
// releases and state, as text or JSON, and the settings that flip each;
// REASONR_FLAGS sets them, a name no flag has is reported.
func TestFlagsCommand(t *testing.T) {
	var out, errOut strings.Builder
	if code := flagsCommand(nil, &out, &errOut); code != 0 {
		t.Fatalf("flags: %d %s", code, errOut.String())
	}
	has(t, out.String(), "test.commands", "on ", "(default on; reasonr-engine; since 0.8.0, on by default in 0.8.1, the old path goes in 0.8.3) A flag of the commands' tests")
	out.Reset()
	if code := flagsCommand([]string{"--format", "json"}, &out, &errOut); code != 0 {
		t.Fatal(errOut.String())
	}
	var js struct {
		Flags []flagState `json:"flags"`
	}
	if err := json.Unmarshal([]byte(out.String()), &js); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range js.Flags {
		found = found || f.Name == "test.commands" && f.Default && f.Enabled
	}
	if !found {
		t.Fatalf("json: %s", out.String())
	}
	out.Reset()
	if code := flagsCommand([]string{"--flipped"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "-test.commands\n") {
		t.Fatalf("flipped: %d %s", code, out.String())
	}
	cfg := filepath.Join(t.TempDir(), "engine.yaml")
	if err := os.WriteFile(cfg, []byte("stores:\n  main: { type: memory }\nstate: main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := flagsCommand([]string{"--config", cfg}, &out, &errOut); code != 0 {
		t.Fatal(errOut.String())
	}
	if code := flagsCommand([]string{"--config", cfg + ".none"}, &out, &errOut); code != 2 {
		t.Fatalf("no configuration: %d", code)
	}
	if code := flagsCommand([]string{"--fly"}, &out, &errOut); code != 2 {
		t.Fatalf("an unknown flag: %d", code)
	}

	t.Cleanup(testFlag.Reset)
	t.Setenv(flags.Env, "-test.commands,nothing.such")
	errOut.Reset()
	if err := applyEnvFlags(&errOut); err != nil || testFlag.Enabled() || !strings.Contains(errOut.String(), "no flag nothing.such") {
		t.Fatalf("REASONR_FLAGS: %v %v %s", err, testFlag.Enabled(), errOut.String())
	}
}

// TestAPIUsage: reasonrd api usage reads the calls of the external API by
// version and method from an instance's metrics; an instance without them
// is reported.
func TestAPIUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintln(w, `# HELP reasonr_api_calls_total calls`)
		fmt.Fprintln(w, `reasonr_api_calls_total{method="Order.Card",version="2"} 7`)
		fmt.Fprintln(w, `reasonr_api_calls_total{method="Order.Place",version="1"} 3`)
		fmt.Fprintln(w, `reasonr_api_calls_total{method="Order.Card",version="1"} 1e+01`)
	}))
	defer srv.Close()
	var out, errOut strings.Builder
	if code := apiCommand(t.Context(), []string{"usage", "--url", srv.URL + "/"}, &out, &errOut); code != 0 {
		t.Fatalf("api usage: %d %s", code, errOut.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[1], "1 ") || !strings.Contains(lines[1], "Order.Card") || !strings.Contains(lines[1], "10") ||
		!strings.Contains(lines[2], "Order.Place") || !strings.HasPrefix(lines[3], "2 ") {
		t.Fatalf("the table:\n%s", out.String())
	}
	missing := httptest.NewServer(http.NotFoundHandler())
	defer missing.Close()
	if code := apiCommand(t.Context(), []string{"usage", "--url", missing.URL}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "telemetry.metrics") {
		t.Fatalf("no metrics: %d %s", code, errOut.String())
	}
	if code := apiCommand(t.Context(), []string{"usage", "--url", "http://127.0.0.1:1"}, &out, &errOut); code != 1 {
		t.Fatalf("no instance: %d", code)
	}
	if code := apiCommand(t.Context(), nil, &out, &errOut); code != 2 {
		t.Fatalf("no subcommand: %d", code)
	}
	if code := apiCommand(t.Context(), []string{"usage", "--fly"}, &out, &errOut); code != 2 {
		t.Fatalf("an unknown flag: %d", code)
	}
}

// TestPushKeys: reasonrd push keys prints a new VAPID key pair.
func TestPushKeys(t *testing.T) {
	var out, errOut strings.Builder
	if code := pushCommand([]string{"keys"}, &out, &errOut); code != 0 || !strings.HasPrefix(out.String(), "private: ") || !strings.Contains(out.String(), "\npublic:  ") {
		t.Fatalf("push keys: %d %s", code, out.String())
	}
	if code := pushCommand(nil, &out, &errOut); code != 2 {
		t.Fatalf("no subcommand: %d", code)
	}
}
