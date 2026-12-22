package server

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const perfModel = `role clerk

aggregate Counter
  id uuid
  n int

  command(clerk) Add(by int)
    added(by: by)

  event added(by int)
    n = n + by
`

// perfModule writes a model with a performance test whose then is then.
func perfModule(t *testing.T, then string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"m.rr": perfModel,
		"m.perf.rr": `test "Adds"
  when
    let c = new Counter.Id
    [c].Add(by: 1).as(clerk)
  then
` + then,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestPerfModes: reasonrd perf's modes on a small model, each with its
// report — capacity's limit, stress's first break, spike's recovery,
// soak's windows, scalability's configurations — and the flags refused.
func TestPerfModes(t *testing.T) {
	if testing.Short() {
		t.Skip("load — not with -short")
	}
	perfRun := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := perfCommand(context.Background(), args, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	holds := perfModule(t, "    stats.errors == 0\n")
	breaks := perfModule(t, "    stats.errors > 0\n")

	code, out, log := perfRun("stress", "--rate", "20/s", "--duration", "300ms", breaks)
	if code != 1 || !strings.Contains(out, "(stress)") || !strings.Contains(out, "broke first: the check stats.errors > 0") || !strings.Contains(log, "breaks:") {
		t.Fatalf("stress: %d\n%s%s", code, out, log)
	}
	code, out, log = perfRun("capacity", "--rate", "20/s", "--duration", "300ms", breaks)
	if code != 1 || !strings.Contains(out, "limit:") || !strings.Contains(log, "does not hold") {
		t.Fatalf("capacity: %d\n%s%s", code, out, log)
	}
	code, out, log = perfRun("soak", "--rate", "20/s", "--duration", "600ms", "--window", "300ms", "--ramp", "0s", holds)
	if code != 0 || !strings.Contains(out, "window 2:") || !strings.Contains(log, "window 1:") {
		t.Fatalf("soak: %d\n%s%s", code, out, log)
	}
	code, out, log = perfRun("spike", "--rate", "10/s", "--spike", "2", "--duration", "300ms", holds)
	if code != 0 || !strings.Contains(out, "after the spike") {
		t.Fatalf("spike: %d\n%s%s", code, out, log)
	}
	cfg := filepath.Join(t.TempDir(), "engine.yaml")
	if err := os.WriteFile(cfg, []byte("stores:\n  main: { type: memory }\nstate: main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, log = perfRun("scalability", "--configs", cfg+","+cfg, "--rate", "20/s", "--duration", "300ms", breaks)
	if !strings.Contains(out, "(scalability)") || strings.Count(log, "capacity ") != 2 {
		t.Fatalf("scalability: %d\n%s%s", code, out, log)
	}

	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "reasonrd perf smoke|load"},
		{[]string{"fly"}, `mode "fly"`},
		{[]string{"smoke", "--rate", "fast", holds}, `--rate "fast"`},
		{[]string{"smoke", "--run", "(", holds}, "--run:"},
		{[]string{"smoke", "--run", "Nothing", holds}, "has no *.perf.rr tests"},
		{[]string{"smoke", "--baseline", filepath.Join(holds, "none.json"), holds}, "--baseline:"},
		{[]string{"scalability", holds}, "--configs a.yaml,b.yaml"},
		{[]string{"smoke", "--cpuprofile", filepath.Join(holds, "no", "dir", "cpu"), holds}, "--cpuprofile:"},
		{[]string{"smoke", filepath.Join(holds, "none")}, "reasonrd perf:"},
	} {
		if code, _, log := perfRun(c.args...); code != 2 || !strings.Contains(log, c.want) {
			t.Errorf("perf %v: %d %s", c.args, code, log)
		}
	}
}
