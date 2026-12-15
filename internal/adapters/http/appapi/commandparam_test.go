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

	reasonr "github.com/tycheg/reasonr-compiler"
	"github.com/tycheg/reasonr-engine/internal/adapters/auth"
	"github.com/tycheg/reasonr-engine/internal/adapters/http/appapi"
	"github.com/tycheg/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/tycheg/reasonr-engine/internal/adapters/memory"
	"github.com/tycheg/reasonr-engine/internal/kernel"
	"github.com/tycheg/reasonr-engine/internal/ports"
	"github.com/tycheg/reasonr-engine/kind"
	"github.com/tycheg/reasonr-engine/port"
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
