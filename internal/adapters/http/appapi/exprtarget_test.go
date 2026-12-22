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

const exprTargetModel = `role admin

value Shown
  name string

aggregate Settings
  id string
  name string

  command(admin) Rename(to string)
    renamed(to: to)

  event renamed(to string)
    name = to

  query(admin) Current() Shown
    return Shown(name: [Settings.Id("main")]?.name ?? "")

screen Desk
  Card(Settings.Current)
    name
    Actions
      Edit([Settings.Id("main")].Rename, label: "Rename")

app(admin) Office
  Menu
    Desk
`

// TestExprTarget: a command whose layout names its target with an
// expression ([Settings.Id("main")].Rename) runs on the record the server
// computes; the client sends no target.
func TestExprTarget(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(exprTargetModel)}}, "m")
	if err != nil {
		t.Fatal(err)
	}
	mach, err := m.Build(reasonr.Options{})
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
	find(mach.UI().Screen("Desk").Nodes)
	if out := do("POST", "/app/Office/Desk/"+rename, `{"args":{"to":"Fareline"}}`); out["status"] != "accepted" {
		t.Fatalf("a command with a computed target: %v", out)
	}
	card := mach.UI().Screen("Desk").Nodes[0]
	nodes := asMap(do("GET", "/app/Office/Desk", "")["nodes"])
	if data := asMap(asMap(nodes[strconv.Itoa(card.ID)])["data"]); data["name"] != "Fareline" {
		t.Fatalf("the record the target names: %v", nodes)
	}
}
