// Package manual is the manual test driver (reasonrd test --driver manual,
// plan 0036): a person clicks a test through the real apps, and the
// checklist page ticks each step as the engine sees it done. The given
// steps run by themselves in the mode "everything up to when"; in the mode
// "step by step" nothing does. Every step has Run, which does it through
// the test API instead; the clock, the answers of external systems and
// meanwhile are always the system's. The then checks run by themselves.
//
// A step done by hand is reached when the command of its method, by its
// actor, comes through a place in the test's tenant: the test mode server
// keeps them (GET /_test/{tenant}/commands). A create command takes the
// identifier the test chose (POST /_test/{tenant}/targets), so the later
// steps about the entity find it.
package manual

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
	"github.com/reasonr-lang/reasonr-engine/internal/testwatch"
)

// Modes of a run: the system runs the given steps, or nothing runs by itself.
const (
	ModeGiven = "given"
	ModeSteps = "steps"
)

// Engine is the --driver manual driver of reasonrd test (kind.TestDriver).
type Engine struct {
	addr    string
	mode    string
	notes   string
	lessons bool
	// exam: the lessons without their hints, each in examTime; the
	// questions publish with examMark percent to pass.
	exam     bool
	examTime time.Duration
	examMark int
	// phone: the deep link scheme of the apps for phones: the checklist
	// gives the lesson's link for the phone (compiler plan 0045, T5).
	phone     string
	listening string // the checklist's address
	// training: the product's Training module the lessons are reported to.
	trainingURL, trainingAuth, trainee, traineeName, team string
	training                                              *training
	out                                                   io.Writer
	done                                                  []noted // the tests the tester finished, for --notes

	mu    sync.Mutex
	board *board
	srv   *http.Server
}

var _ kind.TestDriver = (*Engine)(nil)

// New returns the driver; the checklist's address is printed to stderr.
func New() *Engine { return NewTo(os.Stderr) }

// NewTo is New that writes the checklist's address to out, as a run the
// tools server for agents starts does (reasonrd mcp --dev).
func NewTo(out io.Writer) *Engine { return &Engine{out: out} }

func (e *Engine) Name() string { return "manual" }

func (e *Engine) Flags(fl *flag.FlagSet) {
	fl.StringVar(&e.addr, "checklist", "127.0.0.1:7357", "--driver manual: the address of the checklist page")
	fl.StringVar(&e.notes, "notes", "", "--driver manual: write the run's report with the tester's verdicts and comments to this Markdown file, after each test")
	fl.StringVar(&e.mode, "mode", ModeGiven, "--driver manual: given — the system runs the given steps; steps — nothing runs by itself")
	fl.StringVar(&e.trainingURL, "training", "", "--driver manual --lessons: the product's engine whose Training module (reasonr-training) records each lesson's verdict as an attempt")
	fl.StringVar(&e.trainingAuth, "training-auth", "", "--training: the Authorization header of the role trainer (default Test role=trainer: a test engine)")
	fl.StringVar(&e.trainee, "trainee", "", "--training: the trainee's id, the product's person taking the lessons")
	fl.StringVar(&e.traineeName, "trainee-name", "", "--training: the trainee's name")
	fl.StringVar(&e.team, "team", "", "--training: the trainee's team (their base, their role)")
	fl.BoolVar(&e.lessons, "lessons", false, "--driver manual: the lessons only (tests marked @lesson), by their courses, each step with its hint: a trainee takes them in the apps (compiler plan 0045)")
	fl.BoolVar(&e.exam, "exam", false, "--driver manual --lessons: the courses' exam: the lessons without their hints, each in --exam-time, recorded as exam attempts; with --training the courses' questions (reasonr training questions) are published to the exam")
	fl.DurationVar(&e.examTime, "exam-time", 15*time.Minute, "--exam: a lesson's time")
	fl.StringVar(&e.phone, "phone", "", "--driver manual --lessons: the deep link scheme of the app for phones (scheme of its app.json): the checklist gives the link that opens the lessons in it, the panel over the app")
	fl.IntVar(&e.examMark, "exam-mark", 80, "--exam --training: the share of right answers that passes the questions, in percent")
}

// journal is the test API client of a run with the server's journal of
// the commands people sent (testrun.HTTPDriver).
type journal interface {
	kind.TestAPI
	Tenant() string
	Commands(ctx context.Context, from int, wait time.Duration) ([]testwatch.Entry, error)
	Expect(ctx context.Context, a *reasonr.Arena, t reasonr.TypeRef, command, actor string, id reasonr.Value) error
	Actor(a *reasonr.Arena, c reasonr.Caller) string
	ArgsJSON(a *reasonr.Arena, params []reasonr.FieldInfo, args reasonr.Record) ([]byte, error)
}

func (e *Engine) Model(ctx context.Context, m *reasonr.Model, model, url string, api kind.TestAPIFactory) (kind.TestRuns, error) {
	if e.mode != ModeGiven && e.mode != ModeSteps {
		return kind.TestRuns{}, fmt.Errorf("--mode: %q is neither given nor steps", e.mode)
	}
	if err := e.start(); err != nil {
		return kind.TestRuns{}, err
	}
	if e.exam && !e.lessons {
		return kind.TestRuns{}, fmt.Errorf("--exam: an exam is of lessons: add --lessons")
	}
	if e.trainingURL != "" && e.training == nil {
		if e.trainee == "" || e.traineeName == "" {
			return kind.TestRuns{}, fmt.Errorf("--training: --trainee and --trainee-name name the trainee")
		}
		e.training = newTraining(e.trainingURL, e.trainingAuth, e.trainee, e.traineeName, e.team)
		e.training.mark = e.examMark
	}
	e.board.setModel(model, url)
	if e.phone != "" {
		e.board.phoneLink(e.phone, "http://localhost:"+portOf(e.listening), "http://localhost:"+portOf(url))
	}
	open := func(ctx context.Context) (journal, error) {
		h, err := api(ctx)
		if err != nil {
			return nil, err
		}
		j, ok := h.(journal)
		if !ok {
			_ = h.Close(ctx)
			return nil, errors.New("the test API client keeps no journal")
		}
		return j, nil
	}
	return kind.TestRuns{New: func(ctx context.Context, _ int) (reasonr.Driver, func(), error) {
		h, err := open(ctx)
		if err != nil {
			return nil, nil, err
		}
		r := &run{e: e, b: e.board, m: m, s: m.Schema(), url: strings.TrimRight(url, "/"), h: h, open: open}
		return r, func() { _ = h.Close(context.WithoutCancel(ctx)) }, nil
	}, Pick: e.board.pick}, nil
}

// start serves the checklist once.
func (e *Engine) start() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.srv != nil {
		return nil
	}
	ln, err := net.Listen("tcp", e.addr)
	if err != nil {
		return fmt.Errorf("the checklist: %w", err)
	}
	e.board = newBoard(e.mode)
	e.board.lessons = e.lessons
	e.board.exam = e.exam
	e.board.st.Exam = e.exam
	e.board.st.Limit = int(e.examTime.Seconds())
	e.listening = ln.Addr().String()
	e.srv = &http.Server{Handler: e.board.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = e.srv.Serve(ln) }()
	fmt.Fprintf(e.out, "the checklist: http://%s/_manual/\n", ln.Addr())
	return nil
}

func (e *Engine) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.srv != nil {
		_ = e.srv.Close()
		e.srv = nil
	}
}

// run is the driver of one test run (reasonr.Driver and testrun.ManualRun).
type run struct {
	e    *Engine
	b    *board
	m    *reasonr.Model
	s    *reasonr.Schema
	url  string
	h    journal
	open func(ctx context.Context) (journal, error)

	section reasonr.Section
	k       int       // the step number
	seen    int       // the journal's entries read
	began   time.Time // when the test began: an exam's lesson is against the clock
	name    string    // the test's
}

var (
	_ reasonr.Driver        = (*run)(nil)
	_ reasonr.FeatureDriver = (*run)(nil)
	_ reasonr.ClockDriver   = (*run)(nil)
	_ reasonr.SectionDriver = (*run)(nil)
	_ reasonr.HoldDriver    = (*run)(nil)
	_ testrun.ManualRun     = (*run)(nil)
)

// Begin shows the test's steps — from a run through the test API in a
// tenant of its own — and waits for the tester to start or skip it.
func (r *run) Begin(ctx context.Context, name string) (bool, error) {
	r.name = name
	steps, says, err := r.preview(ctx, name)
	if err != nil {
		return false, err
	}
	skip, err := r.b.begin(ctx, name, steps, says)
	r.began = time.Now()
	if r.e.exam {
		r.b.clock(r.began)
	}
	if skip {
		r.e.wrote(r.b.model(), name, false, nil, &testrun.Manual{Skipped: true})
	}
	return skip, err
}

// preview runs the test through the test API, recording its steps.
func (r *run) preview(ctx context.Context, name string) ([]*step, []string, error) {
	h, err := r.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = h.Close(context.WithoutCancel(ctx)) }()
	rec := &recorder{r: &run{b: r.b, m: r.m, s: r.s, url: r.url, h: h, name: name}}
	res, err := r.m.RunScenario(ctx, name, rec, reasonr.TestOptions{})
	if err != nil {
		return nil, nil, err
	}
	var says []string
	for i := range res.Failures {
		says = append(says, testrun.Message(&res.Failures[i]))
	}
	return rec.steps, says, nil
}

// End shows the failures and waits for the tester's verdict and note.
func (r *run) End(ctx context.Context, failures []string) (bool, *testrun.Manual, error) {
	failed, note, err := r.b.end(ctx, failures)
	if err != nil {
		return false, nil, err
	}
	// An exam's lesson done after its time is not passed.
	if r.e.exam && time.Since(r.began) > r.e.examTime {
		failures = append(failures, fmt.Sprintf("the time ran out: %s for the lesson", short(r.e.examTime)))
		failed = true
	}
	out := &testrun.Manual{Note: note, Steps: r.b.report()}
	r.e.wrote(r.b.model(), r.b.current(), failed, failures, out)
	if t := r.e.training; t != nil {
		if lesson, course := r.b.lesson(r.name); lesson != "" {
			mistakes := r.b.mistakes()
			err := t.join(ctx, r.m.Courses(), r.e.questions(r.m))
			if err == nil {
				err = t.record(ctx, course, lesson, r.e.exam, !failed && len(failures) == 0, mistakes)
			}
			if err != nil {
				fmt.Fprintf(r.e.out, "the lesson's attempt is not recorded: %v\n", err)
			}
		}
	}
	return failed, out, nil
}

func (r *run) Section(s reasonr.Section) { r.section = s }

func (r *run) EnableFeature(ctx context.Context, name string) error {
	return r.h.EnableFeature(ctx, name)
}

func (r *run) Now() time.Time { return r.h.Now() }

func (r *run) NewID(ctx context.Context, a *reasonr.Arena, t reasonr.TypeRef) (reasonr.Value, error) {
	return r.h.NewID(ctx, a, t)
}

// next is the board's step k for a call: the previewed one, or a new one
// when the run went another way.
// hint is a lesson's text for the step whose call ctx is: the ## above
// its line (compiler plan 0045).
func (r *run) hint(ctx context.Context) string {
	at, ok := reasonr.StepOf(ctx)
	if !ok {
		return ""
	}
	return r.b.hint(r.name, at.Line)
}

// said is the step in words for the step whose call ctx is: the scenario
// renderer's (compiler plan 0057, T4).
func (r *run) said(ctx context.Context) string {
	at, ok := reasonr.StepOf(ctx)
	if !ok || r.m == nil {
		return ""
	}
	return r.m.Words(r.name)[at.Line]
}

func (r *run) next(v *step) *step {
	r.k++
	return r.b.reach(r.k, v)
}

// Query runs a then check (or a given query) by itself.
func (r *run) Query(ctx context.Context, call reasonr.QueryCall) (*reasonr.Step, error) {
	q := r.queryStep(call)
	q.Said = r.said(ctx)
	v := r.next(q)
	st, err := r.h.Query(ctx, call)
	r.b.done(v.N, "system", "", "")
	return st, err
}

// Advance moves the test's clock: always the system's.
func (r *run) Advance(ctx context.Context, d time.Duration) (*reasonr.Step, error) {
	v := r.next(&step{Section: r.section.String(), Kind: "clock", Method: "clock(+" + short(d) + ")", System: true})
	st, err := r.h.Advance(ctx, d)
	r.b.done(v.N, "system", "", "")
	return st, err
}

// Hold runs a when command with meanwhile: the system's.
func (r *run) Hold(ctx context.Context, call reasonr.CommandCall) (reasonr.Held, error) {
	hd, ok := r.h.(reasonr.HoldDriver)
	if !ok {
		return nil, errors.New("the test API client does not hold commands")
	}
	v := r.next(r.commandStep(call, true))
	held, err := hd.Hold(ctx, call)
	r.b.done(v.N, "system", "", "")
	return held, err
}

// Command waits for a person to do the step in an app, unless the system
// does it: a step only the system can do, a given step in the mode
// "everything up to when", or one the tester pressed Run on.
func (r *run) Command(ctx context.Context, call reasonr.CommandCall) (*reasonr.Step, error) {
	ti := r.s.Type(call.Entity)
	mi := &ti.Methods[call.Command]
	c := r.commandStep(call, r.system(call))
	c.Said = r.said(ctx)
	v := r.next(c)
	bySystem := func() (*reasonr.Step, error) {
		st, err := r.h.Command(ctx, call)
		r.b.done(v.N, "system", "", "")
		return st, err
	}
	if v.System || r.section == reasonr.Given && r.b.mode() == ModeGiven {
		return bySystem()
	}
	actor := r.h.Actor(call.Arena, call.Caller)
	var want []byte
	if mi.Create && call.ID.Kind == reasonr.KindID {
		if err := r.h.Expect(ctx, call.Arena, call.Entity, mi.Name, actor, call.ID); err != nil {
			return nil, err
		}
	} else if call.ID.Kind == reasonr.KindID {
		want, _ = r.h.AppendJSON(nil, call.Arena, reasonr.Type{Kind: reasonr.KindID, Ref: call.Entity}, call.ID)
	}
	args, _ := r.h.ArgsJSON(call.Arena, mi.Params, call.Args)
	runs, modes := r.b.waiting(v.N)
	pctx, stop := context.WithCancel(ctx)
	defer stop()
	got := make(chan []testwatch.Entry)
	failed := make(chan error, 1)
	go func(from int) {
		for pctx.Err() == nil {
			es, err := r.h.Commands(pctx, from, 25*time.Second)
			if err != nil {
				if pctx.Err() == nil {
					failed <- err
				}
				return
			}
			if len(es) == 0 {
				continue
			}
			from = es[len(es)-1].Seq + 1
			select {
			case got <- es:
			case <-pctx.Done():
				return
			}
		}
	}(r.seen)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-failed:
			return nil, err
		case <-runs:
			stop()
			return bySystem()
		case m := <-modes:
			if m == ModeGiven && r.section == reasonr.Given {
				stop()
				return bySystem()
			}
		case es := <-got:
			for _, e := range es {
				r.seen = e.Seq + 1
				if e.Type != ti.Name || e.Command != mi.Name || e.Actor != actor || want != nil && string(e.ID) != string(want) {
					r.b.other(v.N, e)
					continue
				}
				st := r.h.NewStep()
				if err := r.h.Response(st, e.Status, e.Response, call.Caller, call.Arena); err != nil {
					return nil, err
				}
				if len(st.Errors) > 0 && v.Previewed && len(v.Expected) == 0 {
					// The test has the step succeed: a rejected attempt is not
					// the step, the person tries again (and a create takes the
					// test's identifier again).
					r.b.rejected(v.N, errorsText(e.Response))
					if mi.Create && call.ID.Kind == reasonr.KindID {
						if err := r.h.Expect(ctx, call.Arena, call.Entity, mi.Name, actor, call.ID); err != nil {
							return nil, err
						}
					}
					continue
				}
				stop()
				if err := r.h.Captured(ctx, st); err != nil {
					return nil, err
				}
				warn := differs(args, e.Args)
				place := e.App + "." + e.Screen + ":" + ti.Name + "." + mi.Name
				r.b.done(v.N, "person", place, warn)
				return st, nil
			}
		}
	}
}

// system reports whether only the system does a command: an external
// system's answer or a fake's setup.
func (r *run) system(call reasonr.CommandCall) bool {
	if ti := r.s.Type(call.Entity); ti != nil && ti.Kind == reasonr.TypeExternal {
		return true
	}
	if call.Caller.Subject.Kind == reasonr.KindID || len(call.Caller.Roles) == 0 {
		return false
	}
	for _, role := range call.Caller.Roles {
		external := false
		for i := range r.s.Types {
			if t := &r.s.Types[i]; t.Kind == reasonr.TypeExternal && t.Role == role {
				external = true
			}
		}
		if !external {
			return false
		}
	}
	return true
}

// commandStep describes a command step: who does it, in which apps, with
// which values, and the link that opens the app as its actor.
func (r *run) commandStep(call reasonr.CommandCall, system bool) *step {
	ti := r.s.Type(call.Entity)
	mi := &ti.Methods[call.Command]
	v := &step{Section: r.section.String(), Kind: "command", Method: ti.Name + "." + mi.Name, Title: mi.Title, System: system}
	if args, err := r.h.ArgsJSON(call.Arena, mi.Params, call.Args); err == nil {
		v.Args = string(args)
	}
	if call.ID.Kind == reasonr.KindID {
		if b, err := r.h.AppendJSON(nil, call.Arena, reasonr.Type{Kind: reasonr.KindID, Ref: call.Entity}, call.ID); err == nil {
			v.Target = strings.Trim(string(b), `"`)
		}
	}
	r.who(v, call.Arena, call.Caller)
	if !system {
		v.Places = r.places(ti.Name, mi.Name, call.Caller)
	}
	return v
}

func (r *run) queryStep(call reasonr.QueryCall) *step {
	ti := r.s.Type(call.Type)
	mi := &ti.Methods[call.Query]
	v := &step{Section: r.section.String(), Kind: "query", Method: ti.Name + "." + mi.Name, System: true}
	if args, err := r.h.ArgsJSON(call.Arena, mi.Params, call.Args); err == nil {
		v.Args = string(args)
	}
	r.who(v, call.Arena, call.Caller)
	return v
}

// who names the step's caller and its test session.
func (r *run) who(v *step, a *reasonr.Arena, c reasonr.Caller) {
	v.Actor = r.h.Actor(a, c)
	v.Who = v.Actor
	if v.Who == "" {
		v.Who = "role " + strings.Join(c.Roles, ", ")
	}
	v.Auth, _ = r.h.Auth(a, c)
}

// places are the apps' places that call a method and that the caller may
// enter: where the tester does the step.
func (r *run) places(typ, method string, c reasonr.Caller) []place {
	ui := r.m.UI()
	if ui == nil {
		return nil
	}
	var actor string
	if c.Subject.Kind == reasonr.KindID {
		actor = r.s.Type(c.Subject.Type).Name
	}
	var out []place
	for _, app := range ui.Apps {
		in := false
		for _, a := range app.Actors {
			in = in || a == actor
		}
		for _, role := range app.Roles {
			for _, cr := range c.Roles {
				in = in || role == cr
			}
		}
		if !in {
			continue
		}
		for _, p := range app.Places {
			if p.Type == typ && p.Method == method {
				open := r.url + "/ui/" + url.PathEscape(app.Name) + "/"
				if sc := ui.Screen(p.Screen); sc != nil && len(sc.Params) == 0 {
					open += url.PathEscape(sc.Name) // the step's screen; one with parameters is reached in the app
				}
				out = append(out, place{App: app.Name, Screen: p.Screen, Name: p.Name, Node: p.Node, Open: open})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Screen != "" && out[j].Screen == "" })
	if len(out) > 4 {
		out = out[:4]
	}
	return out
}

// differs says how the values a person entered differ from the test's:
// "" — the same for every argument the test gives.
func differs(want, got json.RawMessage) string {
	var w, g map[string]any
	if json.Unmarshal(want, &w) != nil || json.Unmarshal(got, &g) != nil {
		return ""
	}
	var names []string
	for k, v := range w {
		if !reflect.DeepEqual(v, g[k]) {
			names = append(names, k)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	return "done with other values: " + strings.Join(names, ", ")
}

// recorder is the driver of a test's preview: it runs each step through
// the test API and records it for the checklist.
type recorder struct {
	r     *run
	steps []*step
}

var (
	_ reasonr.Driver        = (*recorder)(nil)
	_ reasonr.FeatureDriver = (*recorder)(nil)
	_ reasonr.ClockDriver   = (*recorder)(nil)
	_ reasonr.SectionDriver = (*recorder)(nil)
	_ reasonr.HoldDriver    = (*recorder)(nil)
)

func (c *recorder) add(v *step) {
	// The preview's tenant goes with it: a step's session is the run's,
	// given when the run reaches the step.
	v.Auth = ""
	v.N = len(c.steps) + 1
	v.Status = "todo"
	c.steps = append(c.steps, v)
}

func (c *recorder) Section(s reasonr.Section) { c.r.section = s }

func (c *recorder) EnableFeature(ctx context.Context, name string) error {
	return c.r.h.EnableFeature(ctx, name)
}

func (c *recorder) Now() time.Time { return c.r.h.Now() }

func (c *recorder) NewID(ctx context.Context, a *reasonr.Arena, t reasonr.TypeRef) (reasonr.Value, error) {
	return c.r.h.NewID(ctx, a, t)
}

func (c *recorder) Command(ctx context.Context, call reasonr.CommandCall) (*reasonr.Step, error) {
	v := c.r.commandStep(call, c.r.system(call))
	v.Hint, v.Said = c.r.hint(ctx), c.r.said(ctx)
	c.add(v)
	st, err := c.r.h.Command(ctx, call)
	v.Previewed = true
	if err == nil {
		for _, e := range st.Errors {
			v.Expected = append(v.Expected, e.Name)
		}
	}
	return st, err
}

func (c *recorder) Query(ctx context.Context, call reasonr.QueryCall) (*reasonr.Step, error) {
	v := c.r.queryStep(call)
	v.Hint, v.Said = c.r.hint(ctx), c.r.said(ctx)
	c.add(v)
	return c.r.h.Query(ctx, call)
}

func (c *recorder) Advance(ctx context.Context, d time.Duration) (*reasonr.Step, error) {
	c.add(&step{Section: c.r.section.String(), Kind: "clock", Method: "clock(+" + short(d) + ")", System: true})
	return c.r.h.Advance(ctx, d)
}

func (c *recorder) Hold(ctx context.Context, call reasonr.CommandCall) (reasonr.Held, error) {
	hd, ok := c.r.h.(reasonr.HoldDriver)
	if !ok {
		return nil, errors.New("the test API client does not hold commands")
	}
	c.add(c.r.commandStep(call, true))
	return hd.Hold(ctx, call)
}

// short is a duration as a test writes it: 5m, 1h30m, 90s.
func short(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// errorsText is the errors of a command's answer as a person reads them:
// noRates(vehicleClass: "").
func errorsText(response []byte) string {
	var answer struct {
		Errors []struct {
			Name string                     `json:"name"`
			Args map[string]json.RawMessage `json:"args"`
		} `json:"errors"`
	}
	_ = json.Unmarshal(response, &answer)
	var out []string
	for _, e := range answer.Errors {
		var args []string
		for k, v := range e.Args {
			args = append(args, k+": "+string(v))
		}
		sort.Strings(args)
		out = append(out, e.Name+"("+strings.Join(args, ", ")+")")
	}
	if len(out) == 0 {
		return "an error"
	}
	return strings.Join(out, ", ")
}

// questions are the courses' exam questions (--exam): for each course, the
// questions the model makes about the bounded contexts of its lessons'
// files; none without --exam.
func (e *Engine) questions(m *reasonr.Model) map[string][]reasonr.Question {
	if !e.exam {
		return nil
	}
	files := map[string]string{}
	for _, sc := range m.Scenarios() {
		if sc.Lesson != "" {
			files[sc.Lesson] = sc.File
		}
	}
	out := map[string][]reasonr.Question{}
	for _, c := range m.Courses() {
		var contexts []string
		for _, l := range c.Lessons {
			if ctx := contextOf(files[l]); ctx != "" && !slices.Contains(contexts, ctx) {
				contexts = append(contexts, ctx)
			}
		}
		if len(contexts) > 0 {
			out[c.Name] = m.Questions(contexts...)
		}
	}
	return out
}

// contextOf is the bounded context of a model's file: contexts/<Context>/….
func contextOf(file string) string {
	parts := strings.Split(filepath.ToSlash(file), "/")
	for i, p := range parts {
		if p == "contexts" && i+1 < len(parts)-1 {
			return parts[i+1]
		}
	}
	return ""
}

// portOf is an address's port.
func portOf(addr string) string {
	addr = strings.TrimRight(addr, "/")
	return addr[strings.LastIndex(addr, ":")+1:]
}
