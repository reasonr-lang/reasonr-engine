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

const visibilityModel = `role admin

aggregate Role(std.Role<admin>)
  id uuid

@configurable
actor Employee(std.HasRoles<Role, admin>)
  id uuid

enum JobStatus
  open
  done

value JobRow
  jobId Job.Id
  status JobStatus

value Count
  n int

value JobOption
  jobId Job.Id
  label string

aggregate Job
  id uuid
  status JobStatus

  machine(status, [open: [done]])

  command(admin) Open()
    opened()

  @when(open)
  command(Employee) Close()
    closed()

  query(Employee) Board(pageReq PageRequest) page<JobRow>
    return [Job]
      .page(pageReq)
      .select(JobRow(jobId: id, status: status))

  query(Employee) Total() Count
    return Count(n: 0)

  @create
  command(Employee) Report()
    opened()

  @create
  command(Employee) Note(about Job.Id)
    opened()

  query(Employee) Find(text string?) list<JobOption>
    return [Job]
      .limit(50)
      .select(JobOption(jobId: id, label: "job"))

  event opened()
    status = open

  event closed()
    status = done

@title("Jobs")
screen Jobs
  Table(Job.Board)
    Columns
      status
    RowActions
      Button(Job.Close)

@title("Totals")
screen Totals
  Card(Job.Total)

@title("Report")
screen NewReport
  Form(Job.Report)

@title("Note")
screen NewNote
  Form(Job.Note)
    about(EntityPicker(search: Job.Find(text: text), key: jobId, label: label))

@title("Desk")
app(Employee) Desk
  Menu
    Jobs
    Totals
    NewReport
    NewNote
`

// TestVisibility: the app API hides what a configurable actor holds no
// permission for, in the menu and on a screen (compiler plan 0029), and a
// row action a @when guard does not admit in the row's state (plan 0031).
func TestVisibility(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(visibilityModel)}}, "m")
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
	const (
		role  = "11111111-1111-1111-1111-111111111111"
		emp   = "22222222-2222-2222-2222-222222222222"
		open  = "33333333-3333-3333-3333-333333333333"
		done  = "44444444-4444-4444-4444-444444444444"
		admin = "Test role=admin"
		as    = "Test actor=Employee:" + emp
	)
	do := func(method, path, who, body string) map[string]any {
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
		if resp.StatusCode >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}
	do("POST", "/api/Role/"+role+"/Define", admin, `{"roleName":"Clerk","rolePermissions":["Job.Board","Job.Close","Job.Note"],"roleScopes":[]}`)
	do("POST", "/api/Employee/"+emp+"/AssignRoles", admin, `{"assigned":["`+role+`"]}`)
	do("POST", "/api/Job/"+open+"/Open", admin, `{}`)
	do("POST", "/api/Job/"+done+"/Open", admin, `{}`)
	do("POST", "/api/Job/"+done+"/Close", as, `{}`)

	ui := mach.UI()
	menu := map[string]string{} // screen → menu node
	var walk func([]reasonr.UINode)
	walk = func(ns []reasonr.UINode) {
		for _, n := range ns {
			if n.To != nil {
				menu[n.To.Screen] = strconv.Itoa(n.ID)
			}
			walk(n.Children)
		}
	}
	walk(ui.App("Desk").Nodes)
	states := asMap(do("GET", "/app/Desk", as, "")["states"])
	if asMap(states[menu["Totals"]])["hidden"] != true || asMap(states[menu["Jobs"]])["hidden"] == true {
		t.Fatalf("menu: Totals is not permitted, Jobs is: %v (nodes %v)", states, menu)
	}
	// A form whose command the role does not hold is hidden too.
	if asMap(states[menu["NewReport"]])["hidden"] != true {
		t.Fatalf("menu: NewReport's command is not permitted: %v (nodes %v)", states, menu)
	}
	table := ui.Screen("Jobs").Nodes[0]
	button := ""
	var find func([]reasonr.UINode)
	find = func(ns []reasonr.UINode) {
		for _, n := range ns {
			if n.Bind != nil && n.Bind.Command {
				button = strconv.Itoa(n.ID)
			}
			find(n.Children)
		}
	}
	find(table.Children)
	st := asMap(asMap(do("GET", "/app/Desk/Jobs", as, "")["nodes"])[strconv.Itoa(table.ID)])
	vis, _ := asMap(st["rows"])[button].([]any)
	data, _ := asMap(st["data"])["items"].([]any)
	if len(vis) != 2 || len(data) != 2 {
		t.Fatalf("rows: %v", st)
	}
	for i, row := range data {
		if want := asMap(row)["status"] == "open"; vis[i] != want {
			t.Errorf("row %d (%v): Close visible %v, want %v", i, row, vis[i], want)
		}
	}
	// A picker searches for a role that may use its place: Job.Note, not
	// Job.Find; without the place's permission the search is forbidden.
	picker := ""
	var field func([]reasonr.UINode)
	field = func(ns []reasonr.UINode) {
		for _, n := range ns {
			if n.Kind == "field" && n.Field == "about" {
				picker = strconv.Itoa(n.ID)
			}
			field(n.Children)
		}
	}
	field(ui.Screen("NewNote").Nodes)
	search := "/app/Desk/NewNote/" + picker + "?param=search&args=" + `%7B%22text%22%3A%22%22%7D`
	if rows, _ := do("GET", search, as, "")["data"].([]any); len(rows) != 2 {
		t.Fatalf("the picker's search for a role with the place: %v", rows)
	}
	do("POST", "/api/Role/"+role+"/Revoke", admin, `{"permission":"Job.Note"}`)
	req, _ := http.NewRequest("GET", srv.URL+search, nil)
	req.Header.Set("Authorization", as)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("the picker's search without the place: %v %v", resp, err)
	}
	// Without the permission the action is hidden on the screen.
	do("POST", "/api/Role/"+role+"/Revoke", admin, `{"permission":"Job.Close"}`)
	if st := asMap(asMap(do("GET", "/app/Desk/Jobs", as, "")["nodes"])[button]); st["hidden"] != true {
		t.Errorf("Close without the permission: %v", st)
	}
}

const aclVisibilityAuth = `actor User
  id uuid
`

const aclVisibilityOrganization = `role admin

value RoleGrants
  permissions set<Permission>
  scopes set<Scope>

value Count
  n int

aggregate Role(std.Role<admin>)
  id uuid

@configurable
actor Employee(std.HasRoles<Role, admin>)
  id uuid

aggregate Job
  id uuid

  command(admin) Open()
    opened()

  command(Employee) Close()
    closed()

  query(Employee) Total() Count
    return Count(n: 0)

  query(Employee) Late() Count
    return Count(n: 0)

  event opened()

  event closed()

@title("Totals")
screen Totals
  Card(Job.Total)

@title("Late")
screen Late
  Card(Job.Late)
`

// TestVisibilityThroughACL: a user of another bounded context who acts as a
// configurable actor through an ACL (actor Employee = Auth.User) sees the
// app as that actor's permissions allow.
func TestVisibilityThroughACL(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{
		"contexts/Auth/user.rr":             {Data: []byte(aclVisibilityAuth)},
		"contexts/Organization/employee.rr": {Data: []byte(aclVisibilityOrganization)},
		"contexts/Organization/auth.acl.rr": {Data: []byte("acl Auth\n  actor Employee = Auth.User\n")},
		"apps/Desk/app.rr":                  {Data: []byte("@title(\"Desk\")\napp(Auth.User) Desk\n  Menu\n    Totals\n    Late\n")},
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
	const (
		role  = "11111111-1111-1111-1111-111111111111"
		user  = "22222222-2222-2222-2222-222222222222"
		admin = "Test role=admin"
		as    = "Test actor=Auth.User:" + user
	)
	do := func(method, path, who, body string) map[string]any {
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
		if resp.StatusCode >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}
	do("POST", "/api/Organization.Role/"+role+"/Define", admin, `{"roleName":"Clerk","rolePermissions":["Organization.Job.Total"],"roleScopes":[]}`)
	do("POST", "/api/Organization.Employee/"+user+"/AssignRoles", admin, `{"assigned":["`+role+`"]}`)

	menu := map[string]string{} // screen → menu node
	var walk func([]reasonr.UINode)
	walk = func(ns []reasonr.UINode) {
		for _, n := range ns {
			if n.To != nil {
				menu[n.To.Screen] = strconv.Itoa(n.ID)
			}
			walk(n.Children)
		}
	}
	walk(mach.UI().App("Desk").Nodes)
	states := asMap(do("GET", "/app/Desk", as, "")["states"])
	if asMap(states[menu["Organization.Late"]])["hidden"] != true || asMap(states[menu["Organization.Totals"]])["hidden"] == true {
		t.Fatalf("menu: Late is not permitted, Totals is: %v (nodes %v)", states, menu)
	}
}
