package server

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/perf"
	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
)

// perfCommand is reasonrd perf smoke|load|capacity|stress|spike|soak|
// scalability (RFC §27.6, compiler plan 0052, P4): performance tests
// *.perf.rr on a test mode server — started in this process on the
// --config adapters (as --driver api) or at --url.
//
//	reasonrd perf smoke [--config engine.yaml | --url address] [--run test] [--baseline report.json] [--format json] [module]
//	reasonrd perf load --rate 300/s --duration 15m --ramp 2m …
//	reasonrd perf capacity [--rate 10/s] [--step 30s] …
//	reasonrd perf stress [--rate 10/s] [--duration 30s] …        steps ×1.5 until something breaks: what broke first
//	reasonrd perf spike --rate 50/s [--spike 10] [--duration 3m] … the rate ×10 for a third of the time: the recovery after it
//	reasonrd perf soak --rate 50/s --duration 4h [--window 10m] …  the then checks in every window
//	reasonrd perf scalability --configs a.yaml,b.yaml …           the capacity of each configuration
//
// Code 1 means a then check is false (for capacity — already at the initial rate).
func perfCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	defaults := map[string]struct {
		rate     float64
		dur, rmp time.Duration
	}{"smoke": {20, time.Minute, 0}, "load": {100, 15 * time.Minute, 2 * time.Minute}, "capacity": {10, 30 * time.Second, 0},
		"stress": {10, 30 * time.Second, 0}, "spike": {50, 3 * time.Minute, 0}, "soak": {50, time.Hour, 2 * time.Minute},
		"scalability": {10, 30 * time.Second, 0}}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "reasonrd perf smoke|load|capacity|stress|spike|soak|scalability [flags] [module]")
		return 2
	}
	kind := args[0]
	def, ok := defaults[kind]
	if !ok {
		fmt.Fprintf(stderr, "reasonrd perf: mode %q — smoke, load, capacity, stress, spike, soak or scalability\n", kind)
		return 2
	}
	fl := flag.NewFlagSet("reasonrd perf "+kind, flag.ContinueOnError)
	fl.SetOutput(stderr)
	rateText := fl.String("rate", "", "the path rate: 300/s")
	dur := fl.Duration("duration", def.dur, "the load (for capacity — the step duration)")
	ramp := fl.Duration("ramp", def.rmp, "a linear ramp-up to --rate")
	cfg := fl.String("config", "", "the configuration of a test mode server in this process")
	base := fl.String("url", "", "the address of a running test mode server")
	ext := fl.String("extension", "", "the model: an extension (by default — the base one)")
	runRe := fl.String("run", "", "tests whose name matches the regular expression")
	baseline := fl.String("baseline", "", "the report of a previous run (--format json): checks with baseline")
	format := fl.String("format", "text", "report format: text or json")
	seed := fl.Uint64("seed", 1, "the faker seed")
	inflight := fl.Int("max-inflight", 10_000, "paths at once; more is a fault")
	window := fl.Duration("window", 10*time.Minute, "soak: the window the then checks hold in")
	spike := fl.Float64("spike", 10, "spike: how many times the rate the spike is")
	configs := fl.String("configs", "", "scalability: the configurations, comma-separated, each started in this process")
	cpuProfile := fl.String("cpuprofile", "", "a CPU profile of this process (the server in it among them), for go tool pprof")
	if err := fl.Parse(args[1:]); err != nil {
		return 2
	}
	if *cpuProfile != "" {
		stop, err := testrun.CPUProfile(*cpuProfile)
		if err != nil {
			fmt.Fprintf(stderr, "reasonrd perf: --cpuprofile: %v\n", err)
			return 2
		}
		defer stop()
	}
	rate := def.rate
	if *rateText != "" {
		v, err := strconv.ParseFloat(strings.TrimSuffix(*rateText, "/s"), 64)
		if err != nil || v <= 0 {
			fmt.Fprintf(stderr, "reasonrd perf: --rate %q — for example, 300/s\n", *rateText)
			return 2
		}
		rate = v
	}
	dir := "."
	if fl.NArg() > 0 {
		dir = fl.Arg(0)
	}
	m, err := reasonr.Build(dir, reasonr.Options{Extension: *ext, Test: true})
	if errors.As(err, new(*reasonr.Errors)) {
		fmt.Fprintln(stderr, "reasonrd perf: the model has errors — reasonr check")
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd perf: %v\n", err)
		return 2
	}
	var re *regexp.Regexp
	if *runRe != "" {
		if re, err = regexp.Compile(*runRe); err != nil {
			fmt.Fprintf(stderr, "reasonrd perf: --run: %v\n", err)
			return 2
		}
	}
	var tests []string
	for _, t := range perf.Tests(m) {
		if re == nil || re.MatchString(t) {
			tests = append(tests, t)
		}
	}
	if len(tests) == 0 {
		fmt.Fprintf(stderr, "reasonrd perf: %s has no *.perf.rr tests\n", dir)
		return 2
	}
	opts := perf.Options{Base: *base, Model: *ext, Rate: rate, Duration: *dur, Ramp: *ramp, Seed: *seed, MaxInFlight: *inflight}
	baselines := map[string]*perf.Report{}
	if *baseline != "" {
		data, err := os.ReadFile(*baseline)
		var reps []*perf.Report
		if err == nil {
			err = json.Unmarshal(data, &reps)
		}
		if err != nil {
			fmt.Fprintf(stderr, "reasonrd perf: --baseline: %v\n", err)
			return 2
		}
		for _, r := range reps {
			baselines[r.Test] = r
		}
	}
	opts.Window, opts.Spike = *window, *spike
	if kind == "scalability" {
		if *configs == "" {
			fmt.Fprintln(stderr, "reasonrd perf scalability: --configs a.yaml,b.yaml")
			return 2
		}
		opts.Configs, opts.Dir = strings.Split(*configs, ","), dir
	} else if opts.Base == "" {
		url, stop, err := serveTest(ctx, dir, *cfg, "")
		if err != nil {
			fmt.Fprintf(stderr, "reasonrd perf: test mode server: %v\n", err)
			return 2
		}
		defer stop()
		opts.Base, opts.Local = url, true
	}
	code := 0
	var reports []*perf.Report
	for _, t := range tests {
		o := opts
		o.Baseline = baselines[t]
		rep, err := perfRun(ctx, m, t, kind, o, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "reasonrd perf: «%s»: %v\n", t, err)
			return 2
		}
		if !rep.Passed() {
			code = 1
		}
		reports = append(reports, rep)
		if *format == "text" {
			writePerf(stdout, rep)
		}
	}
	if *format == "json" {
		data, _ := json.MarshalIndent(reports, "", "  ")
		fmt.Fprintln(stdout, string(data))
	}
	return code
}

// perfRun runs a test in one mode.
func perfRun(ctx context.Context, m *reasonr.Model, test, kind string, o perf.Options, stderr io.Writer) (*perf.Report, error) {
	if kind == "scalability" {
		// The capacity of each configuration, its server in this process.
		rep := &perf.Report{Version: 1, Test: test, Kind: kind, Rate: o.Rate, Duration: perf.Duration(o.Duration)}
		for _, cfg := range o.Configs {
			url, stop, err := serveTest(ctx, o.Dir, cfg, "")
			if err != nil {
				return nil, fmt.Errorf("%s: %w", cfg, err)
			}
			oc := o
			oc.Base, oc.Local = url, true
			c, err := perfRun(ctx, m, test, "capacity", oc, stderr)
			stop()
			if err != nil {
				return nil, fmt.Errorf("%s: %w", cfg, err)
			}
			rep.Steps = append(rep.Steps, perf.Step{Name: cfg, Rate: c.Rate, OK: c.Passed(), Stats: c.Stats})
			fmt.Fprintf(stderr, "%s: capacity %.0f paths/s\n", cfg, c.Rate)
			if rep.Rate < c.Rate {
				rep.Rate, rep.Stats, rep.Checks = c.Rate, c.Stats, c.Checks
			}
		}
		return rep, nil
	}
	r, err := perf.Prepare(ctx, m, test, o)
	if err != nil {
		return nil, err
	}
	rep := &perf.Report{Version: 1, Test: test, Kind: kind, Rate: o.Rate, Duration: perf.Duration(o.Duration)}
	switch kind {
	case "stress":
		return perfStress(ctx, r, rep, o, stderr), nil
	case "spike":
		return perfSpike(ctx, r, rep, o), nil
	case "soak":
		return perfSoak(ctx, r, rep, o, stderr), nil
	case "capacity":
	default:
		rep.Stats, rep.Paths = r.Load(ctx, o.Rate, o.Ramp, o.Duration, 0)
		rep.Checks = r.Checks(ctx, rep.Stats)
		return rep, nil
	}
	// capacity: steps ×1.5 while the checks hold; the limit is the last step
	// that holds.
	rate, seed := o.Rate, uint64(0)
	for {
		st, paths := r.Load(ctx, rate, 0, o.Duration, seed)
		seed += uint64(paths) + 1
		checks := r.Checks(ctx, st)
		ok := (&perf.Report{Checks: checks}).Passed() && st.Rate >= rate*0.9 // the generator and the server keep up
		fmt.Fprintf(stderr, "step %.0f/s: %.1f paths/s, p95 %s, %d faults — %s\n", rate, st.Rate, time.Duration(st.P95), st.Errors,
			map[bool]string{true: "holds", false: "does not hold"}[ok])
		rep.Steps = append(rep.Steps, perf.Step{Rate: rate, OK: ok, Stats: st})
		if !ok || ctx.Err() != nil {
			rep.Checks = checks
			break
		}
		rep.Rate, rep.Stats, rep.Paths, rep.Checks = rate, st, paths, checks
		rate *= 1.5
	}
	if len(rep.Steps) > 1 {
		// The limit is found: the report is about the last step the system holds.
		last := rep.Steps[len(rep.Steps)-2]
		rep.Rate, rep.Stats = last.Rate, last.Stats
		rep.Checks = r.Checks(ctx, last.Stats)
	}
	return rep, nil
}

// writePerf prints a report as text.
func writePerf(w io.Writer, rep *perf.Report) {
	st := &rep.Stats
	status := "ok"
	if !rep.Passed() {
		status = "FAIL"
	}
	fmt.Fprintf(w, "%s\t%q (%s): %.1f paths/s, %d calls, p50 %s, p95 %s, p99 %s, max %s, %d faults, %d rejected\n",
		status, rep.Test, rep.Kind, st.Rate, st.Calls, time.Duration(st.P50), time.Duration(st.P95), time.Duration(st.P99),
		time.Duration(st.Max), st.Errors, st.Rejected)
	switch rep.Kind {
	case "capacity":
		fmt.Fprintf(w, "\tlimit: %.0f paths/s\n", rep.Rate)
	case "stress":
		fmt.Fprintf(w, "\theld up to %.0f paths/s; broke first: %s\n", rep.Rate, cmpOr(rep.BrokeFirst, "nothing within 30 steps"))
	case "spike":
		fmt.Fprintf(w, "\trecovered %s after the spike\n", time.Duration(rep.Recovery))
	case "soak", "scalability":
		for _, st := range rep.Steps {
			fmt.Fprintf(w, "\t%s: %.0f paths/s, p95 %s, heap %.0f MB — %s\n", st.Name, map[bool]float64{true: st.Rate, false: st.Stats.Rate}[rep.Kind == "scalability"],
				time.Duration(st.Stats.P95), st.Stats.Memory, map[bool]string{true: "holds", false: "does not hold"}[st.OK])
		}
	}
	if st.CPU > 0 {
		fmt.Fprintf(w, "\tthe engine: %.2f cores, %.0f MB heap\n", st.CPU, st.Memory)
	}
	for _, c := range rep.Checks {
		mark := "ok  "
		switch {
		case c.Skipped:
			mark = "skip"
		case !c.OK:
			mark = "FAIL"
		}
		line := "\t" + mark + " " + c.Expr
		if c.Error != "" {
			line += " — " + c.Error
		}
		fmt.Fprintln(w, line)
	}
}

// perfStress raises the rate ×1.5 a step until the system breaks, and
// names what broke first: a then check, the faults, the throughput, the
// latency (compiler plan 0052, P4).
func perfStress(ctx context.Context, r *perf.Runner, rep *perf.Report, o perf.Options, stderr io.Writer) *perf.Report {
	rate, seed := o.Rate, uint64(0)
	var first time.Duration
	for step := 0; step < 30 && ctx.Err() == nil; step++ {
		st, paths := r.Load(ctx, rate, 0, o.Duration, seed)
		seed += uint64(paths) + 1
		checks := r.Checks(ctx, st)
		if first == 0 {
			first = time.Duration(st.P95)
		}
		why := ""
		for _, c := range checks {
			if !c.OK && !c.Skipped && why == "" {
				why = "the check " + c.Expr
			}
		}
		switch {
		case why != "":
		case st.Calls > 0 && float64(st.Errors) > float64(st.Calls)/100:
			why = fmt.Sprintf("faults: %d of %d calls", st.Errors, st.Calls)
		case st.Rate < rate*0.9:
			why = fmt.Sprintf("throughput: %.1f of %.0f paths/s", st.Rate, rate)
		case first > 0 && time.Duration(st.P95) > 10*first:
			why = fmt.Sprintf("latency: p95 %s, ten times the first step's %s", time.Duration(st.P95), first)
		}
		fmt.Fprintf(stderr, "step %.0f/s: %.1f paths/s, p95 %s, %d faults%s\n", rate, st.Rate, time.Duration(st.P95), st.Errors,
			map[bool]string{true: " — breaks: " + why, false: ""}[why != ""])
		rep.Steps = append(rep.Steps, perf.Step{Rate: rate, OK: why == "", Stats: st, Why: why})
		if why != "" {
			rep.BrokeFirst, rep.Checks = why, checks
			break
		}
		rep.Rate, rep.Stats, rep.Paths, rep.Checks = rate, st, paths, checks
		rate *= 1.5
	}
	return rep
}

// perfSpike runs the rate, then the spike — the rate times o.Spike — then
// the rate again, a third of the time each; the recovery is how long after
// the spike the latency came back within 1.2 times the first third's.
func perfSpike(ctx context.Context, r *perf.Runner, rep *perf.Report, o perf.Options) *perf.Report {
	third := o.Duration / 3
	base, p1 := r.Load(ctx, o.Rate, 0, third, 0)
	rep.Steps = append(rep.Steps, perf.Step{Name: "before", Rate: o.Rate, OK: true, Stats: base})
	high, p2 := r.Load(ctx, o.Rate*o.Spike, 0, third, uint64(p1)+1)
	rep.Steps = append(rep.Steps, perf.Step{Name: "spike", Rate: o.Rate * o.Spike, OK: true, Stats: high})
	seed, recovered := uint64(p1+p2)+2, time.Duration(-1)
	const window = 5 * time.Second
	var after perf.Stats
	for spent := time.Duration(0); spent < third && ctx.Err() == nil; spent += window {
		st, paths := r.Load(ctx, o.Rate, 0, window, seed)
		seed += uint64(paths) + 1
		after = st
		if recovered < 0 && time.Duration(st.P95) <= time.Duration(float64(base.P95)*1.2) && st.Errors == 0 {
			recovered = spent + window
		}
	}
	rep.Steps = append(rep.Steps, perf.Step{Name: "after", Rate: o.Rate, OK: recovered >= 0, Stats: after})
	if recovered < 0 {
		recovered = third // not within the time: as long as it lasted
	}
	rep.Recovery = perf.Duration(recovered)
	rep.Stats = high
	rep.Stats.Recovery = perf.Duration(recovered)
	rep.Checks = r.Checks(ctx, rep.Stats)
	return rep
}

// perfSoak runs the rate the whole time and holds the then checks in every
// window: a leak or a slowdown fails the window it shows in.
func perfSoak(ctx context.Context, r *perf.Runner, rep *perf.Report, o perf.Options, stderr io.Writer) *perf.Report {
	seed, n := uint64(0), 0
	total, ramp := o.Duration, o.Ramp
	for spent := time.Duration(0); spent < total && ctx.Err() == nil; spent += o.Window {
		n++
		d := min(o.Window, total-spent)
		st, paths := r.Load(ctx, o.Rate, ramp, d, seed)
		ramp = 0
		seed += uint64(paths) + 1
		checks := r.Checks(ctx, st)
		ok := (&perf.Report{Checks: checks}).Passed()
		fmt.Fprintf(stderr, "window %d: %.1f paths/s, p95 %s, %d faults, heap %.0f MB — %s\n", n, st.Rate, time.Duration(st.P95), st.Errors, st.Memory,
			map[bool]string{true: "holds", false: "does not hold"}[ok])
		rep.Steps = append(rep.Steps, perf.Step{Name: fmt.Sprintf("window %d", n), Rate: o.Rate, OK: ok, Stats: st})
		rep.Stats, rep.Paths = st, rep.Paths+paths
		if !ok {
			rep.Checks = checks
		} else if rep.Checks == nil || rep.Passed() {
			rep.Checks = checks
		}
	}
	return rep
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
