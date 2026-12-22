package manual

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
)

// noted is a test the tester finished: the verdict, the failed checks, the
// note and the steps with the tester's comments.
type noted struct {
	model, name string
	failed      bool
	failures    []string
	m           *testrun.Manual
	at          time.Time
}

// wrote keeps a finished test and rewrites --notes, so a run left
// unfinished keeps what the tester did.
func (e *Engine) wrote(model, name string, failed bool, failures []string, m *testrun.Manual) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := noted{model: model, name: name, failed: failed || len(failures) > 0, failures: failures, m: m, at: time.Now()}
	// A test run again replaces its earlier run.
	if i := slices.IndexFunc(e.done, func(d noted) bool { return d.model == model && d.name == name }); i >= 0 {
		t.at = e.done[i].at
		e.done = append(slices.Delete(e.done, i, i+1), t)
	} else {
		e.done = append(e.done, t)
	}
	if e.notes == "" {
		return
	}
	if err := os.WriteFile(e.notes, []byte(notesText(e.done)), 0o644); err != nil {
		fmt.Fprintf(e.out, "reasonr: --notes: %v\n", err)
	}
}

// notesText is the run's report in Markdown: a table of the verdicts, then
// each test with the tester's note, the failed checks and the steps — who
// did each, where, the warnings and the comments.
func notesText(done []noted) string {
	var b strings.Builder
	start := done[0].at
	for _, t := range done {
		if t.at.Before(start) {
			start = t.at
		}
	}
	fmt.Fprintf(&b, "# Manual test run, %s\n\n", start.Format("2006-01-02 15:04"))
	passed, failed, skipped := 0, 0, 0
	for _, t := range done {
		switch {
		case t.m.Skipped:
			skipped++
		case t.failed:
			failed++
		default:
			passed++
		}
	}
	fmt.Fprintf(&b, "%d passed, %d failed, %d skipped.\n\n| Test | Model | Verdict | Note |\n|---|---|---|---|\n", passed, failed, skipped)
	for _, t := range done {
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", cell(t.name), t.model, verdictOf(t), cell(t.m.Note))
	}
	for _, t := range done {
		if t.m.Skipped {
			continue
		}
		fmt.Fprintf(&b, "\n## %s — %s\n\n", t.name, verdictOf(t))
		if t.m.Note != "" {
			fmt.Fprintf(&b, "**The tester:** %s\n\n", t.m.Note)
		}
		if len(t.failures) > 0 {
			b.WriteString("Failed checks:\n\n")
			for _, f := range t.failures {
				fmt.Fprintf(&b, "- %s\n", strings.ReplaceAll(f, "\n", " "))
			}
			b.WriteString("\n")
		}
		for _, s := range t.m.Steps {
			line := fmt.Sprintf("- %s `%s` — by the %s", s.Section, s.Step, s.By)
			if s.Place != "" {
				line += " at `" + s.Place + "`"
			}
			if s.Warning != "" {
				line += " — " + s.Warning
			}
			b.WriteString(line + "\n")
			if s.Comment != "" {
				fmt.Fprintf(&b, "  > %s\n", strings.ReplaceAll(s.Comment, "\n", "\n  > "))
			}
		}
	}
	return b.String()
}

func verdictOf(t noted) string {
	switch {
	case t.m.Skipped:
		return "skipped"
	case t.failed:
		return "failed"
	}
	return "passed"
}

// cell is text safe in a Markdown table cell.
func cell(s string) string {
	return strings.NewReplacer("|", "\\|", "\n", " ").Replace(s)
}
