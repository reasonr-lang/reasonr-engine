package appapi_test

import (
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

const callerByShop = `role admin

value Profile
  customerId Customer.Id?
  name string

actor Customer
  id uuid
  account uuid?
  name string

  @unique(accountTaken)
  index byAccount(account)

  @mcp(hidden)
  command(admin) Open(customerName string, accountId uuid)
    opened(customerName: customerName, accountId: accountId)

  @mcp(hidden)
  command(self) Rename(customerName string)
    renamed(customerName: customerName)

  @mcp(hidden)
  query(Customer) Mine() Profile
    let c = [me]
    if c == none
      return Profile(customerId: none, name: "")
    return Profile(customerId: me, name: c.name)

  event opened(customerName string, accountId uuid)
    name = customerName
    account = accountId

  event renamed(customerName string)
    name = customerName

  error accountTaken

screen Home
  Card(Customer.Mine)
    name
    Actions
      Edit([customerId].Rename)

`

// TestAppCallerByField: an app of an actor that a user acts as by a field
// (actor Customer = Auth.User by account, compiler plan 0050) shows the
// user their customer: the layout admits the user to the customer's
// queries and commands, and the engine finds the customer.
func TestAppCallerByField(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{
		"contexts/Auth/user.rr":     {Data: []byte("actor User\n  id uuid\n")},
		"contexts/Shop/customer.rr": {Data: []byte(callerByShop)},
		"contexts/Shop/auth.acl.rr": {Data: []byte("acl Auth\n  actor Customer = Auth.User by account\n")},
		"apps/Shop/app.rr":          {Data: []byte("app(Auth.User, Shop.Customer) Shop\n  Menu\n    Home\n")},
	}, "m")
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
	hub := memory.NewHub(false)
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: hub, Clock: memory.NewClock(memory.DefaultNow)})
	if err != nil {
		t.Fatal(err)
	}
	cat := catalog{mach.Schema(): mach}
	app := func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
		return appapi.New(x, deps, appapi.Options{Catalog: cat}).Handler()
	}
	deps := ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}}
	srv := httptest.NewServer(httpapi.New(k, deps,
		httpapi.Options{AllPublic: true, Handlers: map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": app}}).Handler())
	defer srv.Close()
	do := func(method, path, who, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", who)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	const (
		ann   = "11111111-1111-1111-1111-111111111111"
		user1 = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	)
	if code, raw := do("POST", "/api/Shop.Customer/"+ann+"/Open", "Test role=admin", `{"customerName":"Ann","accountId":"`+user1+`"}`); code >= 300 {
		t.Fatalf("open: %d %s", code, raw)
	}
	asUser1 := "Test actor=Auth.User:" + user1
	code, raw := do("GET", "/app/Shop/Shop.Home", asUser1, "")
	if code != 200 || !strings.Contains(raw, `"Ann"`) || strings.Contains(raw, `"hidden":true`) {
		t.Fatalf("the user's home: %d %s", code, raw)
	}
	rename := 0
	var walk func(ns []reasonr.UINode)
	walk = func(ns []reasonr.UINode) {
		for _, n := range ns {
			if n.Bind != nil && n.Bind.Command && n.Bind.Method == "Rename" {
				rename = n.ID
			}
			walk(n.Children)
		}
	}
	walk(mach.UI().Screen("Shop.Home").Nodes)
	if rename == 0 {
		t.Fatal("no Rename node")
	}
	if code, raw := do("POST", "/app/Shop/Shop.Home/"+strconv.Itoa(rename), asUser1, `{"target":"`+ann+`","args":{"customerName":"Anna"}}`); code != 200 || !strings.Contains(raw, `"accepted"`) {
		t.Fatalf("the user renames their customer in the app: %d %s", code, raw)
	}
	if _, raw := do("GET", "/app/Shop/Shop.Home", asUser1, ""); !strings.Contains(raw, `"Anna"`) {
		t.Fatalf("renamed: %s", raw)
	}
	// A user with no customer enters the app and gets the query's answer
	// for none.
	code, raw = do("GET", "/app/Shop/Shop.Home", "Test actor=Auth.User:cccccccc-cccc-cccc-cccc-cccccccccccc", "")
	if code != 200 || strings.Contains(raw, "Ann") {
		t.Fatalf("a user with no customer: %d %s", code, raw)
	}
}
