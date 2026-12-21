package appapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/appapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

const (
	pRole1 = "00000000-0000-0000-0000-0000000000a1"
	pRole2 = "00000000-0000-0000-0000-0000000000a2"
	pEmp1  = "00000000-0000-0000-0000-0000000000e1"
	pEmp2  = "00000000-0000-0000-0000-0000000000e2"
	pRide1 = "00000000-0000-0000-0000-0000000000c1"
	pRide2 = "00000000-0000-0000-0000-0000000000c2"
	pRide3 = "00000000-0000-0000-0000-0000000000c3"
)

type portalEnv struct {
	t   *testing.T
	srv *httptest.Server
}

// newPortalEnv is the portal model's app API: the test sign-in on (test)
// or off, demo tenants, impersonation by role admin.
func newPortalEnv(t *testing.T, opts appapi.Options) *portalEnv {
	t.Helper()
	mach, err := reasonr.Build(testmodels.Dir("portal"), reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	programs := kernel.NewPrograms()
	programs.Set(port.DefaultTenant, mach)
	programs.Set("demo", mach)
	store := memory.NewStore(programs)
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: memory.NewHub(false),
		Clock: memory.NewClock(memory.DefaultNow)})
	if err != nil {
		t.Fatal(err)
	}
	cat := catalog{mach.Schema(): mach}
	app := func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
		o := opts
		o.Catalog, o.Reader = cat, store
		return appapi.New(x, deps, o).Handler()
	}
	// ApiKey stands in for the identity provider: a support person with
	// role admin and an employee without it.
	keys := &auth.APIKeys{Catalog: programs}
	keys.Add("support", auth.Identity{Roles: []string{"admin"}})
	keys.Add("clerk", auth.Identity{ActorType: "Auth.User", ActorID: pEmp1})
	deps := ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}, "ApiKey": keys},
		ActAs: &auth.Impersonation{Catalog: programs, Roles: []string{"admin"}}}
	s := httpapi.New(k, deps,
		httpapi.Options{AllPublic: true, Handlers: map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": app, "/ui/": app}})
	e := &portalEnv{t: t, srv: httptest.NewServer(s.Handler())}
	t.Cleanup(e.srv.Close)
	for _, tenant := range []string{"default", "demo"} {
		admin := "Test role=admin tenant=" + tenant
		e.post("/api/Organization.Role/"+pRole1+"/Define", admin, `{"roleName":"Dispatcher","rolePermissions":[],"roleScopes":[]}`)
		e.post("/api/Organization.Role/"+pRole2+"/Define", admin, `{"roleName":"Cashier","rolePermissions":[],"roleScopes":[]}`)
		e.post("/api/Organization.Employee/"+pEmp1+"/Hire", admin, `{"employeeName":"Zoe Park","employeeEmail":"zoe@example.com"}`)
		e.post("/api/Organization.Employee/"+pEmp2+"/Hire", admin, `{"employeeName":"Adam Lee","employeeEmail":"adam@example.com"}`)
		e.post("/api/Organization.Employee/"+pEmp1+"/AssignRoles", admin, `{"assigned":["`+pRole1+`"]}`)
		e.post("/api/Organization.Employee/"+pEmp2+"/AssignRoles", admin, `{"assigned":["`+pRole1+`","`+pRole2+`"]}`)
		for id, who := range map[string]string{pRide1: `"Emma Moore","riderPhone":"+15125550101"`,
			pRide2: `"Emma Moore","riderPhone":"+15125550102"`, pRide3: `"Liam Hall","riderPhone":"+15125550103"`} {
			e.post("/api/Riders.Rider/"+id+"/Join", "Test actor=Riders.Rider:"+id+" tenant="+tenant, `{"riderName":`+who+`}`)
		}
		e.post("/api/Riders.Rider/"+pRide3+"/Block", admin, `{}`)
	}
	return e
}

func (e *portalEnv) post(path, who, body string) {
	e.t.Helper()
	if status, raw := e.req("POST", path, who, body); status != http.StatusOK {
		e.t.Fatalf("POST %s: %d %s", path, status, raw)
	}
}

func (e *portalEnv) req(method, path, who, body string) (int, string) {
	e.t.Helper()
	r, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if who != "" {
		r.Header.Set("Authorization", who)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (e *portalEnv) get(path, who string, out any) int {
	e.t.Helper()
	status, raw := e.req("GET", path, who, "")
	if status == http.StatusOK {
		if err := json.Unmarshal([]byte(raw), out); err != nil {
			e.t.Fatalf("GET %s: %v: %s", path, err, raw)
		}
	}
	return status
}

type portalJSON struct {
	Mode    string   `json:"mode"`
	Tenant  string   `json:"tenant"`
	Tenants []string `json:"tenants"`
	Apps    []struct {
		Name   string   `json:"name"`
		Title  string   `json:"title"`
		Roles  []string `json:"roles"`
		Actors []struct {
			Type, Title, SignInAs string
			New, Configurable     bool
		} `json:"actors"`
	} `json:"apps"`
	Roles []struct {
		Type  string                      `json:"type"`
		Roles []struct{ ID, Name string } `json:"roles"`
	} `json:"roles"`
}

type peopleJSON struct {
	Items []struct {
		ID, Label, Detail, State string
		Roles                    []string
	} `json:"items"`
	Next *string `json:"next"`
}

// TestPortal: in test mode the portal lists the apps, who signs in to
// them and as whom (the identity actor an ACL names), the static and the
// configurable roles, and the people of a type: by role, by text, a page
// at a time.
func TestPortal(t *testing.T) {
	e := newPortalEnv(t, appapi.Options{Test: true})
	var login struct{ Test, Portal bool }
	e.get("/app/_login", "", &login)
	if !login.Test || !login.Portal {
		t.Fatalf("login: %+v", login)
	}

	var p portalJSON
	if s := e.get("/app/_portal", "", &p); s != http.StatusOK {
		t.Fatalf("portal: %d", s)
	}
	if p.Mode != "test" || p.Tenant != "default" || len(p.Apps) != 2 {
		t.Fatalf("portal: %+v", p)
	}
	office, rider := p.Apps[0], p.Apps[1]
	if office.Name != "Office" || office.Title != "Office" || len(office.Roles) != 1 || office.Roles[0] != "admin" {
		t.Fatalf("office: %+v", office)
	}
	emp := office.Actors[0]
	if emp.Type != "Organization.Employee" || emp.Title != "Employee" || emp.SignInAs != "Auth.User" || !emp.Configurable || emp.New {
		t.Fatalf("the employee: %+v", emp)
	}
	if user := office.Actors[1]; user.Type != "Auth.User" || !user.New || user.SignInAs != "Auth.User" {
		t.Fatalf("the identity comes last and may be new: %+v", user)
	}
	if rider.Name != "Rider" || rider.Actors[0].Type != "Riders.Rider" || rider.Actors[0].Configurable || len(rider.Roles) != 0 {
		t.Fatalf("rider: %+v", rider)
	}
	if len(p.Roles) != 1 || p.Roles[0].Type != "Organization.Employee" || len(p.Roles[0].Roles) != 2 ||
		p.Roles[0].Roles[0].Name != "Cashier" || p.Roles[0].Roles[1].ID != pRole1 {
		t.Fatalf("configurable roles by name: %+v", p.Roles)
	}

	var people peopleJSON
	e.get("/app/_portal/actors?type=Organization.Employee", "", &people)
	if len(people.Items) != 2 || people.Items[0].Label != "Adam Lee" || people.Items[0].Detail != "adam@example.com" ||
		strings.Join(people.Items[0].Roles, ",") != "Cashier,Dispatcher" || people.Next != nil {
		t.Fatalf("employees by name with their roles: %+v", people)
	}
	e.get("/app/_portal/actors?type=Organization.Employee&role="+pRole2, "", &people)
	if len(people.Items) != 1 || people.Items[0].ID != pEmp2 {
		t.Fatalf("employees with a role: %+v", people)
	}
	e.get("/app/_portal/actors?type=Riders.Rider&text=emma", "", &people)
	if len(people.Items) != 2 || people.Items[0].Detail != "+15125550101" || people.Items[0].State != "active" {
		t.Fatalf("riders by text, told apart by phone: %+v", people)
	}
	e.get("/app/_portal/actors?type=Riders.Rider&text="+url.QueryEscape("+15125550103"), "", &people)
	if len(people.Items) != 1 || people.Items[0].State != "blocked" {
		t.Fatalf("a rider by phone, with the machine's state: %+v", people)
	}
	e.get("/app/_portal/actors?type=Riders.Rider&limit=2", "", &people)
	if len(people.Items) != 2 || people.Next == nil || *people.Next != "2" {
		t.Fatalf("the first page: %+v", people)
	}
	e.get("/app/_portal/actors?type=Riders.Rider&limit=2&after=2", "", &people)
	if len(people.Items) != 1 || people.Items[0].Label != "Liam Hall" || people.Next != nil {
		t.Fatalf("the last page: %+v", people)
	}
	if s := e.get("/app/_portal/actors?type=Riders.RiderStatus", "", &people); s != http.StatusBadRequest {
		t.Fatalf("not an actor: %d", s)
	}

	// The session the portal makes is what the identity provider's token
	// gives: the identity actor; the app's actor follows through the ACL.
	var m struct{ Actor string }
	if s := e.get("/app/Rider", "Test actor=Auth.User:"+pRide1, &m); s != http.StatusOK || m.Actor != "Auth.User" {
		t.Fatalf("signing in to the rider app as the Auth user: %d %+v", s, m)
	}
}

// TestPortalAccess: without test mode the portal is open in demo tenants
// only; elsewhere the caller must be allowed to act as others, and lists
// the people of their own tenant.
func TestPortalAccess(t *testing.T) {
	e := newPortalEnv(t, appapi.Options{Demo: map[string]bool{"demo": true}})
	var p portalJSON
	if s := e.get("/app/_portal", "", &p); s != http.StatusUnauthorized {
		t.Fatalf("a tenant that is not a demo one: %d", s)
	}
	if s := e.get("/app/_portal?tenant=demo", "", &p); s != http.StatusOK || p.Mode != "test" || p.Tenant != "demo" || len(p.Tenants) != 1 {
		t.Fatalf("a demo tenant: %d %+v", s, p)
	}
	if s := e.get("/app/_portal", "Test actor=Organization.Employee:"+pEmp1, &p); s != http.StatusUnauthorized {
		t.Fatalf("test credentials outside a demo tenant: %d", s)
	}

	e, p = newPortalEnv(t, appapi.Options{}), portalJSON{}
	if s := e.get("/app/_portal", "", &p); s != http.StatusUnauthorized {
		t.Fatalf("no credentials: %d", s)
	}
	if s := e.get("/app/_portal", "ApiKey clerk", &p); s != http.StatusForbidden {
		t.Fatalf("a caller who may not act as others: %d", s)
	}
	if s := e.get("/app/_portal?tenant=demo", "ApiKey support", &p); s != http.StatusOK || p.Mode != "actAs" || p.Tenant != "default" || p.Tenants != nil {
		t.Fatalf("support acts as the person chosen, in their own tenant: %d %+v", s, p)
	}
	var people peopleJSON
	if s := e.get("/app/_portal/actors?type=Riders.Rider", "ApiKey support", &people); s != http.StatusOK || len(people.Items) != 3 {
		t.Fatalf("support lists the riders: %d %+v", s, people)
	}
}
