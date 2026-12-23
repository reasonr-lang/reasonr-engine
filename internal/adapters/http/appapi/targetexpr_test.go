package appapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/appapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// One user acts as the staff of two contexts; a week plan's key is the
// seller and the week, a note's key is its author and topic.
var targetExprModel = fstest.MapFS{
	"contexts/Auth/user.rr": {Data: []byte(`actor User
  id uuid
`)},
	"contexts/Plans/plan.rr": {Data: []byte(`actor Staff
  id uuid

value WeekKey
  seller string
  monday date

value PlanView
  touches int

aggregate WeekPlan
  id WeekKey
  touches int

  @mcp(hidden)
  command(Staff) Set(touchesPlan int)
    planned(touchesPlan: touchesPlan)

  event planned(touchesPlan int)
    touches = touchesPlan

  @mcp(hidden)
  query(Staff) Plan(seller string, monday date) PlanView
    return PlanView(touches: [WeekPlan.Id(WeekKey(seller: seller, monday: monday))]?.touches ?? 0)

  @mcp(hidden)
  query(Staff) Sellers() list<SellerRow>
    return [SellerRow(seller: "402", monday: date"2026-12-21")]

value SellerRow
  seller string
  monday date

screen Week(seller string, monday date)
  Card(WeekPlan.Plan)
    Actions
      Edit([WeekPlan.Id(WeekKey(seller: seller, monday: monday))].Set, label: "Plan")

screen Sellers
  List(WeekPlan.Sellers)
    seller
    RowActions
      Edit([WeekPlan.Id(WeekKey(seller: seller, monday: monday))].Set, label: "Plan")
`)},
	"contexts/Plans/auth.acl.rr": {Data: []byte(`acl Auth
  actor Staff = Auth.User
`)},
	"contexts/Notes/note.rr": {Data: []byte(`actor Staff
  id uuid

value NoteKey
  author Staff.Id
  topic string

value NoteView
  text string

aggregate Note
  id NoteKey
  text string

  @mcp(hidden)
  command(Staff) Write(body string)
    written(body: body)

  event written(body string)
    text = body

  @mcp(hidden)
  query(Staff) Mine(topic string) NoteView
    return NoteView(text: [Note.Id(NoteKey(author: me, topic: topic))]?.text ?? "")

screen Notes(topic string)
  Card(Note.Mine)
    Actions
      Edit([Note.Id(NoteKey(author: me, topic: topic))].Write, label: "Write")
`)},
	"contexts/Notes/auth.acl.rr": {Data: []byte(`acl Auth
  actor Staff = Auth.User
`)},
	"contexts/Plans/home.rr": {Data: []byte(`screen Weeks
  Link(Week(seller: "401", monday: date"2026-12-14"), label: "Week")
  Link(Sellers, label: "Sellers")
`)},
	"contexts/Notes/home.rr": {Data: []byte(`screen Topics
  Link(Notes(topic: "Gänseblümchen"), label: "Note")
`)},
	"apps/Office/app.rr": {Data: []byte(`app(Auth.User, Plans.Staff, Notes.Staff) Office
  Menu
    Weeks
    Topics
`)},
}

// TestTargetExpr: a target the layout computes from the screen's
// parameters and me is the server's: the client sends the parameters, the
// server builds the key — me as the screen's own context's actor.
func TestTargetExpr(t *testing.T) {
	m, err := reasonr.LoadFS(targetExprModel, ".")
	if err != nil {
		t.Fatal(err)
	}
	mach, err := m.Build(reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	programs := kernel.NewPrograms()
	programs.Set(port.DefaultTenant, mach)
	store := memory.NewStore(programs)
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: memory.NewHub(false),
		Clock: memory.NewClock(memory.DefaultNow)})
	if err != nil {
		t.Fatal(err)
	}
	cat := catalog{mach.Schema(): mach}
	app := func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
		return appapi.New(x, deps, appapi.Options{Catalog: cat}).Handler()
	}
	s := httpapi.New(k, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}},
		httpapi.Options{AllPublic: true, Handlers: map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": app}})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	const user = "00000000-0000-0000-0000-0000000000a1"
	do := func(method, path, body string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Test actor=Auth.User:"+user)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s %s: %s", method, path, raw)
		}
		return out
	}
	edit := func(screen string) string {
		var id string
		var find func([]reasonr.UINode)
		find = func(ns []reasonr.UINode) {
			for _, n := range ns {
				if n.Bind != nil && n.Bind.Command {
					id = strconv.Itoa(n.ID)
				}
				find(n.Children)
			}
		}
		find(mach.UI().Screen(screen).Nodes)
		return id
	}
	if out := do("POST", "/app/Office/Plans.Week/"+edit("Plans.Week"),
		`{"args":{"touchesPlan":40},"params":{"seller":"401","monday":"2026-12-14"}}`); out["status"] != "accepted" {
		t.Fatalf("the week plan from the screen's parameters: %v", out)
	}
	card := mach.UI().Screen("Plans.Week").Nodes[0]
	if d := asMap(asMap(asMap(do("GET", "/app/Office/Plans.Week?seller=401&monday=2026-12-14", "")["nodes"])[strconv.Itoa(card.ID)])["data"]); d["touches"] != float64(40) {
		t.Fatalf("the plan: %v", d)
	}
	if out := do("POST", "/app/Office/Notes.Notes/"+edit("Notes.Notes"),
		`{"args":{"body":"call back"},"params":{"topic":"Gänseblümchen"}}`); out["status"] != "accepted" {
		t.Fatalf("a note keyed by me as Notes.Staff: %v", out)
	}
	// A row's action: the key from the row's fields, sent with the command.
	if out := do("POST", "/app/Office/Plans.Sellers/"+edit("Plans.Sellers"),
		`{"args":{"touchesPlan":12},"row":{"seller":"402","monday":"2026-12-21"}}`); out["status"] != "accepted" {
		t.Fatalf("the week plan from the row's fields: %v", out)
	}
	if d := asMap(asMap(asMap(do("GET", "/app/Office/Plans.Week?seller=402&monday=2026-12-21", "")["nodes"])[strconv.Itoa(card.ID)])["data"]); d["touches"] != float64(12) {
		t.Fatalf("the row's plan: %v", d)
	}
	note := mach.UI().Screen("Notes.Notes").Nodes[0]
	if d := asMap(asMap(asMap(do("GET", "/app/Office/Notes.Notes?topic=Gänseblümchen", "")["nodes"])[strconv.Itoa(note.ID)])["data"]); d["text"] != "call back" {
		t.Fatalf("the note: %v", d)
	}
}
