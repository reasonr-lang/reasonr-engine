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

const commandParamModel = `role admin

primitive Board<Row, K enum>(column field<Row, K>, move(to K) command = none)
  binds(list<Row>)
  children(Row)

enum Stage
  fresh
  done

value CardRow
  cardId Card.Id
  stage Stage

aggregate Card
  id string
  stage Stage

  command(admin) Move(to Stage)
    moved(to: to)

  event moved(to Stage)
    stage = to

  query(admin) Cards() list<CardRow>
    return [Card].limit(100).select(CardRow(cardId: id, stage: stage))

screen Desk
  Board(Card.Cards, column: stage, move: Card.Move)

app(admin) Office
  Menu
    Desk
`

// TestCommandParam: a primitive calls its command parameter for a row of
// its data (a board moving a card): POST …/{node}?param=move runs the
// command the layout names; the node itself is a query, so without the
// parameter, or with one that is not a command, there is nothing to run.
func TestCommandParam(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(commandParamModel)}}, "m")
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
	do := func(method, path, body string) (int, map[string]any) {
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
		return resp.StatusCode, out
	}
	board := mach.UI().Screen("Desk").Nodes[0]
	at := "/app/Office/Desk/" + strconv.Itoa(board.ID)
	for _, stage := range []string{"fresh", "done"} {
		if _, out := do("POST", at+"?param=move", `{"target":"c1","args":{"to":"`+stage+`"}}`); out["status"] != "accepted" {
			t.Fatalf("move to %s: %v", stage, out)
		}
	}
	_, screen := do("GET", "/app/Office/Desk", "")
	rows, _ := asMap(asMap(screen["nodes"])[strconv.Itoa(board.ID)])["data"].([]any)
	if len(rows) != 1 || asMap(rows[0])["stage"] != "done" {
		t.Fatalf("the board after the moves: %v", rows)
	}
	for _, path := range []string{at, at + "?param=column", at + "?param=nope"} {
		if status, _ := do("POST", path, `{"target":"c1","args":{"to":"done"}}`); status != http.StatusNotFound {
			t.Errorf("POST %s: %d, want 404", path, status)
		}
	}
}

const rootCommandModel = `primitive Beacon(ping(place string) command = none)

actor User
  id uuid
  seen string

  command(User) Ping(place string)
    pinged(place: place)

  event pinged(place string)
    seen = place

  query(User) Seen() SeenView
    return SeenView(place: [me]?.seen ?? "")

value SeenView
  place string

screen Home
  Card(User.Seen)

app(User) Office
  Beacon(ping: User.Ping)
  Menu
    Home
`

// TestRootCommandParam: a primitive beside the menu (presence) calls its
// command parameter at /app/{app}/_app/{node}: the target is me.
func TestRootCommandParam(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(rootCommandModel)}}, "m")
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
	const user = "00000000-0000-0000-0000-0000000000b1"
	do := func(method, path, body string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Test actor=User:"+user)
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
	var beacon int
	for _, n := range mach.UI().App("Office").Nodes {
		if n.Primitive == "Beacon" {
			beacon = n.ID
		}
	}
	if out := do("POST", "/app/Office/_app/"+strconv.Itoa(beacon)+"?param=ping", `{"target":"`+user+`","args":{"place":"Office · Home"}}`); out["status"] != "accepted" {
		t.Fatalf("the root's command parameter: %v", out)
	}
	home := mach.UI().Screen("Home").Nodes[0]
	if d := asMap(asMap(asMap(do("GET", "/app/Office/Home", "")["nodes"])[strconv.Itoa(home.ID)])["data"]); d["place"] != "Office · Home" {
		t.Fatalf("seen: %v", d)
	}
}
