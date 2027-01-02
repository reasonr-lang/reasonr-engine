// Package testrun runs a model's acceptance tests (RFC §27, §29): building
// the program, running each test on a new engine and the report for people
// (text) and agents (JSON). The VM runs the steps and then checks
// (reasonr.Model.RunTest), the engine is attached by a driver.
package testrun

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
)

// Options are the run settings.
type Options struct {
	Run              *regexp.Regexp // only the tests with a matching name; nil — all
	CheckDeterminism bool           // run each command twice and compare
	// Execution is how the models run (compiler plan 0055): their compiled
	// code, or both compared; the interpreter by default.
	Execution reasonr.Execution
	// Backend is the engine store of each test; nil — in memory.
	Backend func(kind.Catalog) memory.Backend
	// Drivers are the drivers of each test's runs in order (--driver);
	// empty — one run in memory.
	Drivers []Driver
	// Parallel is how many tests run at once; 0 — 1.
	Parallel int
	// Only — only the tests declared in the file File, and with Line the
	// test that contains the line Line (reasonrd test file:line); nil — all.
	Only *Location
	// Seed is the faker seed (RFC §27.5); 0 seeds from the test name only.
	Seed     uint64
	prepared *prepared // a ready program (a worker); nil — prepare it
	// Select — only the tests with these names (--affected); nil — all.
	Select map[string]bool
	// Coverage are the coverage reports to count (--coverage).
	Coverage Coverage
	// Debugger stops the memory driver's runs at the model's lines
	// (reasonrd debug, compiler plan 0051, G5); nil — none.
	Debugger reasonr.Debugger
	// Unavailable are the drivers of --driver with no stand to run on (no
	// browser, no emulator), by name, with the reason: each test is not run
	// on them (compiler plan 0068).
	Unavailable map[string]string
	// Pending: the tests marked @pending that the filters choose run too,
	// keeping their mark (--pending); by default they are listed only.
	Pending bool
	// NoPending: a model with a test marked @pending fails the run, the
	// filters' choice aside (--no-pending, before a release).
	NoPending bool
	// compare: the models are built with the excluded base tests, which
	// run beside the others (--compare).
	compare bool
}

// ErrNoStand marks a driver's error as a stand that is not there (no
// browser, no emulator, no device): the tests are not run on that driver,
// and the report says why, instead of failing the run. A driver of another
// module says so with an error that has a method NoStand() bool.
var ErrNoStand = errors.New("no stand")

// noStand reports whether err says the driver has no stand.
func noStand(err error) bool {
	var ns interface{ NoStand() bool }
	return errors.Is(err, ErrNoStand) || errors.As(err, &ns) && ns.NoStand()
}

// Excluded is a base test the extension excludes (compiler plan 0068):
// why, by which extension and where. Result is its run when the run
// compares (--compare), nil otherwise.
type Excluded struct {
	Name      string
	File      string
	Line      int
	Reason    string
	Extension string
	// At is where the extension excludes it: "file:line".
	At     string
	Result *Test
}

// Pending is a test marked @pending("reason") that did not run: checked,
// its behavior not yet made.
type Pending struct {
	Name   string
	File   string
	Line   int
	Reason string
}

// NotRun is a test that did not run on a driver, and why.
type NotRun struct {
	Name   string
	Driver string
	Reason string
}

// Coverage are the kinds of test coverage (reasonrd test --coverage ui,
// transitions, model, branches).
type Coverage struct {
	// UI: the places of the apps no step went through (--driver web).
	UI bool
	// Transitions: the transitions of state machines no test went through
	// (--driver memory, compiler plan 0031).
	Transitions bool
	// Model: the public commands and queries no test calls, the events no
	// test raises, the errors no test expects (--driver memory).
	Model bool
	// Branches: the arms of the model's branches no test took — an if and
	// its else, a match's arms, a loop entered and skipped, each side of &&
	// and || (--driver memory, compiler plan 0049).
	Branches bool
}

// Driver is a driver of test runs (RFC §27.3).
type Driver struct {
	// Name is the driver name in --driver and in the report: memory, api, web.
	Name string
	// New gives the driver of the run run (from 0) of this driver and its
	// release after the run; nil — the in-memory engine. UI drivers run a
	// test k times: in run i a step takes place i.
	New func(ctx context.Context, run int) (reasonr.Driver, func(), error)
	// Runs is how many runs a test needs on this driver; it is asked of the
	// driver of the first run after it. nil — one run.
	Runs func(d reasonr.Driver) int
	// Pick has a person choose the tests and their order (kind.TestRuns.Pick).
	Pick func(ctx context.Context, tests []kind.TestEntry) (int, error)
	// Reruns are the runs of tests again after all of them (kind.TestRuns.Reruns).
	Reruns func() []kind.Rerun
}

// Location is a place in the source: the absolute file path and a line (0
// — the whole file).
type Location struct {
	File string
	Line int
}

// Report holds the test results of one model.
type Report struct {
	Module    string // the module path for the report; set by the caller
	Extension string // "" — the base model
	Tests     []Test
	// Uncovered are the UI places no step went through (--coverage ui);
	// nil — not counted.
	Uncovered []string
	// UncoveredMoves are the transitions of state machines no test went
	// through (--coverage transitions); nil — not counted.
	UncoveredMoves []string
	// UncoveredMembers are the members of the model no test touched
	// (--coverage model); nil — not counted.
	UncoveredMembers []string
	// UncoveredBranches are the arms of branches no test took, "file:line:
	// never goes on to line 151 (Type.method)" (--coverage
	// branches); nil —
	// not counted. Branches is how many arms were counted.
	UncoveredBranches []string
	Branches          int
	// Transitions and Members are how many of each were counted (the
	// coverage's totals, with Branches).
	Transitions, Members int
	// Excluded are the base tests the extension excludes: listed, and run
	// with --compare; their failures do not fail the run.
	Excluded []Excluded
	// NotRun are the tests that did not run on a driver for want of a
	// stand.
	NotRun []NotRun
	// Pending are the tests marked @pending the filters chose, not run
	// (without Options.Pending).
	Pending []Pending
	// Declared are the model's tests, the filters' choice aside, and
	// PendingAll those of them marked @pending: done is Declared less
	// PendingAll at most.
	Declared, PendingAll int
}

// ModelCoverage is the model's coverage counted (--coverage transitions,
// model, branches): what was covered of the transitions, the public
// commands and queries, events and errors, and the branches' arms, in
// percent of all of them; ok is false when none was counted.
func (r *Report) ModelCoverage() (pct float64, ok bool) {
	total, missed := 0, 0
	if r.UncoveredMoves != nil {
		total, missed = total+r.Transitions, missed+len(r.UncoveredMoves)
	}
	if r.UncoveredMembers != nil {
		total, missed = total+r.Members, missed+countMissed(r.UncoveredMembers)
	}
	if r.UncoveredBranches != nil {
		total, missed = total+r.Branches, missed+len(r.UncoveredBranches)
	}
	if total == 0 {
		return 0, false
	}
	return 100 * float64(total-missed) / float64(total), true
}

// countMissed counts the members not covered: an invariant's error a test
// gets is a failure of its own, not a member left.
func countMissed(list []string) int {
	n := 0
	for _, m := range list {
		if !strings.Contains(m, ": @invariant, but a test gets it") {
			n++
		}
	}
	return n
}

// Failed returns the number of failed tests.
func (r *Report) Failed() int {
	n := 0
	for i := range r.Tests {
		if !r.Tests[i].Passed() {
			n++
		}
	}
	return n
}

// Test is a test result and its place in the source.
type Test struct {
	*reasonr.TestResult
	File string
	Line int
	// Duration is the time of all runs of the test on all drivers.
	Duration time.Duration
	// Manual is what the tester did on the manual driver (plan 0036); nil
	// — not run by hand.
	Manual *Manual
	// Pending is the reason of a test marked @pending run with
	// Options.Pending; "" — a test that runs.
	Pending string
	// Scenario is a failed test's steps in words when the model has no
	// sources (a model file, compiler plan 0068): what it does without its
	// code.
	Scenario []string
}

// Manual is a test's run by a person (--driver manual, plan 0036).
type Manual struct {
	// Skipped: the tester skipped the test.
	Skipped bool `json:"skipped,omitempty"`
	// Note is the tester's note on the test: the experience as a whole.
	Note string `json:"note,omitempty"`
	// Steps say who did each step: a person or the system.
	Steps []ManualStep `json:"steps,omitempty"`
}

// ManualStep is a step of a manual run.
type ManualStep struct {
	Section string `json:"section"`           // given, when, then
	Step    string `json:"step"`              // the method: Booking.Ride.Request; clock(+5m)
	By      string `json:"by"`                // person or system
	Place   string `json:"place,omitempty"`   // the place a person used: Rider.Home:Ride.Request
	Warning string `json:"warning,omitempty"` // done with other values
	Comment string `json:"comment,omitempty"` // the tester's comment on the step
}

// ErrLeft is ManualRun.Begin's error when the tester left the test for
// another one before starting it: the test is not run.
var ErrLeft = errors.New("the tester left the test")

// ManualRun is a driver run a person drives (--driver manual): the
// runner tells it the test before the run and asks its verdict after.
type ManualRun interface {
	// Begin shows the test and waits for the tester to start it; skip —
	// the tester skipped it; ErrLeft — the tester chose another test.
	Begin(ctx context.Context, name string) (skip bool, err error)
	// End shows the test's failures and waits for the tester's verdict:
	// failed — the tester failed it; note — the tester's note.
	End(ctx context.Context, failures []string) (failed bool, out *Manual, err error)
}

// Run runs the tests of the model m: each on a new in-memory engine or on
// the driver Options.NewDriver.
// error is a build or execution fault outside the tests.
func Run(ctx context.Context, m *reasonr.Model, opts Options) (*Report, error) {
	p := opts.prepared
	if p == nil {
		p = prepare(m)
	}
	mach, pos, files := p.mach, p.pos, p.files
	rep := &Report{Extension: m.Extension()}
	chosen := func(name string) bool {
		return (opts.Run == nil || opts.Run.MatchString(name)) && pos[name].in(opts.Only) && (opts.Select == nil || opts.Select[name])
	}
	excludedName := map[string]bool{}
	pending := map[string]string{}
	for _, sc := range m.Scenarios() {
		switch {
		case sc.Excluded != nil:
			excludedName[sc.Name] = true
		case sc.Kind != reasonr.ScenarioTest:
		default:
			rep.Declared++
			if sc.Pending != "" {
				pending[sc.Name] = sc.Pending
				rep.PendingAll++
			}
		}
	}
	var names []string
	for _, name := range mach.Tests() {
		// A test model file holds the excluded base tests: they run only
		// to compare.
		if !chosen(name) || excludedName[name] && !opts.compare {
			continue
		}
		if reason := pending[name]; reason != "" && !opts.Pending {
			p := pos[name]
			rep.Pending = append(rep.Pending, Pending{Name: name, File: p.Filename, Line: p.Line, Reason: reason})
			continue
		}
		names = append(names, name)
	}
	// An excluded base test is in the program only to compare: listed
	// otherwise.
	for _, sc := range m.Scenarios() {
		if x := sc.Excluded; x != nil && chosen(sc.Name) && !slices.Contains(names, sc.Name) {
			rep.Excluded = append(rep.Excluded, excludedOf(sc, files))
		}
	}
	drivers := opts.Drivers
	if len(drivers) == 0 && len(opts.Unavailable) == 0 {
		drivers = []Driver{{Name: "memory"}}
	}
	for _, d := range slices.Sorted(maps.Keys(opts.Unavailable)) {
		for _, name := range names {
			rep.NotRun = append(rep.NotRun, NotRun{Name: name, Driver: d, Reason: opts.Unavailable[d]})
		}
	}
	if len(drivers) == 0 {
		return rep, nil // no driver has a stand
	}
	var seen *moves
	if opts.Coverage.Transitions {
		seen = &moves{}
	}
	var touched *members
	if opts.Coverage.Model {
		touched = newMembers()
	}
	if opts.Debugger != nil {
		mach.SetDebugger(opts.Debugger)
		defer mach.SetDebugger(nil)
	}
	var branches *reasonr.Branches
	if opts.Coverage.Branches {
		branches = mach.CoverBranches() // the memory driver's runs mark them
		branches.Reset()
	}
	results := make([]*reasonr.TestResult, len(names))
	manual := make([]*Manual, len(names))
	errs := make([]error, len(names))
	took := make([]time.Duration, len(names))
	notRun := make([][]NotRun, len(names))
	var pick func(ctx context.Context, tests []kind.TestEntry) (int, error)
	for _, d := range drivers {
		if d.Pick != nil {
			pick = d.Pick
		}
	}
	if pick != nil {
		// A person chooses the tests one by one; a test left before its start
		// keeps its earlier run, if any.
		rel := map[string]string{}
		for r, name := range files {
			rel[name] = r
		}
		tests := make([]kind.TestEntry, len(names))
		for i, name := range names {
			p := pos[name]
			tests[i] = kind.TestEntry{Name: name, File: cmp.Or(rel[p.Filename], p.Filename), Line: p.Line, Lesson: p.Lesson, Course: p.Course, Hints: p.Hints}
		}
		for {
			i, err := pick(ctx, tests)
			if err != nil {
				return nil, err
			}
			if i < 0 || i >= len(names) {
				break
			}
			start := time.Now()
			res, m, nr, err := runs(ctx, mach, names[i], drivers, opts, seen, touched)
			if errors.Is(err, ErrLeft) {
				continue
			}
			results[i], manual[i], notRun[i], errs[i], took[i] = res, m, nr, err, time.Since(start)
			if err != nil {
				break
			}
		}
	} else {
		par := max(opts.Parallel, 1)
		sem := make(chan struct{}, par)
		var wg sync.WaitGroup
		for i, name := range names {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer func() { <-sem; wg.Done() }()
				start := time.Now()
				results[i], manual[i], notRun[i], errs[i] = runs(ctx, mach, name, drivers, opts, seen, touched)
				took[i] = time.Since(start)
			}()
			if par == 1 {
				wg.Wait()
			}
		}
		wg.Wait()
		// What the tests did not go through, they go through again
		// (compiler plan 0067): a test whose step can take the place or
		// the transition runs once more on its driver.
		for _, drv := range drivers {
			if drv.Reruns == nil {
				continue
			}
			for _, rr := range drv.Reruns() {
				i := testAt(names, pos, files, rr.At)
				if i < 0 || errs[i] != nil || results[i] == nil {
					continue
				}
				start := time.Now()
				res, err := rerun(ctx, mach, names[i], drv, rr.Run, opts)
				took[i] += time.Since(start)
				if err != nil {
					errs[i] = err
					continue
				}
				results[i].Failures = append(results[i].Failures, res.Failures...)
			}
		}
	}
	excluded := map[string]*reasonr.Scenario{}
	for _, sc := range m.Scenarios() {
		if sc.Excluded != nil {
			excluded[sc.Name] = &sc
		}
	}
	for i, name := range names {
		rep.NotRun = append(rep.NotRun, notRun[i]...)
		if results[i] == nil && errs[i] == nil {
			continue // not picked, or not run on any driver
		}
		if errs[i] != nil {
			return nil, fmt.Errorf("test %q: %w", name, errs[i])
		}
		res := results[i]
		p := pos[name]
		for i := range res.Failures {
			f := &res.Failures[i]
			if f.Line == 0 {
				f.File, f.Line = p.Filename, p.Line // the step place is unknown — the test place
			} else if name, ok := files[f.File]; ok {
				f.File = name
			}
		}
		t := Test{TestResult: res, File: p.Filename, Line: p.Line, Duration: took[i], Manual: manual[i], Pending: pending[name]}
		if !res.Passed() && !m.HasSources() {
			t.Scenario = scenarioOf(m.Words(name))
		}
		if sc := excluded[name]; sc != nil {
			x := excludedOf(*sc, files)
			x.Result = &t
			rep.Excluded = append(rep.Excluded, x)
			continue
		}
		rep.Tests = append(rep.Tests, t)
	}
	if seen != nil {
		rep.UncoveredMoves, rep.Transitions = seen.uncovered(mach.Schema())
	}
	if touched != nil {
		rep.UncoveredMembers, rep.Members = touched.uncovered(mach.Schema())
	}
	if branches != nil {
		// A module the model requires has its own tests: its branches are
		// not the model's, as its members are not (members.go).
		sc := mach.Schema()
		own := func(fn string) bool {
			i := strings.LastIndexByte(fn, '.')
			if i < 0 {
				return true
			}
			ti := sc.Lookup(fn[:i])
			return ti == nil || ti.Module == ""
		}
		rep.Branches, rep.UncoveredBranches = branches.TotalOf(own), []string{}
		for _, a := range branches.Untaken() {
			if !own(a.Func) {
				continue
			}
			file := a.File
			if abs := files[file]; abs != "" {
				file = abs
			}
			what := fmt.Sprintf("never goes on to line %d", a.To)
			if a.To == 0 || a.To == a.Line {
				what = "an arm of the condition never taken"
			}
			rep.UncoveredBranches = append(rep.UncoveredBranches, fmt.Sprintf("%s:%d: %s (%s)", file, a.Line, what, a.Func))
		}
	}
	return rep, nil
}

// scenarioOf is a scenario's steps in words in the order of their lines.
func scenarioOf(words map[int]string) []string {
	var out []string
	for _, line := range slices.Sorted(maps.Keys(words)) {
		out = append(out, words[line])
	}
	return out
}

// excludedOf is the report's entry of an excluded base test.
func excludedOf(sc reasonr.Scenario, files map[string]string) Excluded {
	x := sc.Excluded
	at := cmp.Or(files[x.File], x.File)
	return Excluded{Name: sc.Name, File: sc.File, Line: sc.Line, Reason: x.Reason, Extension: x.Extension,
		At: at + ":" + strconv.Itoa(x.Line)}
}

// runs runs a test on the drivers in order: on each as many times as its
// first run says. Failures carry the driver, failures after the test's
// first run carry the run number (from 1). A driver with no stand for the
// test (ErrNoStand) is in notRun.
func runs(ctx context.Context, mach *reasonr.Model, name string, drivers []Driver, opts Options, seen *moves, touched *members) (out *reasonr.TestResult, manual *Manual, notRun []NotRun, _ error) {
	n := 0 // test runs before the current one
drivers:
	for _, drv := range drivers {
		for run, k := 0, 1; run < k; run, n = run+1, n+1 {
			var d reasonr.Driver
			var release func()
			if drv.New == nil {
				// The test clock goes from the current time (RFC §27.5).
				e := memory.New(mach, memory.Options{Now: time.Now().UTC(), CheckDeterminism: opts.CheckDeterminism, Backend: opts.Backend})
				d = newMemoryDriver(e)
				release = func() {
					if seen != nil {
						seen.collect(e)
					}
					if touched != nil {
						touched.collect(e)
					}
				}
			} else {
				var err error
				if d, release, err = drv.New(ctx, run); err != nil {
					if noStand(err) {
						notRun = append(notRun, NotRun{Name: name, Driver: drv.Name, Reason: err.Error()})
						continue drivers
					}
					return nil, nil, nil, err
				}
			}
			mr, byHand := d.(ManualRun)
			if byHand {
				skip, err := mr.Begin(ctx, name)
				if err != nil {
					release()
					return nil, nil, nil, err
				}
				if skip {
					release()
					manual = &Manual{Skipped: true}
					if out == nil {
						out = &reasonr.TestResult{Name: name}
					}
					continue
				}
			}
			res, err := mach.RunScenario(ctx, name, d, reasonr.TestOptions{Seed: opts.Seed})
			if byHand && err == nil {
				var says []string
				for i := range res.Failures {
					says = append(says, Message(&res.Failures[i]))
				}
				failed, m, verr := mr.End(ctx, says)
				if verr != nil {
					err = verr
				} else {
					manual = m
					if failed {
						res.Failures = append(res.Failures, reasonr.Failure{Kind: reasonr.FailFault, Section: reasonr.Then,
							Message: "the tester failed the test: " + m.Note})
					}
				}
			}
			if run == 0 && err == nil && drv.Runs != nil {
				k = drv.Runs(d)
			}
			release()
			if err != nil {
				return nil, nil, nil, err
			}
			if touched != nil && drv.New == nil {
				touched.touch(mach.Schema(), res.Touched)
			}
			for i := range res.Failures {
				if drv.New != nil {
					res.Failures[i].Driver = drv.Name
				}
				if n > 0 {
					res.Failures[i].Run = n + 1
				}
			}
			if out == nil {
				out = res
				continue
			}
			out.Failures = append(out.Failures, res.Failures...)
		}
	}
	return out, manual, notRun, nil
}

type position struct {
	Filename string
	Line     int
	End      int // the last line of the declaration
	// A lesson's title, its first course, its steps' hints by line.
	Lesson, Course string
	Hints          map[int]string
}

// in reports whether the test matches the choice only.
func (p position) in(only *Location) bool {
	if only == nil {
		return true
	}
	abs, err := filepath.Abs(p.Filename)
	if err != nil || abs != only.File {
		return false
	}
	return only.Line == 0 || p.Line <= only.Line && only.Line <= p.End
}

// prepared is a loaded model program and the test places: a worker
// prepares them once per model, not per test.
type prepared struct {
	mach  *reasonr.Model
	pos   map[string]position
	files map[string]string // the path relative to the module → the path for the report
}

func prepare(m *reasonr.Model) *prepared {
	p := &prepared{mach: m, pos: map[string]position{}, files: m.Files()}
	course := map[string]string{}
	for _, c := range m.Courses() {
		for _, l := range c.Lessons {
			if course[l] == "" {
				course[l] = c.Name
			}
		}
	}
	for _, sc := range m.Scenarios() {
		p.pos[sc.Name] = position{Filename: sc.File, Line: sc.Line, End: sc.End, Lesson: sc.Lesson, Course: course[sc.Lesson], Hints: sc.Hints}
	}
	return p
}

// testAt is the index of the test whose lines hold step at; -1 — none.
func testAt(names []string, pos map[string]position, files map[string]string, at reasonr.StepAt) int {
	file := cmp.Or(files[at.File], at.File)
	for i, name := range names {
		p := pos[name]
		if p.Filename == file && p.Line <= at.Line && at.Line <= p.End {
			return i
		}
	}
	return -1
}

// rerun runs a test once more on a driver, its run run: its failures carry
// the driver and the run (from 1).
func rerun(ctx context.Context, mach *reasonr.Model, name string, drv Driver, run int, opts Options) (*reasonr.TestResult, error) {
	d, release, err := drv.New(ctx, run)
	if err != nil {
		return nil, err
	}
	res, err := mach.RunScenario(ctx, name, d, reasonr.TestOptions{Seed: opts.Seed})
	release()
	if err != nil {
		return nil, err
	}
	for i := range res.Failures {
		res.Failures[i].Driver, res.Failures[i].Run = drv.Name, run+1
	}
	return res, nil
}
