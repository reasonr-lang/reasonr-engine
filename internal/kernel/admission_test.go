package kernel_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
)

const admissionModel = `role admin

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

  command(admin) Open(at string)
    opened(at: at)

  command(Employee) Close()
    closed()

  query(Employee) Total() Count
    let rows = [Job]
      .limit(100)
    return Count(n: rows.count)

  event opened(at string)
    base = at

  event closed()
    closed = true

scope North(me Employee) Job
  return base == "north"
`

// private counts the private queries admission runs: grants and scopes.
type private struct {
	reasonr.Interpreter
	n atomic.Int32
}

func (p *private) Query(ctx context.Context, call reasonr.QueryCall, env reasonr.Env) (*reasonr.QueryOutcome, error) {
	if call.Caller.Kind == reasonr.CallerMigration {
		p.n.Add(1)
	}
	return p.Interpreter.Query(ctx, call, env)
}

// TestAdmissionCache: with a change feed, the kernel runs a caller's
// grants and scope queries once, and a change of what they read drops
// them, so a revoked permission or scope takes effect on the next call
// (compiler plan 0029 §1.5).
func TestAdmissionCache(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(admissionModel)}}, "m")
	if err != nil {
		t.Fatal(err)
	}
	mach, err := m.Build(reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	interp := &private{Interpreter: mach}
	programs := kernel.NewPrograms()
	programs.Set(tenant, interp)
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
		role  = "11111111-1111-1111-1111-111111111111"
		emp   = "22222222-2222-2222-2222-222222222222"
		north = "33333333-3333-3333-3333-333333333333"
		admin = "Test role=admin"
		as    = "Test actor=Employee:" + emp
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
	ok := func(method, path, who, body string) string {
		t.Helper()
		code, raw := do(method, path, who, body)
		if code >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	ok("POST", "/api/Role/"+role+"/Define", admin, `{"roleName":"Clerk","rolePermissions":["Job.Total","Job.Close"],"roleScopes":["North"]}`)
	ok("POST", "/api/Employee/"+emp+"/AssignRoles", admin, `{"assigned":["`+role+`"]}`)
	ok("POST", "/api/Job/"+north+"/Open", admin, `{"at":"north"}`)
	ok("POST", "/api/Job/44444444-4444-4444-4444-444444444444/Open", admin, `{"at":"south"}`)

	before := interp.n.Load()
	if got := ok("GET", "/api/Job/Total", as, ""); !strings.Contains(got, `"n":1`) {
		t.Fatalf("total: %s", got)
	}
	first := interp.n.Load() - before
	ok("GET", "/api/Job/Total", as, "")
	if again := interp.n.Load() - before - first; first == 0 || again != 0 {
		t.Fatalf("private queries: %d on the first call, %d on the second", first, again)
	}
	// A change of the role drops the cache: the revoked permission forbids.
	ok("POST", "/api/Role/"+role+"/Revoke", admin, `{"permission":"Job.Close"}`)
	if code, raw := do("POST", "/api/Job/"+north+"/Close", as, `{}`); code < 400 {
		t.Fatalf("Close after the revoke: %d %s", code, raw)
	}
	// A revoked scope shows nothing.
	ok("POST", "/api/Role/"+role+"/RevokeScope", admin, `{"scope":"North"}`)
	if got := ok("GET", "/api/Job/Total", as, ""); !strings.Contains(got, `"n":0`) {
		t.Fatalf("total without the scope: %s", got)
	}
}

// TestAdmissionFeed: two kernels on one store and one hub stand for two
// instances; a revoke through one reaches the other's cache by the change
// feed.
func TestAdmissionFeed(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(admissionModel)}}, "m")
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
	server := func() *httptest.Server {
		k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: hub, Changes: hub,
			Clock: memory.NewClock(memory.DefaultNow)})
		if err != nil {
			t.Fatal(err)
		}
		return httptest.NewServer(httpapi.New(k, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}}, httpapi.Options{AllPublic: true}).Handler())
	}
	one, two := server(), server()
	defer one.Close()
	defer two.Close()
	do := func(srv *httptest.Server, method, path, who, body string) int {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", who)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	const (
		role  = "11111111-1111-1111-1111-111111111111"
		emp   = "22222222-2222-2222-2222-222222222222"
		admin = "Test role=admin"
		as    = "Test actor=Employee:" + emp
	)
	do(one, "POST", "/api/Role/"+role+"/Define", admin, `{"roleName":"Clerk","rolePermissions":["Job.Total"],"roleScopes":[]}`)
	do(one, "POST", "/api/Employee/"+emp+"/AssignRoles", admin, `{"assigned":["`+role+`"]}`)
	if code := do(two, "GET", "/api/Job/Total", as, ""); code != 200 {
		t.Fatalf("total on the second instance: %d", code)
	}
	do(one, "POST", "/api/Role/"+role+"/Revoke", admin, `{"permission":"Job.Total"}`)
	for deadline := time.Now().Add(2 * time.Second); ; {
		if code := do(two, "GET", "/api/Job/Total", as, ""); code >= 400 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second instance still admits the revoked permission")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
