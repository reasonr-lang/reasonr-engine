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
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/appapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/testwatch"
	"github.com/reasonr-lang/reasonr-engine/port"
)

const testModeModel = `role admin

value Shown
  boxId Box.Id
  name string

aggregate Box
  id uuid
  name string

  @create
  command(admin) Add(boxName string)
    added(boxName: boxName)

  command(admin) Rename(boxName string)
    added(boxName: boxName)

  event added(boxName string)
    name = boxName

  error notFound

  query(admin) All(pageReq PageRequest) page<Shown>
    return [Box]
      .page(pageReq)
      .select(Shown(boxId: id, name: name))

  query(admin) Details(boxId Box.Id) Shown
    let b = [boxId]
    if b == none
      notFound()
      return
    return Shown(boxId: boxId, name: b.name)

screen Boxes
  Toolbar
    Edit(Box.Add)
  Table(Box.All, onOpen: BoxCard)

screen BoxCard(boxId Box.Id)
  Card(Box.Details)
    Actions
      Edit(Box.Rename)

app(admin) Desk
  Menu
    Boxes
`

// TestTestMode: in test mode a create command takes the identifier the
// request names, as a test chose it; and a card whose query fails hides
// the actions on its record.
func TestTestMode(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(testModeModel)}}, "m")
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
		return appapi.New(x, deps, appapi.Options{Catalog: cat, Test: true}).Handler()
	}
	s := httpapi.New(k, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}},
		httpapi.Options{AllPublic: true, Handlers: map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": app}})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	do := func(method, path, body string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Test role=admin")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}
	ui := mach.UI()
	add := ui.Screen("Boxes").Nodes[0].Children[0]
	const box = "55555555-5555-5555-5555-555555555555"
	if out := do("POST", "/app/Desk/Boxes/"+strconv.Itoa(add.ID), `{"target":"`+box+`","args":{"boxName":"Tools"}}`); out["id"] != box {
		t.Fatalf("a create command with a named target in test mode: %v", out)
	}
	card := ui.Screen("BoxCard").Nodes[0]
	rename := ""
	var find func([]reasonr.UINode)
	find = func(ns []reasonr.UINode) {
		for _, n := range ns {
			if n.Bind != nil && n.Bind.Command {
				rename = strconv.Itoa(n.ID)
			}
			find(n.Children)
		}
	}
	find(card.Children)
	nodes := asMap(do("GET", "/app/Desk/BoxCard?boxId="+box, "")["nodes"])
	if len(nodes) == 0 || asMap(nodes[rename])["hidden"] == true {
		t.Fatalf("the action on an existing record is hidden: %v", nodes)
	}
	nodes = asMap(do("GET", "/app/Desk/BoxCard?boxId=66666666-6666-6666-6666-666666666666", "")["nodes"])
	if asMap(nodes[rename])["hidden"] != true {
		t.Fatalf("the action on a record the card did not find is shown: %v", nodes)
	}
}

// TestWatch: in test mode with a journal, a place command is kept with
// its place, method, arguments and answer, and a create command without a
// target takes the identifier the manual test driver chose for it (plan
// 0036).
func TestWatch(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(testModeModel)}}, "m")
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
	watch := testwatch.New()
	cat := catalog{mach.Schema(): mach}
	app := func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
		return appapi.New(x, deps, appapi.Options{Catalog: cat, Test: true, Watch: watch}).Handler()
	}
	s := httpapi.New(k, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}},
		httpapi.Options{AllPublic: true, Handlers: map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": app}})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	const box = "77777777-7777-7777-7777-777777777777"
	watch.Expect(string(port.DefaultTenant), "Box", "Add", "", json.RawMessage(`"`+box+`"`))
	add := mach.UI().Screen("Boxes").Nodes[0].Children[0]
	req, _ := http.NewRequest("POST", srv.URL+"/app/Desk/Boxes/"+strconv.Itoa(add.ID), strings.NewReader(`{"args":{"boxName":"Tools"}}`))
	req.Header.Set("Authorization", "Test role=admin")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	es := watch.Wait(t.Context(), string(port.DefaultTenant), 0, time.Second)
	if len(es) != 1 {
		t.Fatalf("the journal: %+v", es)
	}
	e := es[0]
	if e.App != "Desk" || e.Screen != "Boxes" || e.Node != add.ID || e.Type != "Box" || e.Command != "Add" || e.Actor != "" ||
		string(e.ID) != `"`+box+`"` || string(e.Args) != `{"boxName":"Tools"}` || e.Status != http.StatusOK ||
		!strings.Contains(string(e.Response), `"accepted"`) {
		t.Fatalf("the entry: %+v %s", e, e.Response)
	}
	if id := watch.Target(string(port.DefaultTenant), "Box", "Add", ""); id != nil {
		t.Fatalf("the target is taken once: %s", id)
	}
}
