package manual

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
	"github.com/reasonr-lang/reasonr-engine/internal/testwatch"
)

//go:embed checklist.html
var checklist []byte

// step is a step of the current test as the checklist shows it.
type step struct {
	N       int    `json:"n"`
	Section string `json:"section"`
	Kind    string `json:"kind"`   // command, query, clock
	Method  string `json:"method"` // Booking.Ride.Request, clock(+5m)
	Title   string `json:"title,omitempty"`
	Target  string `json:"target,omitempty"`
	Args    string `json:"args,omitempty"`
	// Actor is the caller as Type:id; Who names it; Auth is its test
	// session, with which the app opens as the caller.
	Actor  string  `json:"actor,omitempty"`
	Who    string  `json:"who,omitempty"`
	Auth   string  `json:"auth,omitempty"`
	Places []place `json:"places,omitempty"`
	// System: only the system does the step.
	System bool `json:"system,omitempty"`
	// Status is todo, waiting or done; By is person or system.
	Status  string   `json:"status"`
	By      string   `json:"by,omitempty"`
	Place   string   `json:"place,omitempty"`
	Warning string   `json:"warning,omitempty"`
	Others  []string `json:"others,omitempty"` // what the person did meanwhile
	// Comment is the tester's comment on the step, for the report.
	Comment string `json:"comment,omitempty"`
	// Expected are the errors the step answers with in the test (from the
	// preview); Previewed — the step comes from the preview, so Expected is
	// known. Rejected are a person's attempts the step's command rejected
	// where the test has it succeed: they do not do the step.
	Expected  []string `json:"expected,omitempty"`
	Previewed bool     `json:"-"`
	Rejected  []string `json:"rejected,omitempty"`
	// Hint is a lesson's text for the step: its ## (compiler plan 0045).
	Hint string `json:"hint,omitempty"`
	// Said is the step in words, as reasonr scenarios says it (compiler
	// plan 0057, T4): "When the dispatcher assigns a car to the ride".
	Said string `json:"said,omitempty"`
}

// place is where a person does a step: an app's screen and the place.
type place struct {
	App    string `json:"app"`
	Screen string `json:"screen,omitempty"`
	Name   string `json:"name"`
	Node   int    `json:"node"`
	Open   string `json:"open"` // the app's address
}

// test is a test of the run in the list.
type test struct {
	Name  string `json:"name"`
	Model string `json:"model"`
	File  string `json:"file,omitempty"`
	Line  int    `json:"line,omitempty"`
	// Lesson and Course: a lesson's title and its course.
	Lesson string `json:"lesson,omitempty"`
	Course string `json:"course,omitempty"`
	Status string `json:"status"` // pending, waiting, running, verdict, passed, failed, skipped
}

// state is what the checklist shows.
type state struct {
	Version int    `json:"version"`
	Mode    string `json:"mode"`
	// Lessons: a trainee's run, the lessons only (--lessons).
	Lessons bool `json:"lessons,omitempty"`
	// Exam: the lessons without their hints, each against the clock
	// (--exam); Limit is a lesson's time in seconds, Since when the
	// current one started (Unix seconds).
	Exam bool `json:"exam,omitempty"`
	// Phone opens the lessons in the app for phones (--phone): the
	// emulator reaches the machine's checklist and engine at localhost
	// (adb reverse of both ports).
	Phone string `json:"phone,omitempty"`
	Limit int    `json:"limit,omitempty"`
	Since int64  `json:"since,omitempty"`
	Model string `json:"model"`
	URL   string `json:"url"`
	Tests []test `json:"tests"`
	// The current test: its steps, the failures of its preview and of its
	// run, the phase (pick — the tester chooses a test; start, running,
	// verdict, done).
	Current  string   `json:"current,omitempty"`
	Phase    string   `json:"phase,omitempty"`
	Steps    []*step  `json:"steps"`
	Preview  []string `json:"preview,omitempty"`
	Failures []string `json:"failures,omitempty"`
	Waiting  int      `json:"waiting,omitempty"` // the step a person is to do
}

// board is the checklist's state and the tester's actions.
type board struct {
	mu sync.Mutex
	st state

	lessons bool                      // --lessons: the lessons only
	exam    bool                      // --exam: no hints, against the clock
	hints   map[string]map[int]string // the lessons' hints by test and line

	picks   chan string // the test the tester chose; "" — the run is over
	leave   chan struct{}
	next    string      // the test chosen while another one waited for its start
	over    bool        // the tester ended the run while a test waited for its start
	start   chan string // the mode a test starts in
	skip    chan struct{}
	run     chan int
	modes   chan string
	verdict chan verdict
}

type verdict struct {
	failed bool
	note   string
}

func newBoard(mode string) *board {
	return &board{st: state{Mode: mode, Steps: []*step{}, Tests: []test{}},
		picks: make(chan string), leave: make(chan struct{}), start: make(chan string), skip: make(chan struct{}), run: make(chan int, 1), modes: make(chan string, 1),
		verdict: make(chan verdict)}
}

func (b *board) changed() { b.st.Version++ }

func (b *board) mode() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.st.Mode
}

// setModel is the model the run goes through now; its tests join the list
// when the tester picks from them.
func (b *board) setModel(model, url string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.st.Model, b.st.URL = model, url
	b.changed()
}

// pick lists the model's tests and waits for the tester to choose one:
// its index, -1 — the run of the model is over.
func (b *board) pick(ctx context.Context, tests []kind.TestEntry) (int, error) {
	b.mu.Lock()
	known := map[string]string{}
	var list []test
	for _, t := range b.st.Tests {
		if t.Model == b.st.Model {
			known[t.Name] = t.Status
		} else {
			list = append(list, t)
		}
	}
	index := map[string]int{}
	b.st.Lessons = b.lessons
	if b.hints == nil {
		b.hints = map[string]map[int]string{}
	}
	for i, t := range tests {
		if b.lessons && t.Lesson == "" {
			continue // a trainee sees the lessons only
		}
		index[t.Name] = i
		b.hints[t.Name] = t.Hints
		list = append(list, test{Name: t.Name, Model: b.st.Model, File: t.File, Line: t.Line, Lesson: t.Lesson, Course: t.Course, Status: cmp.Or(known[t.Name], "pending")})
	}
	b.st.Tests = list
	b.st.Current, b.st.Phase, b.st.Steps, b.st.Preview, b.st.Failures, b.st.Waiting = "", "pick", []*step{}, nil, nil, 0
	next, over := b.next, b.over
	b.next, b.over = "", false
	b.changed()
	b.mu.Unlock()
	for {
		if over {
			return -1, nil
		}
		if i, ok := index[next]; ok {
			// The test's steps come from its preview run first.
			b.mu.Lock()
			b.st.Current, b.st.Phase = next, "loading"
			b.changed()
			b.mu.Unlock()
			return i, nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case next = <-b.picks:
			over = next == ""
		}
	}
}

func (b *board) setTest(name, status string) {
	for i := range b.st.Tests {
		if t := &b.st.Tests[i]; t.Name == name && t.Model == b.st.Model {
			t.Status = status
			return
		}
	}
	b.st.Tests = append(b.st.Tests, test{Name: name, Model: b.st.Model, Status: status})
}

// begin shows a test and waits for the tester to start or skip it.
func (b *board) begin(ctx context.Context, name string, steps []*step, preview []string) (bool, error) {
	b.mu.Lock()
	b.st.Current, b.st.Phase, b.st.Steps, b.st.Preview, b.st.Failures, b.st.Waiting = name, "start", steps, preview, nil, 0
	if b.st.Steps == nil {
		b.st.Steps = []*step{}
	}
	was := b.status(name)
	b.setTest(name, "waiting")
	b.changed()
	b.mu.Unlock()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-b.leave:
		b.mu.Lock()
		b.setTest(name, was)
		b.changed()
		b.mu.Unlock()
		return false, testrun.ErrLeft
	case <-b.skip:
		b.mu.Lock()
		b.setTest(name, "skipped")
		b.st.Phase = "done"
		b.changed()
		b.mu.Unlock()
		return true, nil
	case m := <-b.start:
		b.mu.Lock()
		if m == ModeGiven || m == ModeSteps {
			b.st.Mode = m
		}
		b.st.Phase = "running"
		b.setTest(name, "running")
		b.changed()
		b.mu.Unlock()
		return false, nil
	}
}

// status is the test's status in the list of the current model.
func (b *board) status(name string) string {
	for _, t := range b.st.Tests {
		if t.Name == name && t.Model == b.st.Model {
			return t.Status
		}
	}
	return "pending"
}

// reach marks step k as the current one: the previewed step, or v when the
// run went another way.
// mistakes are the trainee's attempts the current test's steps rejected.
func (b *board) mistakes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, s := range b.st.Steps {
		n += len(s.Rejected)
	}
	return n
}

// lesson is a test's lesson title and course, if it is a lesson.
func (b *board) lesson(name string) (string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, t := range b.st.Tests {
		if t.Name == name && t.Model == b.st.Model {
			return t.Lesson, t.Course
		}
	}
	return "", ""
}

// hint is the lesson's text at a line of the test; an exam has none.
func (b *board) hint(name string, line int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.exam {
		return ""
	}
	return b.hints[name][line]
}

// phoneLink is the deep link that opens the lessons on the phone.
func (b *board) phoneLink(scheme, checklist, engine string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	q := url.Values{"board": {checklist}, "engine": {engine}}
	b.st.Phone = scheme + "://test/lesson?" + q.Encode()
	b.changed()
}

// clock starts the current lesson's time (--exam).
func (b *board) clock(at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.st.Since = at.Unix()
	b.changed()
}

func (b *board) reach(k int, v *step) *step {
	b.mu.Lock()
	defer b.mu.Unlock()
	if k <= len(b.st.Steps) && b.st.Steps[k-1].Method == v.Method {
		cur := b.st.Steps[k-1]
		cur.Auth, cur.Args, cur.Places, cur.Actor, cur.Who, cur.Target = v.Auth, v.Args, v.Places, v.Actor, v.Who, v.Target
		return cur
	}
	v.N, v.Status = k, "todo"
	if k <= len(b.st.Steps) {
		b.st.Steps = append(b.st.Steps[:k-1], v)
	} else {
		b.st.Steps = append(b.st.Steps, v)
	}
	b.changed()
	return v
}

// waiting marks step n as one a person does; Run and a change of mode
// come on the channels.
func (b *board) waiting(n int) (<-chan int, <-chan string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.step(n); s != nil {
		s.Status = "waiting"
	}
	b.st.Waiting = n
	// What was pressed for an earlier step does not do this one.
	select {
	case <-b.run:
	default:
	}
	select {
	case <-b.modes:
	default:
	}
	b.changed()
	return b.run, b.modes
}

func (b *board) step(n int) *step {
	if n < 1 || n > len(b.st.Steps) {
		return nil
	}
	return b.st.Steps[n-1]
}

// done ticks step n.
func (b *board) done(n int, by, place, warning string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.step(n); s != nil {
		s.Status, s.By, s.Place, s.Warning = "done", by, place, warning
	}
	if b.st.Waiting == n {
		b.st.Waiting = 0
	}
	b.changed()
}

// rejected notes a person's attempt at step n that its command rejected.
func (b *board) rejected(n int, why string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.step(n); s != nil {
		s.Rejected = append(s.Rejected, why)
	}
	b.changed()
}

// other notes a command a person did that is not step n's.
func (b *board) other(n int, e testwatch.Entry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.step(n); s != nil {
		who := e.Actor
		if who == "" {
			who = "a role"
		}
		s.Others = append(s.Others, e.Type+"."+e.Command+" by "+who+" at "+e.App+"."+e.Screen)
	}
	b.changed()
}

// end shows the run's failures and waits for the tester's verdict.
func (b *board) end(ctx context.Context, failures []string) (bool, string, error) {
	b.mu.Lock()
	b.st.Phase, b.st.Failures, b.st.Waiting = "verdict", failures, 0
	b.setTest(b.st.Current, "verdict")
	b.changed()
	name := b.st.Current
	b.mu.Unlock()
	select {
	case <-ctx.Done():
		return false, "", ctx.Err()
	case v := <-b.verdict:
		failed := v.failed || len(failures) > 0
		b.mu.Lock()
		b.st.Phase = "done"
		if failed {
			b.setTest(name, "failed")
		} else {
			b.setTest(name, "passed")
		}
		b.changed()
		b.mu.Unlock()
		return v.failed, v.note, nil
	}
}

// handler serves the checklist page, its state and the tester's actions.
//
//	GET  /_manual/           the page
//	GET  /_manual/state      the state (JSON)
//	POST /_manual/pick       {"test": "…"}: the next test, also instead of the one waiting to start
//	POST /_manual/back       back to the list from the test waiting to start
//	POST /_manual/finish     the run is over: tests not picked are not run
//	POST /_manual/start      {"mode": "given" | "steps"}
//	POST /_manual/skip
//	POST /_manual/run        {"step": n}
//	POST /_manual/mode       {"mode": …}
//	POST /_manual/comment    {"step": n, "note": "…"}
//	POST /_manual/verdict    {"failed": bool, "note": "…"}
func (b *board) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_manual/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(checklist)
	})
	mux.HandleFunc("GET /_manual/state", func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		data, err := json.Marshal(b.st)
		b.mu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
	})
	// action decodes the tester's request for do.
	type request struct {
		Test   string `json:"test"`
		Mode   string `json:"mode"`
		Step   int    `json:"step"`
		Failed bool   `json:"failed"`
		Note   string `json:"note"`
	}
	action := func(do func(w http.ResponseWriter, body request) bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var body request
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)
			if do(w, body) {
				w.WriteHeader(http.StatusNoContent)
			}
		}
	}
	// offer hands an action to the run if it waits for one.
	offer := func(w http.ResponseWriter, send func() bool) bool {
		if !send() {
			http.Error(w, "the run does not wait for this now", http.StatusConflict)
			return false
		}
		return true
	}
	// choose hands the run the test the tester picked, or the end of the run
	// (over), or neither — back to the list: to the list, or instead of the
	// test waiting for its start.
	choose := func(w http.ResponseWriter, name string, over bool) bool {
		b.mu.Lock()
		phase := b.st.Phase
		if phase == "start" {
			b.next, b.over = name, over
		}
		b.mu.Unlock()
		return offer(w, func() bool {
			switch phase {
			case "pick":
				if name == "" && !over {
					return false // already at the list
				}
				select {
				case b.picks <- name:
					return true
				default:
				}
			case "start":
				select {
				case b.leave <- struct{}{}:
					return true
				default:
					b.mu.Lock()
					b.next, b.over = "", false
					b.mu.Unlock()
				}
			}
			return false
		})
	}
	mux.HandleFunc("POST /_manual/pick", action(func(w http.ResponseWriter, body request) bool {
		if body.Test == "" {
			http.Error(w, "no test", http.StatusBadRequest)
			return false
		}
		b.mu.Lock()
		found := false
		for _, t := range b.st.Tests {
			found = found || t.Name == body.Test && t.Model == b.st.Model
		}
		b.mu.Unlock()
		if !found {
			http.Error(w, "no such test in the model", http.StatusNotFound)
			return false
		}
		return choose(w, body.Test, false)
	}))
	mux.HandleFunc("POST /_manual/back", action(func(w http.ResponseWriter, body request) bool {
		return choose(w, "", false)
	}))
	mux.HandleFunc("POST /_manual/finish", action(func(w http.ResponseWriter, body request) bool {
		return choose(w, "", true)
	}))
	mux.HandleFunc("POST /_manual/start", action(func(w http.ResponseWriter, body request) bool {
		m := body.Mode
		return offer(w, func() bool {
			select {
			case b.start <- m:
				return true
			default:
				return false
			}
		})
	}))
	mux.HandleFunc("POST /_manual/skip", action(func(w http.ResponseWriter, body request) bool {
		return offer(w, func() bool {
			select {
			case b.skip <- struct{}{}:
				return true
			default:
				return false
			}
		})
	}))
	mux.HandleFunc("POST /_manual/run", action(func(w http.ResponseWriter, body request) bool {
		n := body.Step
		b.mu.Lock()
		ok := n > 0 && n == b.st.Waiting
		b.mu.Unlock()
		return offer(w, func() bool {
			if !ok {
				return false
			}
			select {
			case b.run <- n:
			default:
			}
			return true
		})
	}))
	mux.HandleFunc("POST /_manual/mode", action(func(w http.ResponseWriter, body request) bool {
		m := body.Mode
		if m != ModeGiven && m != ModeSteps {
			http.Error(w, "the mode is given or steps", http.StatusBadRequest)
			return false
		}
		b.mu.Lock()
		b.st.Mode = m
		b.changed()
		b.mu.Unlock()
		select {
		case b.modes <- m:
		default:
		}
		return true
	}))
	mux.HandleFunc("POST /_manual/comment", action(func(w http.ResponseWriter, body request) bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		s := b.step(body.Step)
		if s == nil || b.st.Phase != "running" && b.st.Phase != "verdict" {
			http.Error(w, "no such step of the test now", http.StatusConflict)
			return false
		}
		s.Comment = strings.TrimSpace(body.Note)
		b.changed()
		return true
	}))
	mux.HandleFunc("POST /_manual/verdict", action(func(w http.ResponseWriter, body request) bool {
		v := verdict{failed: body.Failed, note: body.Note}
		return offer(w, func() bool {
			select {
			case b.verdict <- v:
				return true
			default:
				return false
			}
		})
	}))
	return mux
}

// report is the current test's steps for the report: those done, and those
// the tester commented on.
func (b *board) report() []testrun.ManualStep {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []testrun.ManualStep
	for _, s := range b.st.Steps {
		if s.Status != "done" && s.Comment == "" && len(s.Rejected) == 0 {
			continue
		}
		name := s.Method
		if s.Kind == "query" {
			name = "check " + s.Method
		}
		by := s.By
		if s.Status != "done" {
			by = "nobody"
		}
		warning := s.Warning
		if len(s.Rejected) > 0 {
			warning = strings.TrimPrefix(warning+"; "+rejections(s.Rejected), "; ")
		}
		out = append(out, testrun.ManualStep{Section: s.Section, Step: name, By: by, Place: s.Place, Warning: warning, Comment: s.Comment})
	}
	return out
}

// model and current are the run's model and the test it shows.
func (b *board) model() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.st.Model
}

func (b *board) current() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.st.Current
}

// rejections tells a person's rejected attempts: "rejected 3 times: noRates
// (×2), pickupInPast".
func rejections(rs []string) string {
	count := map[string]int{}
	var order []string
	for _, r := range rs {
		if count[r] == 0 {
			order = append(order, r)
		}
		count[r]++
	}
	parts := make([]string, len(order))
	for i, r := range order {
		parts[i] = r
		if count[r] > 1 {
			parts[i] += fmt.Sprintf(" (×%d)", count[r])
		}
	}
	times := "once"
	if len(rs) > 1 {
		times = fmt.Sprintf("%d times", len(rs))
	}
	return "rejected " + times + ": " + strings.Join(parts, ", ")
}
