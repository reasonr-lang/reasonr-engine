package testrun

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"sort"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// Microbenchmarks (reasonrd test --bench, compiler plan 0052, P5): the
// when step of each test, run again and again in memory on the state its
// given left, as ns/op and allocs/op; against a --baseline report a step
// 20 % slower (and 1 µs or more) is a regression.

// Bench is a test's when step measured.
type Bench struct {
	Test     string  `json:"test"`
	N        int     `json:"n"`
	NsPerOp  float64 `json:"nsPerOp"`
	Allocs   float64 `json:"allocsPerOp"`
	Baseline float64 `json:"baselineNsPerOp,omitempty"`
	Slower   bool    `json:"slower,omitempty"`
}

// RunBench measures the when step of the tests run matches, each for about
// d; base is a previous report by test (nil — none).
func RunBench(ctx context.Context, m *reasonr.Model, run *regexp.Regexp, d time.Duration, base map[string]Bench) ([]Bench, error) {
	var names []string
	for _, sc := range m.Scenarios() {
		if sc.Kind == reasonr.ScenarioTest && (run == nil || run.MatchString(sc.Name)) {
			names = append(names, sc.Name)
		}
	}
	sort.Strings(names)
	var out []Bench
	for _, name := range names {
		drv := MemoryDriver(m)
		given := &reasonr.GivenState{}
		res, err := m.RunScenario(ctx, name, drv, reasonr.TestOptions{Phase: reasonr.PhaseGiven, Given: given})
		if err != nil || len(res.Failures) > 0 {
			continue // a test whose given fails is measured by none
		}
		step := func(seed uint64) error {
			_, err := m.RunScenario(ctx, name, drv, reasonr.TestOptions{Seed: seed, Phase: reasonr.PhaseWhen, Given: given})
			return err
		}
		if err := step(1); err != nil { // warm up
			continue
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start, n := time.Now(), 0
		for time.Since(start) < d && n < 1_000_000 {
			if err := step(uint64(n + 2)); err != nil {
				return out, fmt.Errorf("%s: %w", name, err)
			}
			n++
		}
		took := time.Since(start)
		runtime.ReadMemStats(&after)
		b := Bench{Test: name, N: n, NsPerOp: float64(took.Nanoseconds()) / float64(n), Allocs: float64(after.Mallocs-before.Mallocs) / float64(n)}
		if prev, ok := base[name]; ok && prev.NsPerOp > 0 {
			b.Baseline = prev.NsPerOp
			b.Slower = b.NsPerOp > prev.NsPerOp*1.2 && b.NsPerOp-prev.NsPerOp >= 1000
		}
		out = append(out, b)
	}
	return out, nil
}

// ReadBench reads a --format json report of --bench as a baseline.
func ReadBench(path string) (map[string]Bench, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var list []Bench
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	out := map[string]Bench{}
	for _, b := range list {
		out[b.Test] = b
	}
	return out, nil
}

// WriteBench prints a bench report.
func WriteBench(w io.Writer, list []Bench, format string) error {
	if format == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(list)
	}
	for _, b := range list {
		line := fmt.Sprintf("%-60s %8d %12.0f ns/op %10.1f allocs/op", b.Test, b.N, b.NsPerOp, b.Allocs)
		if b.Baseline > 0 {
			line += fmt.Sprintf("  (was %.0f ns/op%s)", b.Baseline, map[bool]string{true: " — SLOWER", false: ""}[b.Slower])
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}
