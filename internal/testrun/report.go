package testrun

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// JSONVersion is the version of the reasonrd test --format json report.
const JSONVersion = 1

var (
	msgErrors    = "errors: %s"
	msgFault     = "runtime failure: %s"
	msgMissError = "expected error %s, got: %s"
	msgUnexpErr  = "unexpected error %s"
	msgMissNote  = "no notification %s; sent: %s"
	msgMissReq   = "no external request %s; sent: %s"
	msgEvents    = "event %s raised %s times, expected %s; raised: %s"
	msgMismatch  = "%s: field %s = %s, expected %s"
	msgNoResult  = "%s: result is %s, expected %s"
	msgNoRow     = "%s: no row has them; the rows: %s"
	msgNoRows    = "%s: no row has them; there are no rows"
	msgARow      = "%s: a row has them: %s"
	msgFake      = "a fake called %s — errors: %s"
	msgUI        = "the action is not available in the UI: %s"
	msgRun       = "run %d (%s): "
	msgUncovered = "UI places not covered: %d"
	msgMoves     = "transitions not covered: %d"
	msgMembers   = "model members not covered: %d"
	msgBranches  = "branch arms not covered: %d of %d"
	msgNone      = "none"
	msgOK        = "tests: %d"
	msgFailed    = "failed: %d of %d"
	msgExcluded  = "excluded: %d"
	msgNotRun    = "not run: %d"
	msgPending   = "pending: %d"
)

// Message returns the failure text (without the section).
func Message(f *reasonr.Failure) string {
	list := func(xs []string) string {
		if len(xs) == 0 {
			return msgNone
		}
		return strings.Join(xs, ", ")
	}
	first := func(xs []string) string {
		if len(xs) == 0 {
			return ""
		}
		return xs[0]
	}
	var s string
	switch f.Kind {
	case reasonr.FailStep:
		s = f.Step + " — " + fmt.Sprintf(msgErrors, list(f.Actual))
	case reasonr.FailFault:
		s = fmt.Sprintf(msgFault, f.Message)
		if f.Step != "" {
			s = f.Step + " — " + s
		}
	case reasonr.FailMissingError:
		s = fmt.Sprintf(msgMissError, f.Expected, list(f.Actual))
	case reasonr.FailUnexpectedError:
		s = fmt.Sprintf(msgUnexpErr, first(f.Actual))
	case reasonr.FailMissingNotification:
		s = fmt.Sprintf(msgMissNote, f.Expected, list(f.Actual))
	case reasonr.FailMissingRequest:
		s = fmt.Sprintf(msgMissReq, f.Expected, list(f.Actual))
	case reasonr.FailEvents:
		s = fmt.Sprintf(msgEvents, f.Expected, f.Message, f.Field, list(f.Actual))
	case reasonr.FailMismatch:
		s = fmt.Sprintf(msgMismatch, f.Step, f.Field, first(f.Actual), f.Expected)
	case reasonr.FailNoResult:
		s = fmt.Sprintf(msgNoResult, f.Step, first(f.Actual), f.Expected)
	case reasonr.FailRows:
		switch {
		case f.Expected == "excludes":
			s = fmt.Sprintf(msgARow, f.Step, first(f.Actual))
		case len(f.Actual) == 0:
			s = fmt.Sprintf(msgNoRows, f.Step)
		default:
			s = fmt.Sprintf(msgNoRow, f.Step, list(f.Actual))
		}
	case reasonr.FailFake:
		s = fmt.Sprintf(msgFake, f.Step, list(f.Actual))
	case reasonr.FailUI:
		s = fmt.Sprintf(msgUI, f.Message)
		if f.Step != "" {
			s = f.Step + " — " + s
		}
	}
	if f.Run > 0 {
		s = fmt.Sprintf(msgRun, f.Run, cmp.Or(f.Driver, "memory")) + s
	}
	return s
}

// WriteText prints a report like go test: failures with the place and
// messages, with verbose every test and its steps; at the end the model's
// summary line.
func WriteText(w io.Writer, rep *Report, verbose bool) error {
	var b strings.Builder
	for i := range rep.Tests {
		t := &rep.Tests[i]
		if verbose {
			fmt.Fprintf(&b, "=== RUN   %s\n", t.Name)
			for _, st := range t.Steps {
				// A step with a title reads as people say it, its code below.
				switch {
				case st.Meanwhile && st.Says != "":
					fmt.Fprintf(&b, "    meanwhile %s\n          %s\n", st.Says, st.Text)
				case st.Meanwhile:
					fmt.Fprintf(&b, "    meanwhile %s\n", st.Text)
				case st.Says != "":
					fmt.Fprintf(&b, "    %-5s %s\n          %s\n", st.Section, st.Says, st.Text)
				default:
					fmt.Fprintf(&b, "    %-5s %s\n", st.Section, st.Text)
				}
				for i, e := range st.Errors {
					if i < len(st.ErrorSays) && st.ErrorSays[i] != "" {
						e += ": " + st.ErrorSays[i]
					}
					fmt.Fprintf(&b, "          error %s\n", e)
				}
				for _, n := range st.Notifications {
					fmt.Fprintf(&b, "          notification %s\n", n)
				}
				for _, r := range st.Requests {
					fmt.Fprintf(&b, "          request %s\n", r)
				}
			}
		}
		switch {
		case t.Manual != nil && t.Manual.Skipped:
			fmt.Fprintf(&b, "--- SKIP: %s (the tester skipped it)\n", t.Name)
		case !t.Passed():
			fmt.Fprintf(&b, "--- FAIL: %s\n", t.Name)
			for _, st := range t.Scenario {
				fmt.Fprintf(&b, "    | %s\n", st)
			}
			for j := range t.Failures {
				f := &t.Failures[j]
				msg := strings.ReplaceAll(Message(f), "\n", "\n    ")
				if f.Says != "" {
					msg = f.Says + "\n        " + strings.ReplaceAll(msg, "\n    ", "\n        ")
				}
				fmt.Fprintf(&b, "    %s:%d: %s: %s\n", f.File, f.Line, f.Section, msg)
			}
		case t.Pending != "":
			fmt.Fprintf(&b, "--- PASS: %s (pending: %s — the mark stays until it is removed)\n", t.Name, t.Pending)
		case verbose || t.Manual != nil:
			fmt.Fprintf(&b, "--- PASS: %s\n", t.Name)
		}
		if m := t.Manual; m != nil && !m.Skipped {
			if m.Note != "" {
				fmt.Fprintf(&b, "    the tester: %s\n", m.Note)
			}
			for _, st := range m.Steps {
				line := "    " + st.Section + " " + st.Step + " — by the " + st.By
				if st.Place != "" {
					line += " at " + st.Place
				}
				if st.Warning != "" {
					line += " (" + st.Warning + ")"
				}
				fmt.Fprintln(&b, line)
				if st.Comment != "" {
					fmt.Fprintf(&b, "        the tester: %s\n", st.Comment)
				}
			}
		}
	}
	for _, x := range rep.Excluded {
		what := ""
		switch {
		case x.Result == nil:
		case x.Result.Passed():
			what = "; with the extension it passes"
		default:
			what = "; with the extension it fails"
		}
		fmt.Fprintf(&b, "--- EXCLUDED: %s (%s: %s, %s)%s\n", x.Name, cmp.Or(x.Extension, "base"), x.Reason, x.At, what)
		if x.Result != nil {
			for j := range x.Result.Failures {
				f := &x.Result.Failures[j]
				fmt.Fprintf(&b, "    %s:%d: %s: %s\n", f.File, f.Line, f.Section, strings.ReplaceAll(Message(f), "\n", "\n    "))
			}
		}
	}
	for _, n := range rep.NotRun {
		fmt.Fprintf(&b, "--- NOT RUN: %s on %s: %s\n", n.Name, n.Driver, n.Reason)
	}
	if verbose {
		for _, p := range rep.Pending {
			fmt.Fprintf(&b, "--- PENDING: %s (%s, %s:%d)\n", p.Name, p.Reason, p.File, p.Line)
		}
	}
	if len(rep.Uncovered) > 0 {
		fmt.Fprintf(&b, msgUncovered+"\n", len(rep.Uncovered))
		for _, p := range rep.Uncovered {
			fmt.Fprintf(&b, "    %s\n", p)
		}
	}
	if len(rep.UncoveredMoves) > 0 {
		fmt.Fprintf(&b, msgMoves+"\n", len(rep.UncoveredMoves))
		for _, m := range rep.UncoveredMoves {
			fmt.Fprintf(&b, "    %s\n", m)
		}
	}
	if len(rep.UncoveredMembers) > 0 {
		fmt.Fprintf(&b, msgMembers+"\n", len(rep.UncoveredMembers))
		for _, m := range rep.UncoveredMembers {
			fmt.Fprintf(&b, "    %s\n", m)
		}
	}
	if len(rep.UncoveredBranches) > 0 {
		fmt.Fprintf(&b, msgBranches+"\n", len(rep.UncoveredBranches), rep.Branches)
		for _, m := range rep.UncoveredBranches {
			fmt.Fprintf(&b, "    %s\n", m)
		}
	}
	if pct, ok := rep.ModelCoverage(); ok {
		fmt.Fprintf(&b, "model coverage: %.1f%%\n", math.Round(pct*10)/10)
	}
	name := rep.Module
	if rep.Extension != "" {
		name += " [" + rep.Extension + "]"
	}
	var more string
	if len(rep.Excluded) > 0 {
		more += ", " + fmt.Sprintf(msgExcluded, len(rep.Excluded))
	}
	if len(rep.NotRun) > 0 {
		more += ", " + fmt.Sprintf(msgNotRun, len(rep.NotRun))
	}
	if len(rep.Pending) > 0 {
		more += ", " + fmt.Sprintf(msgPending, len(rep.Pending))
	}
	switch n := rep.Failed(); {
	case n > 0:
		fmt.Fprintf(&b, "FAIL\t%s\t"+msgFailed+"%s\n", name, n, len(rep.Tests), more)
	case len(rep.Tests) == 0 && len(rep.Pending) > 0:
		// Nothing ran but tests that wait: no acceptance to report.
		fmt.Fprintf(&b, "PENDING\t%s\t"+msgOK+"%s\n", name, 0, more)
	default:
		fmt.Fprintf(&b, "ok\t%s\t"+msgOK+"%s\n", name, len(rep.Tests), more)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

type jsonOutput struct {
	Version int         `json:"version"`
	Models  []jsonModel `json:"models"`
}

type jsonModel struct {
	Module    string     `json:"module"`
	Extension string     `json:"extension,omitempty"`
	Passed    int        `json:"passed"`
	Failed    int        `json:"failed"`
	Tests     []jsonTest `json:"tests"`
	// Uncovered are the places without steps (--coverage ui).
	Uncovered []string `json:"uncovered,omitempty"`
	// UncoveredMoves are the transitions no test went through (--coverage transitions).
	UncoveredMoves []string `json:"uncoveredTransitions,omitempty"`
	// UncoveredMembers are the members of the model no test touched (--coverage model).
	UncoveredMembers []string `json:"uncoveredMembers,omitempty"`
	// UncoveredBranches are the arms of branches no test took (--coverage branches).
	UncoveredBranches []string `json:"uncoveredBranches,omitempty"`
	// Coverage is what was counted of the model and its share covered
	// (--coverage transitions, model, branches): the badge's number and the
	// release's gate read total.
	Coverage *jsonCoverage `json:"coverage,omitempty"`
	// Excluded are the base tests the extension excludes, with their runs
	// under --compare (compiler plan 0068).
	Excluded []jsonExcluded `json:"excluded,omitempty"`
	// NotRun are the tests a driver had no stand for.
	NotRun []jsonNotRun `json:"notRun,omitempty"`
	// Pending are the tests marked @pending the filters chose, not run;
	// Declared are the model's tests and PendingAll those of them marked
	// @pending, the filters' choice aside.
	Pending    []jsonPending `json:"pending,omitempty"`
	Declared   int           `json:"declared"`
	PendingAll int           `json:"pendingAll,omitempty"`
}

type jsonPending struct {
	Name   string `json:"name"`
	File   string `json:"file"`
	Line   int    `json:"line"`
	Status string `json:"status"` // pending
	Reason string `json:"reason"`
}

type jsonExcluded struct {
	Name      string `json:"name"`
	File      string `json:"file"`
	Line      int    `json:"line"`
	Status    string `json:"status"` // excluded
	Reason    string `json:"reason"`
	Extension string `json:"extension,omitempty"`
	At        string `json:"at"`
	// Result is the test's run with the extension (--compare).
	Result *jsonTest `json:"result,omitempty"`
}

type jsonNotRun struct {
	Name   string `json:"name"`
	Status string `json:"status"` // notRun
	Driver string `json:"driver"`
	Reason string `json:"reason"`
}

type jsonCoverage struct {
	Transitions *jsonCount `json:"transitions,omitempty"`
	Members     *jsonCount `json:"members,omitempty"`
	Branches    *jsonCount `json:"branches,omitempty"`
	Total       float64    `json:"total"`
}

type jsonCount struct {
	Total   int `json:"total"`
	Covered int `json:"covered"`
}

// coverageOf is the report's coverage for the JSON; nil — none counted.
func coverageOf(rep *Report) *jsonCoverage {
	pct, ok := rep.ModelCoverage()
	if !ok {
		return nil
	}
	c := &jsonCoverage{Total: math.Round(pct*10) / 10}
	if rep.UncoveredMoves != nil {
		c.Transitions = &jsonCount{rep.Transitions, rep.Transitions - len(rep.UncoveredMoves)}
	}
	if rep.UncoveredMembers != nil {
		c.Members = &jsonCount{rep.Members, rep.Members - countMissed(rep.UncoveredMembers)}
	}
	if rep.UncoveredBranches != nil {
		c.Branches = &jsonCount{rep.Branches, rep.Branches - len(rep.UncoveredBranches)}
	}
	return c
}

type jsonTest struct {
	Name     string        `json:"name"`
	File     string        `json:"file"`
	Line     int           `json:"line"`
	Passed   bool          `json:"passed"`
	Status   string        `json:"status"`     // passed or failed
	Duration float64       `json:"durationMs"` // all runs of the test, ms
	Failures []jsonFailure `json:"failures,omitempty"`
	Steps    []jsonStep    `json:"steps,omitempty"`
	// Manual is the run by a person (--driver manual).
	Manual *Manual `json:"manual,omitempty"`
	// Scenario is a failed test's steps in words when the model has no
	// sources (a model file).
	Scenario []string `json:"scenario,omitempty"`
	// Pending is the reason of a test marked @pending run with --pending.
	Pending string `json:"pending,omitempty"`
}

type jsonFailure struct {
	Kind     string   `json:"kind"`
	Section  string   `json:"section"`
	File     string   `json:"file"`
	Line     int      `json:"line"`
	Step     string   `json:"step,omitempty"`
	Says     string   `json:"says,omitempty"`
	Field    string   `json:"field,omitempty"`
	Expected string   `json:"expected,omitempty"`
	Actual   []string `json:"actual,omitempty"`
	Message  string   `json:"message"`
	Run      int      `json:"run,omitempty"`
	Driver   string   `json:"driver,omitempty"`
}

type jsonStep struct {
	Section       string   `json:"section"`
	Text          string   `json:"text"`
	Says          string   `json:"says,omitempty"`
	Errors        []string `json:"errors,omitempty"`
	ErrorSays     []string `json:"errorSays,omitempty"`
	Notifications []string `json:"notifications,omitempty"`
	Requests      []string `json:"requests,omitempty"`
}

// says drops the errors' texts when no error has one.
func says(list []string) []string {
	for _, s := range list {
		if s != "" {
			return list
		}
	}
	return nil
}

// WriteJSON prints the reports of the models as one object (the format is
// in AGENTS.md); with verbose, the test steps.
func WriteJSON(w io.Writer, reps []*Report, verbose bool) error {
	out := jsonOutput{Version: JSONVersion, Models: []jsonModel{}}
	for _, rep := range reps {
		jm := jsonModel{Module: rep.Module, Extension: rep.Extension, Failed: rep.Failed(), Tests: []jsonTest{}, Uncovered: rep.Uncovered,
			UncoveredMoves: rep.UncoveredMoves, UncoveredMembers: rep.UncoveredMembers, UncoveredBranches: rep.UncoveredBranches,
			Coverage: coverageOf(rep), Declared: rep.Declared, PendingAll: rep.PendingAll}
		jm.Passed = len(rep.Tests) - jm.Failed
		for _, p := range rep.Pending {
			jm.Pending = append(jm.Pending, jsonPending{Name: p.Name, File: p.File, Line: p.Line, Status: "pending", Reason: p.Reason})
		}
		for _, x := range rep.Excluded {
			jx := jsonExcluded{Name: x.Name, File: x.File, Line: x.Line, Status: "excluded", Reason: x.Reason, Extension: x.Extension, At: x.At}
			if x.Result != nil {
				jt := jsonTestOf(x.Result, verbose)
				jx.Result = &jt
			}
			jm.Excluded = append(jm.Excluded, jx)
		}
		for _, n := range rep.NotRun {
			jm.NotRun = append(jm.NotRun, jsonNotRun{Name: n.Name, Status: "notRun", Driver: n.Driver, Reason: n.Reason})
		}
		for i := range rep.Tests {
			jm.Tests = append(jm.Tests, jsonTestOf(&rep.Tests[i], verbose))
		}
		out.Models = append(out.Models, jm)
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(out)
}

// jsonTestOf is a test's result in the JSON report.
func jsonTestOf(t *Test, verbose bool) jsonTest {
	jt := jsonTest{Name: t.Name, File: t.File, Line: t.Line, Passed: t.Passed(), Status: "passed",
		Duration: float64(t.Duration.Microseconds()) / 1000, Manual: t.Manual, Scenario: t.Scenario, Pending: t.Pending}
	if !jt.Passed {
		jt.Status = "failed"
	}
	for j := range t.Failures {
		f := &t.Failures[j]
		jt.Failures = append(jt.Failures, jsonFailure{
			Kind: f.Kind.String(), Section: f.Section.String(), File: f.File, Line: f.Line, Step: f.Step, Says: f.Says, Field: f.Field,
			Expected: f.Expected, Actual: f.Actual, Message: Message(f), Run: f.Run, Driver: f.Driver,
		})
	}
	if verbose {
		for _, st := range t.Steps {
			section := st.Section.String()
			if st.Meanwhile {
				section = "meanwhile"
			}
			jt.Steps = append(jt.Steps, jsonStep{
				Section: section, Text: st.Text, Says: st.Says, Errors: st.Errors, ErrorSays: says(st.ErrorSays),
				Notifications: st.Notifications, Requests: st.Requests,
			})
		}
	}
	return jt
}
