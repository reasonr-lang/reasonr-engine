package appapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

const sectionsProfile = `role admin
role support

value Me
  name string

aggregate Person
  id uuid
  name string

  @mcp(hidden)
  query(admin) Mine() Me
    return Me(name: "Ann")

@title("Profile")
screen Profile in Settings(order: 10)
  Card(Person.Mine)
`

const sectionsKeys = `value Keys
  count int

aggregate Key
  id uuid

  @mcp(hidden)
  query(support) Count() Keys
    return Keys(count: 2)

@title("Keys")
screen ApiKeys in Settings(order: 20)
  Card(Key.Count)
`

// TestSectionMembers: a section's members the caller may run nothing of
// are not among its tabs (compiler plan 0066): the menu item and a
// member's frame say which members the caller sees.
func TestSectionMembers(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{
		"sections/settings.rr":      {Data: []byte("@title(\"Settings\")\nsection Settings\n")},
		"contexts/People/person.rr": {Data: []byte(sectionsProfile)},
		"contexts/Access/keys.rr":   {Data: []byte(sectionsKeys)},
		"apps/Console/app.rr":       {Data: []byte("app(admin, support) Console\n  Menu\n    Settings\n")},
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
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: memory.NewHub(false), Clock: memory.NewClock(memory.DefaultNow)})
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
	get := func(path, who string) map[string]json.RawMessage {
		t.Helper()
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Authorization", who)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s: %d %s", path, resp.StatusCode, raw)
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	members := func(states json.RawMessage, node string) string {
		var m map[string]struct {
			Hidden  bool   `json:"hidden"`
			Members []bool `json:"members"`
		}
		_ = json.Unmarshal(states, &m)
		st := m[node]
		b, _ := json.Marshal(st)
		return string(b)
	}
	// The support sees only the keys: the menu item stays, with the keys.
	man := get("/app/Console", "Test role=support")
	if got := members(man["states"], "2"); !strings.Contains(got, `"members":[false,true]`) || strings.Contains(got, `"hidden":true`) {
		t.Errorf("the menu item for the support: %s", got)
	}
	// A member's frame, node 1, says the same.
	data := get("/app/Console/Access.ApiKeys", "Test role=support")
	if got := members(data["nodes"], "1"); !strings.Contains(got, `"members":[false,true]`) {
		t.Errorf("the frame for the support: %s", got)
	}
	// The admin sees the profile only.
	data = get("/app/Console/People.Profile", "Test role=admin")
	if got := members(data["nodes"], "1"); !strings.Contains(got, `"members":[true,false]`) {
		t.Errorf("the frame for the admin: %s", got)
	}
}
