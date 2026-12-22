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

const roleBesideActorModel = `role admin

aggregate Role(std.Role<admin>)
  id uuid

@configurable
actor Employee(std.HasRoles<Role, admin>)
  id uuid

value Count
  n int

aggregate Job
  id uuid
  base string
  closed bool

  command(Employee, admin) Open(at string)
    opened(at: at)

  query(Employee, admin) Total() Count
    let rows = [Job]
      .limit(100)
    return Count(n: rows.count)

  event opened(at string)
    base = at

scope North(me Employee) Job
  return base == "north"
`

// TestRoleBesideActor: the access (Employee, admin) is a choice. An
// employee who holds the role admin is admitted by the role, with neither
// the employee's permissions nor scopes; without the role the employee's
// own permissions decide (finding R16 of a product).
func TestRoleBesideActor(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(roleBesideActorModel)}}, "m")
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
		emp      = "22222222-2222-2222-2222-222222222222"
		role     = "11111111-1111-1111-1111-111111111111"
		asAdmin  = "Test actor=Employee:" + emp + ", role=admin"
		asPlain  = "Test actor=Employee:" + emp
		roleOnly = "Test role=admin"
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
	// The employee holds a role with no permissions and only the scope North.
	if code, raw := do("POST", "/api/Role/"+role+"/Define", roleOnly, `{"roleName":"Clerk","rolePermissions":[],"roleScopes":["North"]}`); code >= 300 {
		t.Fatalf("define: %d %s", code, raw)
	}
	if code, raw := do("POST", "/api/Employee/"+emp+"/AssignRoles", roleOnly, `{"assigned":["`+role+`"]}`); code >= 300 {
		t.Fatalf("assign: %d %s", code, raw)
	}
	if code, raw := do("POST", "/api/Job/33333333-3333-3333-3333-333333333333/Open", asAdmin, `{"at":"south"}`); code >= 300 {
		t.Fatalf("an employee with the role admin: %d %s", code, raw)
	}
	if code, raw := do("POST", "/api/Job/44444444-4444-4444-4444-444444444444/Open", asPlain, `{"at":"north"}`); code != http.StatusForbidden {
		t.Fatalf("an employee without the permission: %d %s", code, raw)
	}
	// The role sees every job: the employee's scope does not narrow it.
	if code, raw := do("GET", "/api/Job/Total", asAdmin, ""); code >= 300 || !strings.Contains(raw, `"n":1`) {
		t.Fatalf("total by the role: %d %s", code, raw)
	}
}
