package manual

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
)

// TestDiffers: only the arguments the test gives count, in any order; a
// value entered otherwise is named.
func TestDiffers(t *testing.T) {
	if w := differs([]byte(`{"a":"x","b":2}`), []byte(`{"b":2,"a":"x","c":null}`)); w != "" {
		t.Errorf("the same values: %q", w)
	}
	if w := differs([]byte(`{"a":"x","b":2}`), []byte(`{"a":"y","b":3}`)); w != "done with other values: a, b" {
		t.Errorf("other values: %q", w)
	}
}

// TestShort: a clock step reads as the test writes it.
func TestShort(t *testing.T) {
	for d, want := range map[time.Duration]string{5 * time.Minute: "5m", 90 * time.Minute: "1h30m", 2 * time.Hour: "2h", 31 * time.Second: "31s"} {
		if got := short(d); got != want {
			t.Errorf("%s: %s", d, got)
		}
	}
}

// TestNotes: the notes count the verdicts, list each test in the table,
// and give a failed test its failed checks and the steps' comments; a
// skipped test has a row only.
func TestNotes(t *testing.T) {
	at := time.Date(2026, 12, 8, 12, 30, 0, 0, time.UTC)
	md := notesText([]noted{
		{model: "base", name: "A | B", m: &testrun.Manual{Note: "fine"}, at: at},
		{model: "base", name: "Fails", failed: true, failures: []string{"no notification x"}, at: at,
			m: &testrun.Manual{Note: "the map is slow", Steps: []testrun.ManualStep{
				{Section: "when", Step: "Ride.Request", By: "person", Place: "Rider.Home:Ride.Request", Warning: "done with other values: note", Comment: "two lines\nof it"}}}},
		{model: "lonestar", name: "Skipped", m: &testrun.Manual{Skipped: true}, at: at},
	})
	for _, want := range []string{"# Manual test run, 2026-12-08 12:30", "1 passed, 1 failed, 1 skipped.",
		"| A \\| B | base | passed | fine |", "| Skipped | lonestar | skipped |  |", "## Fails — failed", "**The tester:** the map is slow",
		"- no notification x", "- when `Ride.Request` — by the person at `Rider.Home:Ride.Request` — done with other values: note",
		"  > two lines\n  > of it"} {
		if !strings.Contains(md, want) {
			t.Errorf("no %q in:\n%s", want, md)
		}
	}
	if strings.Contains(md, "## Skipped") {
		t.Errorf("a skipped test has a section:\n%s", md)
	}
}

// TestLessons: a trainee's board lists the lessons only, by their titles
// and courses, and a step's hint is found by its line; picking a lesson
// gives its index among all the tests.
func TestLessons(t *testing.T) {
	b := newBoard(ModeGiven)
	b.lessons = true
	b.setModel("base", "http://engine.test")
	tests := []kind.TestEntry{
		{Name: "A plain test"},
		{Name: "A dispatcher books a ride", Lesson: "Taking an order by phone", Course: "Dispatcher", Hints: map[int]string{12: "Open Book a ride."}},
	}
	got := make(chan int, 1)
	go func() {
		i, _ := b.pick(context.Background(), tests)
		got <- i
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		phase, list, lessons := b.st.Phase, b.st.Tests, b.st.Lessons
		b.mu.Unlock()
		if phase == "pick" {
			if len(list) != 1 || list[0].Lesson != "Taking an order by phone" || list[0].Course != "Dispatcher" || !lessons {
				t.Fatalf("the list: %+v (lessons %v)", list, lessons)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no list")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if h := b.hint("A dispatcher books a ride", 12); h != "Open Book a ride." {
		t.Errorf("the hint: %q", h)
	}
	b.exam = true
	if h := b.hint("A dispatcher books a ride", 12); h != "" {
		t.Errorf("an exam's hint: %q", h)
	}
	b.exam = false
	b.picks <- "A dispatcher books a ride"
	if i := <-got; i != 1 {
		t.Errorf("the pick: %d", i)
	}
}

// TestTraining: the trainee joins once with the courses published, each
// verdict is an attempt; the role trainer's header goes with each call; a
// command the module rejects is an error.
func TestTraining(t *testing.T) {
	var calls []string
	reject := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, r.Header.Get("Authorization")+" "+r.URL.Path+" "+string(body))
		if reject {
			w.Write([]byte(`{"status":"rejected","errors":[{"name":"noTrainee"}]}`))
			return
		}
		w.Write([]byte(`{"status":"accepted"}`))
	}))
	defer srv.Close()
	tr := newTraining(srv.URL, "", "u1", "Ann Lee", "North")
	ctx := context.Background()
	courses := []reasonr.Course{{Name: "Dispatcher", Role: "dispatcher", Lessons: []string{"Taking an order by phone"}}}
	questions := map[string][]reasonr.Question{"Dispatcher": {{Kind: "access", Text: "Who may “Book a ride”?", Choices: []string{"driver", "admin"}, Answer: 1, From: "Booking.Ride.Book"}}}
	tr.mark = 80
	for i := 0; i < 2; i++ {
		if err := tr.join(ctx, courses, questions); err != nil {
			t.Fatal(err)
		}
	}
	if err := tr.record(ctx, "Dispatcher", "Taking an order by phone", true, true, 1); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`Test role=trainer /api/Training.Trainee/u1/Join {"teamName":"North","traineeName":"Ann Lee"}`,
		`Test role=trainer /api/Training.Course/Dispatcher/Publish {"forRoleName":"dispatcher","titles":["Taking an order by phone"]}`,
		`Test role=trainer /api/Training.Exam/Dispatcher/Publish {"items":[{"answer":1,"choices":["driver","admin"],"from":"Booking.Ride.Book","text":"Who may “Book a ride”?"}],"mark":80}`,
		`Test role=trainer /api/Training.Attempt/Record {"courseName":"Dispatcher","hasPassed":true,"isExam":true,"lessonTitle":"Taking an order by phone","mistakeCount":1,"who":"u1"}`,
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s", strings.Join(calls, "\n"))
	}
	reject = true
	if err := tr.record(ctx, "Dispatcher", "x", false, false, 0); err == nil || !strings.Contains(err.Error(), "noTrainee") {
		t.Errorf("a rejected attempt: %v", err)
	}
}

// TestContextOf: a lesson's bounded context is its file's folder under
// contexts/.
func TestContextOf(t *testing.T) {
	for file, want := range map[string]string{
		"src/contexts/Dispatch/tests/shift.test.rr": "Dispatch",
		"contexts/Booking/booking.test.rr":          "Booking",
		"src/tests/x.test.rr":                       "",
	} {
		if got := contextOf(file); got != want {
			t.Errorf("%s: %q", file, got)
		}
	}
}
