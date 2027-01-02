package testrun

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
)

// Env is what the core lacks: a UI driver and a test mode server.
type Env struct {
	// Web is the web driver (port.TestDriver of the web module, linked by
	// the binary) or nil: the core does not depend on a browser.
	Web kind.TestDriver
	// Manual is the manual driver (plan 0036): a person clicks the tests
	// through the apps; nil — none.
	Manual kind.TestDriver
	// Mobile is the mobile driver (compiler plan 0044: the apps for phones
	// on an emulator or a simulator, through Appium; the mobile module's,
	// linked by the binary) or nil.
	Mobile kind.TestDriver
	// Desktop is the desktop driver (compiler plan 0053, U5): the web
	// driver through the desktop app's shell, linked with the web driver.
	Desktop kind.TestDriver
	// Serve starts a test mode server of the module module with the
	// configuration config ("" — everything in memory) and the web runtime
	// build ui ("" — the bundled one) for the api and web drivers without
	// --url; stop stops it and returns the server log. nil — --url is
	// needed.
	Serve func(ctx context.Context, module, config, ui string) (url string, stop func() string, err error)
}

// Drivers are the --driver drivers.
var Drivers = []string{"memory", "api", "mcp", "web", "manual", "mobile", "desktop"}

// Command is reasonrd test [--driver memory,api,web] [--url address |
// --config engine.yaml] [--extension name] [--run regexp] [--format
// text|json] [-v] [--check-determinism] [--execution compiled|differential]
// [--parallel N] [path[:line] ...].
func Command(args []string, stdout, stderr io.Writer, env Env) int {
	return CommandContext(context.Background(), args, stdout, stderr, env)
}

// CommandContext is Command that ends when ctx is done, as a manual run
// started by the tools server for agents is (reasonrd mcp --dev).
func CommandContext(ctx context.Context, args []string, stdout, stderr io.Writer, env Env) int {
	fl := flag.NewFlagSet("test", flag.ContinueOnError)
	fl.SetOutput(stderr)
	ext := fl.String("extension", "", "only the tests of the model with the extension (the base ones except exclude test, and the extension's) or base — only the base one; by default — every model")
	runRe := fl.String("run", "", "only the tests whose name matches the regular expression")
	format := fl.String("format", "text", "output format: text or json")
	verbose := fl.Bool("v", false, "print every test and its steps: errors, notifications, external requests")
	determinism := fl.Bool("check-determinism", false, "run each command twice and compare the units of work (the memory driver)")
	execution := fl.String("execution", "interpreted", "how the models run (the memory driver): interpreted; compiled — their compiled code linked into this binary (reasonr build --go, reasonr-build --compiled); differential — every call on both, their results compared")
	coverage := fl.String("coverage", "", "comma-separated coverage reports: ui — the app places no step went through (--driver web or mobile), transitions — the state machine transitions no test went through (--driver memory), model — the public commands and queries no test calls, the events no test raises, the errors no test expects (--driver memory), branches — the arms of the model's ifs, matches, loops, && and || no test took (--driver memory)")
	driverList := fl.String("driver", "memory", "comma-separated drivers: memory, api, mcp, web, manual, mobile, desktop; a test runs on them in order")
	serverURL := fl.String("url", "", "the test mode server address for api and web; without it the server starts in process")
	cfgPath := fl.String("config", "", "the configuration of the server in process (engine.yaml); by default everything is in memory")
	uiBuild := fl.String("ui", "", "the web runtime build the server in process serves: a directory or a dev server address (an app's own primitives, --driver manual and web); by default the bundled one")
	parallel := fl.Int("parallel", runtime.NumCPU(), "tests at once")
	serveQueue := fl.Bool("serve", false, "coordinator: a test queue for reasonrd test-worker workers")
	listen := fl.String("listen", ":7070", "the coordinator address (--serve)")
	affected := fl.Bool("affected", false, "only the tests a change relative to --base may affect (reasonr impact)")
	base := fl.String("base", "origin/main", "the base version in git for --affected")
	seed := fl.Uint64("seed", 0, "the faker seed in tests and demos; 0 — from the test name")
	impactPath := fl.String("impact", "", "only the tests from a reasonr impact --format json report (instead of --affected)")
	bench := fl.Bool("bench", false, "microbenchmarks: the when step of each test again and again in memory, ns/op and allocs/op")
	benchTime := fl.Duration("bench-time", time.Second, "--bench: how long each test's step runs")
	benchBase := fl.String("baseline", "", "--bench: a previous --format json report: a step 20 % slower fails")
	cpuProfile := fl.String("cpuprofile", "", "a CPU profile of the run, for go tool pprof")
	upgrade := fl.String("upgrade", "", "a new package of the base (compiler plan 0068): run a customer's project's tests on its base and on the new one, and list the tests whose result changes")
	contracts := fl.String("contracts", "", "run the consumers' contracts in this directory (*.contract, compiler plan 0068) against the base instead of the module's tests: each consumer's contract tests, and the surface items it uses that the base no longer has")
	compare := fl.Bool("compare", false, "run the base tests an extension excludes too and show their results beside the others; their failures do not fail the run")
	pending := fl.Bool("pending", false, "run the tests marked @pending that --run or file:line choose too, to see where they stand; they keep their mark")
	noPending := fl.Bool("no-pending", false, "fail when a model has a test marked @pending, whatever --run, file:line or --affected choose (before a release)")
	if env.Web != nil {
		env.Web.Flags(fl)
	}
	if env.Manual != nil {
		env.Manual.Flags(fl)
	}
	// After the web's: the mobile driver takes the UI drivers' common flags
	// (--place, --artifacts, --timeout) the web driver defined.
	if env.Mobile != nil {
		env.Mobile.Flags(fl)
	}
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *format != "text" && *format != "json" {
		fmt.Fprintf(stderr, "reasonr: unknown format %q\n", *format)
		return 2
	}
	if *cpuProfile != "" {
		stop, err := CPUProfile(*cpuProfile)
		if err != nil {
			fmt.Fprintf(stderr, "reasonr: --cpuprofile: %v\n", err)
			return 2
		}
		defer stop()
	}
	if *bench {
		return benchCommand(ctx, fl.Args(), *ext, *runRe, *benchTime, *benchBase, *format, stdout, stderr)
	}
	drivers, code := parseDrivers(*driverList, env, stderr)
	if code != 0 {
		return code
	}
	remote := slices.ContainsFunc(drivers, func(d string) bool { return d != "memory" })
	switch {
	case !remote && *serverURL != "":
		fmt.Fprintln(stderr, "reasonr: --url is for the api and web drivers")
		return 2
	case *serverURL != "" && *cfgPath != "":
		fmt.Fprintln(stderr, "reasonr: --config is for a server in process: without --url")
		return 2
	case *uiBuild != "" && (*serverURL != "" || !remote):
		fmt.Fprintln(stderr, "reasonr: --ui is for a server in process: the api, web and manual drivers without --url")
		return 2
	case !remote && *cfgPath != "":
		fmt.Fprintln(stderr, "reasonr: --config is for the api and web drivers")
		return 2
	case remote && *serverURL == "" && env.Serve == nil:
		fmt.Fprintln(stderr, "reasonr: set the --url of a test mode server")
		return 2
	case *determinism && !slices.Contains(drivers, "memory"):
		fmt.Fprintln(stderr, "reasonr: --check-determinism is only for the memory driver")
		return 2
	}
	exec, err := reasonr.ParseExecution(*execution)
	if err != nil {
		fmt.Fprintf(stderr, "reasonr: --execution: %v\n", err)
		return 2
	}
	cov, err := parseCoverage(*coverage, drivers)
	if err != nil {
		fmt.Fprintf(stderr, "reasonr: --coverage: %v\n", err)
		return 2
	}
	if slices.Contains(drivers, "web") {
		defer env.Web.Close()
	}
	if slices.Contains(drivers, "manual") {
		defer env.Manual.Close()
	}
	if slices.Contains(drivers, "desktop") {
		defer env.Desktop.Close()
	}
	if slices.Contains(drivers, "mobile") {
		defer env.Mobile.Close()
	}
	opts := Options{CheckDeterminism: *determinism, Seed: *seed, Coverage: cov, Execution: exec, compare: *compare,
		Pending: *pending, NoPending: *noPending}
	if *runRe != "" {
		re, err := regexp.Compile(*runRe)
		if err != nil {
			fmt.Fprintf(stderr, "reasonr: --run: %v\n", err)
			return 2
		}
		opts.Run = re
	}
	opts.Parallel = *parallel // each test on its own engine or in its own tenant
	if slices.Contains(drivers, "manual") {
		opts.Parallel = 1 // a person does one test at a time
	}

	args = fl.Args()
	if len(args) == 0 {
		args = []string{"."}
	}
	// Ctrl-C ends the run: a manual one waits for a person, and the server in
	// this process catches the signal too.
	ctx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	if *serveQueue {
		return coordinate(ctx, args, drivers, *ext, opts, *listen, *format, *verbose, stdout, stderr)
	}
	var reports []*Report
	for _, arg := range args {
		if m, ok := modelFile(arg); ok {
			// A test model file (reasonr build --test -o): its tests
			// without the sources (compiler plan 0068).
			rep, c := runFile(ctx, m, arg, drivers, *serverURL, *cfgPath, *uiBuild, *ext, opts, env, stderr)
			if c == 2 {
				return 2
			}
			code = max(code, c)
			if rep == nil {
				continue
			}
			if *format == "text" {
				if err := WriteText(stdout, rep, *verbose); err != nil {
					fmt.Fprintf(stderr, "reasonr: %v\n", err)
					return 2
				}
			}
			reports = append(reports, rep)
			continue
		}
		dirs, only, err := target(arg)
		if err != nil {
			fmt.Fprintf(stderr, "reasonr: %v\n", err)
			return 2
		}
		found := false
		for _, dir := range dirs {
			mod, err := reasonr.Load(dir)
			if err != nil {
				fmt.Fprintf(stderr, "reasonr: %v\n", err)
				return 2
			}
			ext := *ext
			if *contracts != "" {
				names, problems, err := mod.AddContracts(*contracts)
				if err != nil {
					fmt.Fprintf(stderr, "reasonr: --contracts: %v\n", err)
					return 2
				}
				for _, p := range problems {
					fmt.Fprintln(stdout, p)
				}
				if len(problems) > 0 {
					code = 1
				}
				if len(names) == 0 {
					continue
				}
				ext = strings.Join(names, ",")
			}
			url, stop := *serverURL, func() string { return "" }
			if remote && url == "" {
				if url, stop, err = env.Serve(ctx, dir, *cfgPath, *uiBuild); err != nil {
					fmt.Fprintf(stderr, "reasonr: %s: test mode server: %v\n", dir, err)
					return 2
				}
			}
			var selectFor func(ext string) map[string]bool
			if *affected || *impactPath != "" {
				imp, err := loadImpact(dir, *base, *impactPath)
				if err != nil {
					stop()
					fmt.Fprintf(stderr, "reasonr: --affected: %v\n", err)
					return 2
				}
				web := slices.Contains(drivers, "web")
				selectFor = func(ext string) map[string]bool { return imp.Selected(ext, web) }
				if *format == "text" {
					writeImpact(stdout, imp, web)
				}
			}
			if *upgrade != "" {
				// The project's tests on its base, then on the new one.
				before, c := runModule(ctx, mod, dir, drivers, url, ext, only, selectFor, opts, env, io.Discard)
				if c == 2 {
					return 2
				}
				if mod, err = reasonr.LoadWithPackage(dir, *upgrade); err != nil {
					fmt.Fprintf(stderr, "reasonr: --upgrade: %v\n", err)
					return 2
				}
				reps, c := runModule(ctx, mod, dir, drivers, url, ext, only, selectFor, opts, env, stderr)
				code = max(code, c)
				for _, rep := range reps {
					if *format == "text" {
						_ = WriteText(stdout, rep, *verbose)
					}
				}
				changed := Changes(before, reps)
				if *format == "text" {
					fmt.Fprintf(stdout, "on %s: %d tests change their result\n", *upgrade, len(changed))
					for _, ch := range changed {
						fmt.Fprintf(stdout, "    %s\n", ch)
					}
				}
				reports = append(reports, reps...)
				continue
			}
			reps, c := runModule(ctx, mod, dir, drivers, url, ext, only, selectFor, opts, env, stderr)
			if log := stop(); c == 2 && log != "" {
				fmt.Fprintf(stderr, "server log:\n%s", log)
			}
			if c == 2 {
				return 2
			}
			code = max(code, c)
			for _, rep := range reps {
				found = found || len(rep.Tests) > 0
				if *format == "text" {
					if err := WriteText(stdout, rep, *verbose); err != nil {
						fmt.Fprintf(stderr, "reasonr: %v\n", err)
						return 2
					}
				}
			}
			reports = append(reports, reps...)
		}
		if only != nil && !found && code == 0 {
			fmt.Fprintf(stderr, "reasonr: %s: no test\n", arg)
			return 2
		}
	}
	if *format == "json" {
		if err := WriteJSON(stdout, reports, *verbose); err != nil {
			fmt.Fprintf(stderr, "reasonr: %v\n", err)
			return 2
		}
	}
	return code
}

// CoverageKinds are the --coverage reports.
var CoverageKinds = []string{"ui", "transitions", "model", "branches"}

// parseCoverage parses --coverage: kinds from CoverageKinds, each with the
// driver it is counted on.
func parseCoverage(list string, drivers []string) (Coverage, error) {
	var c Coverage
	if strings.TrimSpace(list) == "" {
		return c, nil
	}
	for _, k := range strings.Split(list, ",") {
		k = strings.TrimSpace(k)
		need := "memory"
		switch k {
		case "ui":
			c.UI, need = true, "web"
			if slices.Contains(drivers, "mobile") {
				need = "mobile"
			} else if slices.Contains(drivers, "desktop") && !slices.Contains(drivers, "web") {
				need = "desktop"
			}
		case "transitions":
			c.Transitions = true
		case "model":
			c.Model = true
		case "branches":
			c.Branches = true
		default:
			return c, fmt.Errorf("unknown report %q (%s)", k, strings.Join(CoverageKinds, ", "))
		}
		if !slices.Contains(drivers, need) {
			return c, fmt.Errorf("%s is counted on the %s driver: add it to --driver", k, need)
		}
	}
	return c, nil
}

// parseDrivers parses --driver: names from Drivers without repeats.
func parseDrivers(list string, env Env, stderr io.Writer) ([]string, int) {
	var out []string
	for _, d := range strings.Split(list, ",") {
		d = strings.TrimSpace(d)
		switch {
		case !slices.Contains(Drivers, d):
			fmt.Fprintf(stderr, "reasonr: unknown driver %q (%s)\n", d, strings.Join(Drivers, ", "))
			return nil, 2
		case slices.Contains(out, d):
			fmt.Fprintf(stderr, "reasonr: driver %s is given twice\n", d)
			return nil, 2
		case d == "mobile" && env.Mobile == nil:
			fmt.Fprintln(stderr, "reasonr: --driver mobile needs a binary that links the mobile driver (github.com/reasonr-lang/reasonr-mobile/driver), as reasonrd does")
			return nil, 2
		case d == "manual" && env.Manual == nil:
			fmt.Fprintln(stderr, "reasonr: this binary has no manual driver")
			return nil, 2
		case d == "desktop" && env.Desktop == nil:
			fmt.Fprintln(stderr, "reasonr: --driver desktop needs a binary that links the web driver (github.com/reasonr-lang/reasonr-web/driver), as reasonrd does")
			return nil, 2
		case d == "web" && env.Web == nil:
			fmt.Fprintln(stderr, "reasonr: --driver web needs a binary that links the web driver (github.com/reasonr-lang/reasonr-web/driver), as reasonrd does")
			return nil, 2
		}
		out = append(out, d)
	}
	return out, 0
}

// target parses a command path: a directory (the modules in it) or a *.rr
// file with an optional line (file:line) — the file's module and a test choice.
func target(arg string) (dirs []string, only *Location, err error) {
	path, line := arg, 0
	if i := strings.LastIndex(arg, ":"); i > 0 {
		if n, err := strconv.Atoi(arg[i+1:]); err == nil && n > 0 {
			path, line = arg[:i], n
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if info.IsDir() {
		if line > 0 {
			return nil, nil, fmt.Errorf("%s: a line is only for a *.test.rr file", arg)
		}
		if dirs, err = reasonr.FindModules(path); err == nil && len(dirs) == 0 {
			err = fmt.Errorf("%s has no *.rr files", path)
		}
		return dirs, nil, err
	}
	if !strings.HasSuffix(path, ".rr") {
		return nil, nil, fmt.Errorf("%s: not a *.rr file", path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	// The module is the file's directory, for project parts — the directory above them.
	dir, _ := reasonr.FileModule(path)
	return []string{dir}, &Location{File: abs, Line: line}, nil
}

// runModule runs the tests of the models of the module mod on the drivers;
// url is the server for api and web; selectFor gives the tests of a model
// (--affected), nil — all. Code 1 — failures or model errors, 2 — a fault
// (the message is printed).
func runModule(ctx context.Context, mod *reasonr.Module, dir string, drivers []string, url, ext string, only *Location,
	selectFor func(ext string) map[string]bool, opts Options, env Env, stderr io.Writer) ([]*Report, int) {
	code := 0
	var reports []*Report
	for _, t := range Select(mod, ext) {
		m, err := mod.Build(reasonr.Options{Extension: t, Test: true, Compare: opts.compare})
		var errs *reasonr.Errors
		if errors.As(err, &errs) {
			// Model errors go to stderr: the tests do not run.
			stderr.Write(errs.Text)
			code = 1
			continue
		}
		if err != nil {
			fmt.Fprintf(stderr, "reasonr: %s: %v\n", dir, err)
			return nil, 2
		}
		if err := m.SetExecution(opts.Execution); err != nil {
			fmt.Fprintf(stderr, "reasonr: --execution: model %s: %v\n", cmp.Or(t, Base), err)
			return nil, 2
		}
		model := cmp.Or(t, Base)
		runOpts := opts
		runOpts.Only = only
		if selectFor != nil {
			runOpts.Select = selectFor(t)
		}
		if strings.HasPrefix(t, "contract-") {
			// A consumer's contract (compiler plan 0068): its tests, not
			// the base's.
			runOpts.Select = map[string]bool{}
			for _, sc := range m.Scenarios() {
				if strings.Contains(filepath.ToSlash(sc.File), "/extensions/"+t+"/") {
					runOpts.Select[sc.Name] = true
				}
			}
		}
		var finish []func(*Report)
		var code2 bool
		runOpts.Drivers, runOpts.Unavailable, finish, code2 = modelDrivers(ctx, m, model, drivers, url, env, stderr, dir)
		if code2 {
			return nil, 2
		}
		rep, err := Run(ctx, m, runOpts)
		if err != nil {
			fmt.Fprintf(stderr, "reasonr: %s: %v\n", dir, err)
			return nil, 2
		}
		rep.Module = dir
		for _, f := range finish {
			f(rep)
		}
		if !opts.Coverage.UI {
			rep.Uncovered = nil
		}
		if only != nil && len(rep.Tests) == 0 && len(rep.Excluded) == 0 && len(rep.NotRun) == 0 && len(rep.Pending) == 0 {
			continue // this model does not have the chosen test
		}
		if rep.Failed() > 0 {
			code = 1
		}
		if opts.NoPending && rep.PendingAll > 0 {
			// Before a release no test waits: each one counts, chosen or not.
			fmt.Fprintf(stderr, "reasonr: %s [%s]: %d of %d tests are @pending (--no-pending):\n", dir, model, rep.PendingAll, rep.Declared)
			for _, sc := range m.Scenarios() {
				if sc.Pending != "" && sc.Excluded == nil {
					fmt.Fprintf(stderr, "    %s:%d: %s — %s\n", sc.File, sc.Line, sc.Name, sc.Pending)
				}
			}
			code = 1
		}
		reports = append(reports, rep)
	}
	return reports, code
}

// Changes are the tests whose result differs between two runs of the same
// models: "acme: name: passed → failed", sorted.
func Changes(before, after []*Report) []string {
	status := func(reps []*Report) map[string]string {
		out := map[string]string{}
		for _, r := range reps {
			for i := range r.Tests {
				st := "passed"
				if !r.Tests[i].Passed() {
					st = "failed"
				}
				out[cmp.Or(r.Extension, Base)+": "+r.Tests[i].Name] = st
			}
			for _, x := range r.Excluded {
				st := "excluded"
				if x.Result != nil {
					st = "excluded and passes"
					if !x.Result.Passed() {
						st = "excluded and fails"
					}
				}
				out[cmp.Or(r.Extension, Base)+": "+x.Name] = st
			}
		}
		return out
	}
	b, a := status(before), status(after)
	var out []string
	for name, was := range b {
		now, ok := a[name]
		switch {
		case !ok:
			out = append(out, name+": "+was+" → gone")
		case now != was:
			out = append(out, name+": "+was+" → "+now)
		}
	}
	for name, now := range a {
		if _, ok := b[name]; !ok {
			out = append(out, name+": new, "+now)
		}
	}
	slices.Sort(out)
	return out
}

// modelFile opens arg when it is a model file (reasonr build -o): a file
// that is not a *.rr file.
func modelFile(arg string) (*reasonr.Model, bool) {
	info, err := os.Stat(arg)
	if err != nil || info.IsDir() || strings.HasSuffix(arg, ".rr") {
		return nil, false
	}
	m, err := reasonr.Open(arg)
	return m, err == nil
}

// runFile runs the tests of the test model file m at path: on the memory
// driver, or on a server of the file (--url, or one in process).
func runFile(ctx context.Context, m *reasonr.Model, path string, drivers []string, url, cfg, ui, ext string,
	opts Options, env Env, stderr io.Writer) (*Report, int) {
	model := cmp.Or(m.Extension(), Base)
	if !m.Test() {
		fmt.Fprintf(stderr, "reasonr: %s is a production model: build the test model (reasonr build --test -o)\n", path)
		return nil, 2
	}
	if ext != "" && ext != model {
		fmt.Fprintf(stderr, "reasonr: %s holds model %s, not %s\n", path, model, ext)
		return nil, 2
	}
	if err := m.SetExecution(opts.Execution); err != nil {
		fmt.Fprintf(stderr, "reasonr: --execution: %v\n", err)
		return nil, 2
	}
	stop := func() string { return "" }
	if slices.ContainsFunc(drivers, func(d string) bool { return d != "memory" }) && url == "" {
		var err error
		if url, stop, err = env.Serve(ctx, path, cfg, ui); err != nil {
			fmt.Fprintf(stderr, "reasonr: %s: test mode server: %v\n", path, err)
			return nil, 2
		}
	}
	defer stop()
	var finish []func(*Report)
	var failed bool
	opts.Drivers, opts.Unavailable, finish, failed = modelDrivers(ctx, m, model, drivers, url, env, stderr, path)
	if failed {
		return nil, 2
	}
	rep, err := Run(ctx, m, opts)
	if err != nil {
		fmt.Fprintf(stderr, "reasonr: %s: %v\n", path, err)
		return nil, 2
	}
	rep.Module = path
	for _, f := range finish {
		f(rep)
	}
	if !opts.Coverage.UI {
		rep.Uncovered = nil
	}
	if rep.Failed() > 0 {
		return rep, 1
	}
	return rep, 0
}

// loadImpact is the test selection of the module dir: from the report file
// path or by test impact analysis relative to base.
func loadImpact(dir, base, path string) (*reasonr.ImpactReport, error) {
	if path == "" {
		return reasonr.Impact(dir, base)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	rep := &reasonr.ImpactReport{}
	if err := json.Unmarshal(data, rep); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return rep, nil
}

// writeImpact prints the --affected test selection: how many tests of each
// model run and why.
func writeImpact(w io.Writer, imp *reasonr.ImpactReport, web bool) {
	if imp.Full {
		fmt.Fprintf(w, "full run: %s\n", strings.Join(imp.Reasons, "; "))
		return
	}
	for _, a := range imp.Models {
		name := cmp.Or(a.Model, "base")
		if web && a.UI {
			fmt.Fprintf(w, "%s: the interface changed — all %d tests\n", name, a.Total)
			continue
		}
		fmt.Fprintf(w, "%s: running %d of %d tests, %d skipped\n", name, len(a.Tests), a.Total, len(a.Skipped))
	}
}

// modelDrivers prepares the run drivers of the model m (model is base or
// an extension) on the server url; unavailable are the drivers with no
// stand and why; finish completes the UI drivers with the report; failed —
// a fault (the message is printed).
func modelDrivers(ctx context.Context, m *reasonr.Model, model string, drivers []string, url string,
	env Env, stderr io.Writer, dir string) (out []Driver, unavailable map[string]string, finish []func(*Report), failed bool) {
	for _, name := range drivers {
		switch name {
		case "memory":
			out = append(out, Driver{Name: name})
		case "api", "mcp":
			newDriver := NewHTTPDriver
			if name == "mcp" {
				newDriver = NewMCPDriver
			}
			out = append(out, Driver{Name: name, New: func(ctx context.Context, _ int) (reasonr.Driver, func(), error) {
				d, err := newDriver(ctx, url, model, m.Schema())
				if err != nil {
					return nil, nil, err
				}
				return d, func() { _ = d.Close(context.WithoutCancel(ctx)) }, nil
			}})
		case "manual":
			api := func(ctx context.Context) (kind.TestAPI, error) { return NewHTTPDriver(ctx, url, model, m.Schema()) }
			runs, err := env.Manual.Model(ctx, m, model, url, api)
			if err != nil {
				fmt.Fprintf(stderr, "reasonr: %s: %v\n", dir, err)
				return nil, nil, nil, true
			}
			out = append(out, Driver{Name: name, New: runs.New, Runs: runs.Runs, Pick: runs.Pick})
		case "web", "mobile", "desktop":
			api := func(ctx context.Context) (kind.TestAPI, error) { return NewHTTPDriver(ctx, url, model, m.Schema()) }
			ui := env.Web
			switch name {
			case "mobile":
				ui = env.Mobile
			case "desktop":
				ui = env.Desktop
			}
			runs, err := ui.Model(ctx, m, model, url, api)
			if noStand(err) {
				if unavailable == nil {
					unavailable = map[string]string{}
				}
				unavailable[name] = err.Error()
				continue
			}
			if err != nil {
				fmt.Fprintf(stderr, "reasonr: %s: %v\n", dir, err)
				return nil, nil, nil, true
			}
			out = append(out, Driver{Name: name, New: runs.New, Runs: runs.Runs, Pick: runs.Pick, Reruns: runs.Reruns})
			finish = append(finish, func(rep *Report) {
				if runs.Uncovered != nil {
					rep.Uncovered = append([]string{}, runs.Uncovered()...)
				}
			})
		}
	}
	return out, unavailable, finish, false
}

// Base is the base model in --extension and in reports.
const Base = "base"

// Select lists the models of the module that the --extension flag
// chooses: "" — the base model and every extension, Base — the base one,
// otherwise one extension. "" in the result is the base model.
func Select(mod *reasonr.Module, ext string) []string {
	switch ext {
	case "":
		return append([]string{""}, mod.Extensions()...)
	case Base:
		return []string{""}
	}
	return strings.Split(ext, ",")
}

// benchCommand is reasonrd test --bench (RunBench).
func benchCommand(ctx context.Context, args []string, ext, runRe string, d time.Duration, baseline, format string, stdout, stderr io.Writer) int {
	var re *regexp.Regexp
	if runRe != "" {
		var err error
		if re, err = regexp.Compile(runRe); err != nil {
			fmt.Fprintf(stderr, "reasonr: --run: %v\n", err)
			return 2
		}
	}
	var base map[string]Bench
	if baseline != "" {
		var err error
		if base, err = ReadBench(baseline); err != nil {
			fmt.Fprintf(stderr, "reasonr: --baseline: %v\n", err)
			return 2
		}
	}
	if len(args) == 0 {
		args = []string{"."}
	}
	code := 0
	for _, dir := range args {
		mod, err := reasonr.Load(dir)
		if err != nil {
			fmt.Fprintf(stderr, "reasonr: %v\n", err)
			return 2
		}
		m, err := mod.Build(reasonr.Options{Extension: ext, Test: true})
		if err != nil {
			fmt.Fprintf(stderr, "reasonr: %v\n", err)
			return 2
		}
		list, err := RunBench(ctx, m, re, d, base)
		if err != nil {
			fmt.Fprintf(stderr, "reasonr: --bench: %v\n", err)
			code = 1
		}
		if err := WriteBench(stdout, list, format); err != nil {
			return 2
		}
		for _, b := range list {
			if b.Slower {
				code = 1
			}
		}
	}
	return code
}
