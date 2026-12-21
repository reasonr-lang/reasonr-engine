package kernel_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
)

const callerByShop = `role admin

value Profile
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
    return Profile(name: c?.name ?? "")

  event opened(customerName string, accountId uuid)
    name = customerName
    account = accountId

  event renamed(customerName string)
    name = customerName

  error accountTaken
`

// TestCallerByField: a customer has an id of its own, and a signed-in user
// acts as the customer whose account they are (actor Customer = Auth.User
// by account, compiler plan 0050): the engine finds the customer by its
// unique index, and me is the customer's id.
func TestCallerByField(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{
		"contexts/Auth/user.rr":     {Data: []byte("actor User\n  id uuid\n")},
		"contexts/Shop/customer.rr": {Data: []byte(callerByShop)},
		"contexts/Shop/auth.acl.rr": {Data: []byte("acl Auth\n  actor Customer = Auth.User by account\n")},
	}, "m")
	if err != nil {
		t.Fatal(err)
	}
	mach, err := m.Build(reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	programs := kernel.NewPrograms()
	programs.Set(tenant, mach)
	store := memory.NewStore(programs)
	hub := memory.NewHub(false)
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: hub, Changes: hub,
		Clock: memory.NewClock(memory.DefaultNow)})
	if err != nil {
		t.Fatal(err)
	}
	s := httpapi.New(k, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}}, httpapi.Options{AllPublic: true})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	const (
		ann   = "11111111-1111-1111-1111-111111111111"
		bob   = "22222222-2222-2222-2222-222222222222"
		user1 = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		user2 = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
		admin = "Test role=admin"
	)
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
	for _, c := range [][3]string{{ann, "Ann", user1}, {bob, "Bob", user2}} {
		if code, raw := do("POST", "/api/Shop.Customer/"+c[0]+"/Open", admin, `{"customerName":"`+c[1]+`","accountId":"`+c[2]+`"}`); code >= 300 {
			t.Fatalf("open %s: %d %s", c[1], code, raw)
		}
	}
	asUser1 := "Test actor=Auth.User:" + user1
	if code, raw := do("POST", "/api/Shop.Customer/"+ann+"/Rename", asUser1, `{"customerName":"Anna"}`); code >= 300 {
		t.Fatalf("the user renames their customer: %d %s", code, raw)
	}
	if code, raw := do("POST", "/api/Shop.Customer/"+bob+"/Rename", asUser1, `{"customerName":"Bobby"}`); code != http.StatusForbidden {
		t.Fatalf("the user renames another customer: %d %s", code, raw)
	}
	if code, raw := do("POST", "/api/Shop.Customer/"+ann+"/Rename", "Test actor=Auth.User:cccccccc-cccc-cccc-cccc-cccccccccccc", `{"customerName":"Eve"}`); code != http.StatusForbidden {
		t.Fatalf("a user with no customer: %d %s", code, raw)
	}
	if code, raw := do("GET", "/api/Shop.Customer/Mine", asUser1, ""); code >= 300 || !strings.Contains(raw, `"Anna"`) {
		t.Fatalf("the user's customer: %d %s", code, raw)
	}
}
