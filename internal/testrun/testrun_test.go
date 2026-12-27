package testrun

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/golden"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

func load(t testing.TB, dir, tenant string) *reasonr.Model {
	t.Helper()
	m, err := reasonr.Build(dir, reasonr.Options{Extension: tenant, Test: true})
	if err != nil {
		t.Fatalf("%s: %v", dir, err)
	}
	return m
}

// TestExamples: the RFC example tests pass on the base model and on a
// tenant, and execution is deterministic.
func TestExamples(t *testing.T) {
	for _, c := range []struct{ dir, tenant string }{
		{"taxi", ""}, {"taxi", "acme"}, {"bank", ""}, {"machines", ""}, {"zones", ""}, {"history", ""}, {"scopes", ""}, {"filters", ""}, {"traits", ""}, {"rolenotes", ""}, {"aclqueries", ""}, {"externals", ""}, {"roles", ""}, {"totals", ""}, {"textsearch", ""}, {"rolescopes", ""}, {"files", ""}, {"natives", ""}, {"sorts", ""}, {"stdroles", ""}, {"fanout", ""}, {"aclroles", ""}, {"meanwhile", ""}, {"timerprepare", ""}, {"analytics", ""}, {"extensions", ""}, {"extensions", "acme"},
	} {
		m := load(t, testmodels.Dir(c.dir), c.tenant)
		rep, err := Run(context.Background(), m, Options{CheckDeterminism: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Tests) == 0 {
			t.Errorf("%s %s: no tests", c.dir, c.tenant)
		}
		if rep.Failed() > 0 {
			var b bytes.Buffer
			_ = WriteText(&b, rep, false)
			t.Errorf("%s %s:\n%s", c.dir, c.tenant, b.String())
		}
	}
}

// TestBroken: "broken" tests fail with the expected messages; the golden
// files are the text reports (with and without -v) and the JSON one.
func TestBroken(t *testing.T) {
	m := load(t, filepath.Join("testdata", "broken"), "")
	rep, err := Run(context.Background(), m, Options{CheckDeterminism: true})
	if err != nil {
		t.Fatal(err)
	}
	rep.Module = "broken"
	for i := range rep.Tests {
		rep.Tests[i].Duration = 0 // the time is not compared in the golden file
	}
	if rep.Failed() != len(rep.Tests)-2 {
		t.Errorf("%d of %d failed, only the last two tests should pass", rep.Failed(), len(rep.Tests))
	}
	var text, short, js bytes.Buffer
	if err := WriteText(&text, rep, true); err != nil {
		t.Fatal(err)
	}
	if err := WriteText(&short, rep, false); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(&js, []*Report{rep}, true); err != nil {
		t.Fatal(err)
	}
	golden.Check(t, filepath.Join("testdata", "broken.txt"), text.Bytes())
	golden.Check(t, filepath.Join("testdata", "broken.short.txt"), short.Bytes())
	golden.Check(t, filepath.Join("testdata", "broken.json"), js.Bytes())
}

func TestRunFilter(t *testing.T) {
	m := load(t, filepath.Join("testdata", "broken"), "")
	rep, err := Run(context.Background(), m, Options{Run: regexp.MustCompile("Passes")})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Tests) != 1 || !rep.Tests[0].Passed() {
		t.Fatalf("tests: %+v", rep.Tests)
	}
}

// BenchmarkTaxi runs every taxi test (the target: < 50 ms).
func BenchmarkTaxi(b *testing.B) {
	m := load(b, testmodels.Dir("taxi"), "")
	for range b.N {
		if _, err := Run(context.Background(), m, Options{}); err != nil {
			b.Fatal(err)
		}
	}
}

// TestTransitions: --coverage transitions lists the transitions of state machines
// that no test went through, and only those (compiler plan 0031).
func TestTransitions(t *testing.T) {
	m := load(t, testmodels.Dir("machines"), "")
	all, err := Run(context.Background(), m, Options{Coverage: Coverage{Transitions: true}, Run: regexp.MustCompile("^$")})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Run(context.Background(), m, Options{Coverage: Coverage{Transitions: true}})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.UncoveredMoves) == 0 || len(rep.UncoveredMoves) >= len(all.UncoveredMoves) {
		t.Fatalf("without tests %d uncovered, with them %d: %v", len(all.UncoveredMoves), len(rep.UncoveredMoves), rep.UncoveredMoves)
	}
	t.Logf("uncovered: %v", rep.UncoveredMoves)
}

// TestModelCoverage: --coverage model lists the public commands and queries
// no test step calls, the events no test raises and the errors no test
// expects — a query the steps reach only through another is listed.
func TestModelCoverage(t *testing.T) {
	m := load(t, testmodels.Dir("history"), "")
	none, err := Run(context.Background(), m, Options{Coverage: Coverage{Model: true}, Run: regexp.MustCompile("^$")})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Run(context.Background(), m, Options{Coverage: Coverage{Model: true}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"command Account.Open: no test calls it", "event Account.opened: no test raises it", "query Account.History: no test calls it"} {
		if !slices.Contains(none.UncoveredMembers, want) {
			t.Errorf("without tests, %q is not listed: %v", want, none.UncoveredMembers)
		}
	}
	for _, got := range []string{"command Account.Open: no test calls it", "command Account.Close: no test calls it", "event Account.deposited: no test raises it", "query Account.Look: no test calls it"} {
		if slices.Contains(rep.UncoveredMembers, got) {
			t.Errorf("%q is listed though the tests touch it: %v", got, rep.UncoveredMembers)
		}
	}
	if !slices.Contains(rep.UncoveredMembers, "query Account.History: no test calls it") {
		t.Errorf("a query only Look calls is not listed: %v", rep.UncoveredMembers)
	}
}

// TestBranchCoverage: --coverage branches lists the arms no test took, by
// file and line; a run counts its own (compiler plan 0049, T5).
func TestBranchCoverage(t *testing.T) {
	m := load(t, testmodels.Dir("files"), "")
	none, err := Run(context.Background(), m, Options{Coverage: Coverage{Branches: true}, Run: regexp.MustCompile("^$")})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Run(context.Background(), m, Options{Coverage: Coverage{Branches: true}})
	if err != nil {
		t.Fatal(err)
	}
	if none.Branches == 0 || len(none.UncoveredBranches) != none.Branches {
		t.Fatalf("without tests: %d of %d arms uncovered", len(none.UncoveredBranches), none.Branches)
	}
	if len(rep.UncoveredBranches) >= len(none.UncoveredBranches) {
		t.Fatalf("with the tests %d arms uncovered, without %d", len(rep.UncoveredBranches), len(none.UncoveredBranches))
	}
	// The model's coverage: the arms taken of all, without tests none.
	if pct, ok := none.ModelCoverage(); !ok || pct != 0 {
		t.Errorf("the coverage without tests: %v %v", pct, ok)
	}
	if pct, ok := rep.ModelCoverage(); !ok || pct <= 0 || pct >= 100 {
		t.Errorf("the coverage with the tests: %v %v", pct, ok)
	}
	var out strings.Builder
	if err := WriteJSON(&out, []*Report{rep}, false); err != nil || !strings.Contains(out.String(), `"coverage": {`) || !strings.Contains(out.String(), `"branches": {`) {
		t.Errorf("the JSON's coverage: %v %s", err, out.String())
	}
	// Upload's size check is taken both ways by its two tests.
	for _, a := range rep.UncoveredBranches {
		if strings.Contains(a, "(Driver.Upload)") {
			t.Errorf("an arm of Upload the tests take: %s", a)
		}
	}
	if !slices.ContainsFunc(none.UncoveredBranches, func(a string) bool { return strings.Contains(a, "docs.rr:") && strings.Contains(a, "(Driver.Upload)") }) {
		t.Errorf("without tests Upload's arms are not listed: %v", none.UncoveredBranches)
	}
}

// TestInvariantCoverage: an @invariant error asks no test for it; one a
// test does get is listed, since its mark is wrong.
func TestInvariantCoverage(t *testing.T) {
	m := load(t, testmodels.Dir("invariants"), "")
	rep, err := Run(context.Background(), m, Options{Coverage: Coverage{Model: true}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"error Counter.notPositive: @invariant, but a test gets it"}
	if !slices.Equal(rep.UncoveredMembers, want) {
		t.Errorf("uncovered %v, expected %v", rep.UncoveredMembers, want)
	}
}

// TestExcluded: the base tests an extension excludes are listed with their
// reasons; with --compare they run, and their failures do not fail the
// run (compiler plan 0068).
func TestExcluded(t *testing.T) {
	dir := filepath.Join("testdata", "excluded")
	m := load(t, dir, "acme")
	rep, err := Run(context.Background(), m, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Tests) != 1 || rep.Failed() != 0 || len(rep.Excluded) != 2 {
		t.Fatalf("tests %d, failed %d, excluded %+v", len(rep.Tests), rep.Failed(), rep.Excluded)
	}
	for _, x := range rep.Excluded {
		if x.Result != nil || x.Extension != "acme" || !strings.Contains(x.At, "extensions/acme/order.rr:") {
			t.Errorf("excluded: %+v", x)
		}
	}
	cm, err := reasonr.Build(dir, reasonr.Options{Extension: "acme", Test: true, Compare: true})
	if err != nil {
		t.Fatal(err)
	}
	rep, err = Run(context.Background(), cm, Options{compare: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Tests) != 1 || rep.Failed() != 0 || len(rep.Excluded) != 2 {
		t.Fatalf("compare: tests %d, failed %d, excluded %d", len(rep.Tests), rep.Failed(), len(rep.Excluded))
	}
	got := map[string]bool{}
	for _, x := range rep.Excluded {
		got[x.Name] = x.Result != nil && x.Result.Passed()
	}
	if got["A large order is placed"] || !got["A small order is placed"] {
		t.Errorf("compare: %v", got)
	}
	var b bytes.Buffer
	rep.Module = "excluded"
	if err := WriteText(&b, rep, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--- EXCLUDED: A large order is placed (acme: acme limits an order to 1000, ", "; with the extension it fails", "; with the extension it passes", "tests: 1, excluded: 2"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
}

// TestNotRun: a driver with no stand leaves its tests not run, with the
// reason, instead of failing the run.
func TestNotRun(t *testing.T) {
	m := load(t, filepath.Join("testdata", "excluded"), "")
	stand := Driver{Name: "web", New: func(context.Context, int) (reasonr.Driver, func(), error) {
		return nil, nil, fmt.Errorf("chromium: %w", ErrNoStand)
	}}
	rep, err := Run(context.Background(), m, Options{Drivers: []Driver{{Name: "memory"}, stand}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Tests) != 3 || rep.Failed() != 0 || len(rep.NotRun) != 3 || rep.NotRun[0].Driver != "web" {
		t.Fatalf("tests %d, failed %d, not run %+v", len(rep.Tests), rep.Failed(), rep.NotRun)
	}
	rep, err = Run(context.Background(), m, Options{Unavailable: map[string]string{"mobile": "no emulator"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Tests) != 0 || len(rep.NotRun) != 3 || rep.NotRun[0].Reason != "no emulator" {
		t.Fatalf("tests %d, not run %+v", len(rep.Tests), rep.NotRun)
	}
}

// TestModelFileRun: reasonrd test runs the tests of a test model file
// without the sources; a failed test shows its scenario in words, and the
// excluded base tests run only with --compare (compiler plan 0068).
func TestModelFileRun(t *testing.T) {
	write := func(dir, ext string) string {
		m, err := reasonr.Build(dir, reasonr.Options{Extension: ext, Test: true, Compare: true})
		if err != nil {
			t.Fatal(err)
		}
		data, err := m.Encode()
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "model.rrm")
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	var out, errOut bytes.Buffer
	broken := write(filepath.Join("testdata", "broken"), "")
	if code := Command([]string{broken}, &out, &errOut, Env{}); code != 1 {
		t.Fatalf("broken: exit %d\n%s%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "--- FAIL: ") || !strings.Contains(out.String(), "    | ") {
		t.Errorf("no scenario in words in:\n%s", out.String())
	}
	acme := write(filepath.Join("testdata", "excluded"), "acme")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{acme}, "tests: 1, excluded: 2"},
		{[]string{"--compare", acme}, "; with the extension it fails"},
	} {
		out.Reset()
		errOut.Reset()
		if code := Command(c.args, &out, &errOut, Env{}); code != 0 {
			t.Fatalf("%v: exit %d\n%s%s", c.args, code, out.String(), errOut.String())
		}
		if !strings.Contains(out.String(), c.want) {
			t.Errorf("%v: no %q in:\n%s", c.args, c.want, out.String())
		}
	}
}

// TestContracts: reasonrd test --contracts runs each consumer's contract
// tests against the base, not the base's own (compiler plan 0068).
func TestContracts(t *testing.T) {
	dir := t.TempDir()
	src := testmodels.Dir("extensions")
	var out, errOut bytes.Buffer
	if code := reasonr.Command([]string{"build", "--contract", "--extension", "acme", "-o", filepath.Join(dir, "acme.contract"), src}, &out, &errOut); code != 0 {
		t.Fatalf("build --contract: %d %s", code, errOut.String())
	}
	out.Reset()
	if code := Command([]string{"--contracts", dir, src}, &out, &errOut, Env{}); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "[contract-acme]\ttests: 1") {
		t.Errorf("not the contract's test alone:\n%s", out.String())
	}
}
