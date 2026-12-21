package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
)

const manualModel = `actor Customer
  id uuid

value Shown
  boxId Box.Id
  name string

aggregate Box
  id uuid
  owner Customer.Id?
  name string

  index byOwner(owner)

  @create
  command(Customer) Add(boxName string)
    if boxName == ""
      noName()
      return
    added(boxName: boxName, by: me)

  command(Customer) Rename(boxName string)
    if ![id]
      notFound()
      return
    renamed(boxName: boxName)

  event added(boxName string, by Customer.Id)
    name = boxName
    owner = by

  event renamed(boxName string)
    name = boxName

  error notFound
  error noName

  query(Customer) Mine(pageReq PageRequest) page<Shown>
    return [Box]
      .where(owner == me)
      .page(pageReq)
      .select(Shown(boxId: id, name: name))

  query(Customer) Details(boxId Box.Id) Shown
    let b = [boxId]
    if b == none
      notFound()
      return
    return Shown(boxId: boxId, name: b.name)

screen Boxes
  Toolbar
    Edit(Box.Add)
  Table(Box.Mine, onOpen: BoxCard)

screen BoxCard(boxId Box.Id)
  Card(Box.Details)
    Actions
      Edit(Box.Rename)

app(Customer) Shop
  Menu
    Boxes
`

const manualTests = `let c1 = new Customer.Id
let b1 = new Box.Id

test "A customer sees the added box"
  given
    [b1].Add(boxName: "Tools").as(c1)
  then
    Box.Details(boxId: b1).as(c1).matches(name: "Tools")

test "A customer adds a box and renames it"
  given
    [b1].Add(boxName: "Tools").as(c1)
  when
    [b1].Rename(boxName: "Garden").as(c1)
  then
    Box.Details(boxId: b1).as(c1).matches(name: "Garden")
`

// TestManual: on the manual driver (plan 0036) the tester picks any test
// from the list, may go back to it, and ends the run with tests not run,
// which stay out of the report. A person does the given step in the app in
// the mode "step by step" — its create takes the test's identifier — and
// has the system Run the when step; the then check runs by itself; the
// tester's verdict and note go to the report, which says who did each step.
func TestManual(t *testing.T) {
	if testing.Short() {
		t.Skip("a test mode server — not with -short")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "box.rr"), []byte(manualModel), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "box.test.rr"), []byte(manualTests), 0o644); err != nil {
		t.Fatal(err)
	}
	addr, err := testrun.FreeAddr()
	if err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(dir, "notes.md")
	var out, errOut bytes.Buffer
	exit := make(chan int, 1)
	go func() {
		exit <- testCommand([]string{"--driver", "manual", "--checklist", addr, "--mode", "steps", "--notes", notes, dir}, &out, &errOut)
	}()
	board := "http://" + addr + "/_manual/"
	type stepState struct {
		N        int
		Kind     string
		Method   string
		Status   string
		By       string
		Auth     string
		Rejected []string
		Places   []struct {
			App, Screen, Name string
			Node              int
		}
	}
	var st struct {
		Phase    string
		Current  string
		Tests    []struct{ Name, File, Status string }
		URL      string
		Waiting  int
		Steps    []stepState
		Failures []string
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case code := <-exit:
				t.Fatalf("the run ended (%d) waiting for %s:\n%s%s", code, what, out.String(), errOut.String())
			default:
			}
			if resp, err := http.Get(board + "state"); err == nil {
				_ = json.NewDecoder(resp.Body).Decode(&st)
				resp.Body.Close()
				if ok() {
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("no %s: %+v\n%s", what, st, errOut.String())
	}
	post := func(path, body string) {
		t.Helper()
		resp, err := http.Post(board+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("%s: HTTP %d", path, resp.StatusCode)
		}
	}

	const name = "A customer adds a box and renames it"
	wait("the list", func() bool { return st.Phase == "pick" && len(st.Tests) == 2 })
	if st.Tests[1].Name != name || st.Tests[1].File != "box.test.rr" || st.Tests[1].Status != "pending" {
		t.Fatalf("the list: %+v", st.Tests)
	}
	post("pick", `{"test":"`+name+`"}`)
	wait("the test to wait for its start", func() bool { return st.Phase == "start" && st.Current == name })
	post("back", `{}`)
	wait("the list again", func() bool { return st.Phase == "pick" && st.Tests[1].Status == "pending" })
	post("pick", `{"test":"`+name+`"}`)
	wait("the test to start", func() bool { return st.Phase == "start" && len(st.Steps) == 3 })
	if s := st.Steps[0]; s.Method != "Box.Add" || len(s.Places) == 0 || s.Places[0].App != "Shop" || s.Places[0].Screen != "Boxes" {
		t.Fatalf("the given step's hints: %+v", s)
	}
	post("start", `{"mode":"steps"}`)

	// The person adds the box in the app, as the step's customer: first
	// with no name, which the command rejects and the test does not expect
	// — not the step —, then as the test does.
	wait("the given step", func() bool { return st.Waiting == 1 })
	p := st.Steps[0].Places[0]
	add := func(args, want string) {
		t.Helper()
		req, _ := http.NewRequest("POST", st.URL+"/app/Shop/Boxes/"+strconv.Itoa(p.Node), strings.NewReader(args))
		req.Header.Set("Authorization", st.Steps[0].Auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(body), want) {
			t.Fatalf("the person's command: %s", body)
		}
	}
	add(`{"args":{"boxName":""}}`, `"rejected"`)
	wait("the rejected attempt", func() bool { return len(st.Steps[0].Rejected) == 1 })
	if st.Waiting != 1 || st.Steps[0].Status != "waiting" {
		t.Fatalf("a rejected attempt did the step: %+v", st.Steps[0])
	}
	add(`{"args":{"boxName":"Tools"}}`, `"accepted"`)

	// The tester has the system do the when step; the check runs itself.
	wait("the when step", func() bool { return st.Waiting == 2 })
	if st.Steps[0].Status != "done" || st.Steps[0].By != "person" {
		t.Fatalf("the given step is not the person's: %+v", st.Steps[0])
	}
	post("run", `{"step":2}`)
	wait("the verdict", func() bool { return st.Phase == "verdict" })
	if len(st.Failures) != 0 || st.Steps[1].By != "system" || st.Steps[2].Status != "done" {
		t.Fatalf("the run: %+v", st)
	}
	post("comment", `{"step":1,"note":"the Add button is far from the list"}`)
	post("verdict", `{"failed":false,"note":"the form is fine"}`)
	wait("the list after the verdict", func() bool { return st.Phase == "pick" && st.Tests[1].Status == "passed" })
	post("finish", `{}`)

	select {
	case code := <-exit:
		if code != 0 {
			t.Fatalf("exit %d:\n%s%s", code, out.String(), errOut.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not end")
	}
	for _, want := range []string{"--- PASS: A customer adds a box and renames it", "the tester: the form is fine",
		"given Box.Add — by the person at Shop.Boxes:Box.Add (rejected once: noName())", "when Box.Rename — by the system",
		"the tester: the Add button is far from the list"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report has no %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "A customer sees the added box") {
		t.Errorf("a test not picked is in the report:\n%s", out.String())
	}
	md, err := os.ReadFile(notes)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1 passed, 0 failed, 0 skipped.", "| A customer adds a box and renames it | base | passed | the form is fine |",
		"- given `Box.Add` — by the person at `Shop.Boxes:Box.Add` — rejected once: noName()", "  > the Add button is far from the list", "- then `check Box.Details` — by the system"} {
		if !strings.Contains(string(md), want) {
			t.Errorf("the notes have no %q:\n%s", want, md)
		}
	}
}
