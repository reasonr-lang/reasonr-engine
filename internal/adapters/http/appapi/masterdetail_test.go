package appapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/appapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
)

// masterModel is a list beside its card (the template MasterDetail,
// compiler plan 0060): the card reads the screen's optional parameter.
const masterModel = `role admin

aggregate Rider
  id uuid
  name string

  ## Every rider
  query(admin) All(pageReq PageRequest) page<RiderRow>
    return [Rider]
      .page(pageReq)
      .select(RiderRow(riderId: id, name: name))

  ## A rider
  query(admin) Card(riderId Rider.Id) RiderRow
    let r = [riderId]
    return RiderRow(riderId: riderId, name: r?.name ?? "")

value RiderRow
  riderId Rider.Id
  name string

screen Riders(riderId Rider.Id?) = MasterDetail(Rider.All, data: Rider.Card, open: Riders)
  slot Columns
    name

actor Staff
  id uuid

app(Staff, admin) Office
  Menu
    Riders
`

// TestMasterDetail: before a row is opened the card waits — no data, no
// fault — and the list is read; with the row's id the card is read too.
func TestMasterDetail(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "model.rr"), []byte(masterModel), 0o644); err != nil {
		t.Fatal(err)
	}
	mach, err := reasonr.Build(dir, reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	k := memory.New(mach, memory.Options{}).Kernel()
	cat := catalog{mach.Schema(): mach}
	app := func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
		return appapi.New(x, deps, appapi.Options{Catalog: cat}).Handler()
	}
	deps := ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: k}}}
	srv := httptest.NewServer(httpapi.New(k, deps,
		httpapi.Options{AllPublic: true, Handlers: map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": app, "/ui/": app}}).Handler())
	t.Cleanup(srv.Close)
	e := &env{t: t, srv: srv, ui: mach.UI()}
	admin := "Test actor=Staff:" + s1 + ", role=admin"

	var table, card int
	var walk func(ns []reasonr.UINode)
	walk = func(ns []reasonr.UINode) {
		for _, n := range ns {
			switch n.Primitive {
			case "Table":
				table = n.ID
			case "Card":
				card = n.ID
			}
			walk(n.Children)
		}
	}
	walk(e.ui.Screen("Riders").Nodes)
	if table == 0 || card == 0 {
		t.Fatal("no Table or Card node")
	}
	data := e.ok(e.do("GET", "/app/Office/Riders", admin, ""))
	st, _ := nodes(data)[strconv.Itoa(card)].(map[string]any)
	if st["data"] != nil || st["pending"] != true {
		t.Fatalf("the card without a row: %v", st)
	}
	if _, ok := nodes(data)[strconv.Itoa(table)].(map[string]any)["data"]; !ok {
		t.Fatalf("the list is not read: %v", data)
	}
	data = e.ok(e.do("GET", "/app/Office/Riders?riderId="+s1, admin, ""))
	b, _ := json.Marshal(nodes(data)[strconv.Itoa(card)])
	if !strings.Contains(string(b), s1) {
		t.Fatalf("the card of the row: %s", b)
	}
}
