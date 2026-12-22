package testrun

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

func command(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut strings.Builder
	code := Command(args, &out, &errOut, Env{})
	return code, out.String(), errOut.String()
}

// TestBench: reasonrd test --bench measures each test's when step; against
// a baseline it shows the previous number, and a step much slower fails.
func TestBench(t *testing.T) {
	bank := testmodels.Dir("bank")
	code, out, errOut := command(t, "--bench", "--bench-time", "5ms", "--run", "opens once|within the overdraft", "--format", "json", bank)
	var list []Bench
	if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list) != 2 || list[0].N == 0 || list[0].NsPerOp <= 0 {
		t.Fatalf("bench: %d %s %s", code, out, errOut)
	}
	base := filepath.Join(t.TempDir(), "base.json")
	// A baseline a thousand times faster: every step is slower now.
	for i := range list {
		list[i].NsPerOp /= 1000
	}
	data, _ := json.Marshal(list)
	if err := os.WriteFile(base, data, 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ = command(t, "--bench", "--bench-time", "5ms", "--run", "opens once|within the overdraft", "--baseline", base, bank)
	if !strings.Contains(out, "ns/op") || !strings.Contains(out, "(was ") || !strings.Contains(out, "SLOWER") || code != 1 {
		t.Fatalf("bench against a baseline: %d\n%s", code, out)
	}
	if code, _, errOut := command(t, "--bench", "--baseline", filepath.Join(t.TempDir(), "none.json"), bank); code != 2 || !strings.Contains(errOut, "--baseline:") {
		t.Fatalf("no baseline: %d %s", code, errOut)
	}
	if code, _, errOut := command(t, "--bench", "--run", "(", bank); code != 2 || !strings.Contains(errOut, "--run:") {
		t.Fatalf("a bad --run: %d %s", code, errOut)
	}
}

// TestImpactSelection: --impact runs the tests a reasonr impact report
// selects and says how many of how many; a full run says why.
func TestImpactSelection(t *testing.T) {
	bank := testmodels.Dir("bank")
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	sel := write("sel.json", `{"version":1,"base":"main","full":false,"models":[{"model":"","total":9,"ui":false,"tests":{"An account opens once":[]},"skipped":["x"]}]}`)
	code, out, errOut := command(t, "--impact", sel, bank)
	if code != 0 || !strings.Contains(out+errOut, "base: running 1 of 9 tests, 1 skipped") {
		t.Fatalf("a selection: %d\n%s%s", code, out, errOut)
	}
	full := write("full.json", `{"version":1,"base":"main","full":true,"reasons":["reasonr.yaml changed"],"models":[]}`)
	code, out, errOut = command(t, "--impact", full, bank)
	if code != 0 || !strings.Contains(out+errOut, "full run: reasonr.yaml changed") {
		t.Fatalf("a full run: %d\n%s%s", code, out, errOut)
	}
	if code, _, _ := command(t, "--impact", write("bad.json", "{"), bank); code == 0 {
		t.Fatal("a broken report")
	}
}

// TestCommandErrors: --coverage's reports and their drivers, unknown
// drivers and a CPU profile.
func TestCommandErrors(t *testing.T) {
	bank := testmodels.Dir("bank")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--coverage", "nope", bank}, `unknown report "nope"`},
		{[]string{"--coverage", "ui", bank}, "ui is counted on the web driver"},
		{[]string{"--coverage", "ui", "--driver", "memory,mobile", bank}, "--driver mobile needs a binary that links the mobile driver"},
		{[]string{"--driver", "pigeon", bank}, `unknown driver "pigeon"`},
	} {
		if code, _, errOut := command(t, c.args...); code == 0 || !strings.Contains(errOut, c.want) {
			t.Errorf("%v: %d %s", c.args, code, errOut)
		}
	}
	prof := filepath.Join(t.TempDir(), "cpu.out")
	if code, _, errOut := command(t, "--cpuprofile", prof, "--run", "opens once", bank); code != 0 {
		t.Fatalf("--cpuprofile: %d %s", code, errOut)
	}
	if st, err := os.Stat(prof); err != nil || st.Size() == 0 {
		t.Fatalf("no profile: %v", err)
	}
}
