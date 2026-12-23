package appapi_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/appapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/telemetry"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

type catalog map[*reasonr.Schema]*reasonr.Model

func (c catalog) UI(sc *reasonr.Schema) *reasonr.Model { return c[sc] }

// counting is an executor that counts queries.
type counting struct {
	kind.Executor
	queries atomic.Int32
	// fail is the queries' error, nil — none.
	fail error
}

func (c *counting) Query(ctx context.Context, r *kind.QueryRequest) (*reasonr.QueryOutcome, error) {
	c.queries.Add(1)
	if c.fail != nil {
		return nil, c.fail
	}
	return c.Executor.Query(ctx, r)
}

type env struct {
	t     *testing.T
	srv   *httptest.Server
	ui    *reasonr.UI
	m     *reasonr.Model
	x     *counting
	prom  *telemetry.Prometheus
	store *memory.Store
}

func newEnv(t *testing.T) *env { return newEnvWith(t, appapi.Options{}) }

// newEnvWith is the taxi app API with options; the catalog is the model's.
func newEnvWith(t *testing.T, opts appapi.Options) *env { return newEnvOf(t, "taxi", opts) }

// newEnvOf is the app API of a test model.
func newEnvOf(t *testing.T, model string, opts appapi.Options) *env {
	t.Helper()
	mach, err := reasonr.Build(testmodels.Dir(model), reasonr.Options{Test: true})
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
	x := &counting{Executor: k}
	cat := catalog{mach.Schema(): mach}
	app := func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
		o := opts
		o.Catalog = cat
		return appapi.New(x, deps, o).Handler()
	}
	prom := telemetry.NewPrometheus()
	deps := ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}},
		ActAs: &auth.Impersonation{Catalog: programs, Roles: []string{"admin"}}, Metrics: prom}
	s := httpapi.New(x, deps,
		httpapi.Options{AllPublic: true, Handlers: map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": app, "/ui/": app}})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, ui: mach.UI(), m: mach, x: x, prom: prom, store: store}
}

type response struct {
	model  string // the Reasonr-Model header
	status int
	body   map[string]any
	raw    string
}

func (e *env) do(method, path, who, body string) response {
	e.t.Helper()
	return e.doAs(method, path, who, "", body)
}

// doAs is a request of who acting as actAs (X-Reasonr-Act-As); "" — themselves.
func (e *env) doAs(method, path, who, actAs, body string) response {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if who != "" {
		req.Header.Set("Authorization", who)
	}
	if actAs != "" {
		req.Header.Set(ports.ActAsHeader, actAs)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	r := response{status: resp.StatusCode, raw: string(raw), model: resp.Header.Get(appapi.ModelHeader)}
	_ = json.Unmarshal(raw, &r.body)
	return r
}

func (e *env) ok(r response) response {
	e.t.Helper()
	if r.status != http.StatusOK {
		e.t.Fatalf("response %d: %s", r.status, r.raw)
	}
	return r
}

// nodes are the node states in screen data.
func nodes(r response) map[string]any {
	n, _ := r.body["nodes"].(map[string]any)
	return n
}

const (
	c1 = "00000000-0000-0000-0000-0000000000c1"
	o1 = "00000000-0000-0000-0000-0000000000a1"
	s1 = "00000000-0000-0000-0000-0000000000e1"
)

var (
	customer = "Test actor=Customer:" + c1
	adminS   = "Test actor=Staff:" + s1 + ", role=admin"
	support  = "Test actor=Staff:" + s1 + ", role=support"
	staff    = "Test actor=Staff:" + s1
)

const ride = `{"from":{"lat":55.75,"lon":37.62},"to":{"lat":55.8,"lon":37.6},"distanceKm":10}`

// placeID is the node number of an app place on a screen.
func (e *env) placeID(app, place string) string {
	for _, p := range e.ui.App(app).Places {
		if p.Name == place {
			return itoa(p.Node)
		}
	}
	e.t.Fatalf("no place %s", place)
	return ""
}

func itoa(n int) string { return strconv.Itoa(n) }

func (e *env) order() {
	e.t.Helper()
	e.ok(e.do("POST", "/api/Customer/"+c1+"/SignUp", customer, `{"phoneNumber":"+79990000001"}`))
	e.ok(e.do("POST", "/api/Customer/"+c1+"/OrderTaxi", customer, `{"orderId":"`+o1+`","orderRoute":`+ride+`,"requestedClass":"economy"}`))
}

// TestManifestAndScreens: the manifest and screen descriptions by hash;
// only the app's actors and roles are admitted to it.
func TestManifestAndScreens(t *testing.T) {
	e := newEnv(t)
	if r := e.do("GET", "/app/Admin", "", ""); r.status != http.StatusUnauthorized {
		t.Errorf("without sign-in: %d", r.status)
	}
	if r := e.do("GET", "/app/Admin", customer, ""); r.status != http.StatusForbidden {
		t.Errorf("a customer in the admin app: %d", r.status)
	}
	if r := e.do("GET", "/app/Nope", adminS, ""); r.status != http.StatusNotFound {
		t.Errorf("no app: %d", r.status)
	}
	m := e.ok(e.do("GET", "/app/Admin", adminS, ""))
	screens, _ := m.body["screens"].(map[string]any)
	hash, _ := screens["Ordering.AdminOrder"].(string)
	if hash == "" || m.body["title"] != "Admin" {
		t.Fatalf("manifest: %s", m.raw)
	}
	d := e.ok(e.do("GET", "/app/Admin/screens/AdminOrder."+hash+".json", adminS, ""))
	if d.body["title"] != "Order" {
		t.Errorf("description: %s", d.raw)
	}
	if r := e.do("GET", "/app/Admin/screens/AdminOrder.0000.json", adminS, ""); r.status != http.StatusNotFound {
		t.Errorf("an old hash: %d", r.status)
	}
	if r := e.do("GET", "/app/Admin/screens/Shift."+hash+".json", adminS, ""); r.status != http.StatusNotFound {
		t.Errorf("a screen of another app: %d", r.status)
	}
	if en := e.ok(e.do("GET", "/app/Admin?lang=de", adminS, "")); en.body["lang"] != "de" {
		t.Errorf("language: %s", en.raw)
	}
	// No test mode and no OIDC; the portal is there for those who act as others.
	if r := e.ok(e.do("GET", "/app/_login", "", "")); r.raw != `{"portal":true}` {
		t.Errorf("_login: %s", r.raw)
	}
	if r := e.ok(e.do("GET", "/app/Admin/openapi.json", adminS, "")); !strings.Contains(r.raw, "Admin.AdminOrder:Order.Edit") {
		t.Errorf("the app OpenAPI: %.200s", r.raw)
	}
}

// TestScreenData: screen data in one request, by role; a node whose method
// is not accessible is hidden and its nested queries do not run; the
// server evaluates if.
func TestScreenData(t *testing.T) {
	e := newEnv(t)
	e.order()
	card := e.placeID("Admin", "Admin.AdminOrder:Order.Details")
	edit := e.placeID("Admin", "Admin.AdminOrder:Order.Edit")
	for _, who := range []string{adminS, support} {
		r := e.ok(e.do("GET", "/app/Admin/AdminOrder?orderId="+o1, who, ""))
		st, _ := nodes(r)[card].(map[string]any)
		data, _ := st["data"].(map[string]any)
		if data["status"] != "searching" || data["requestedClass"] != "economy" {
			t.Fatalf("%s: card data: %s", who, r.raw)
		}
		if es, _ := nodes(r)[edit].(map[string]any); es != nil && es["hidden"] == true {
			t.Errorf("%s: Edit is hidden with status == searching: %s", who, r.raw)
		}
	}
	// The parameters come back as their types read them.
	if ps, _ := e.ok(e.do("GET", "/app/Admin/AdminOrder?orderId="+o1, adminS, "")).body["params"].(map[string]any); ps["orderId"] != o1 {
		t.Errorf("screen parameters: %v", ps)
	}
	before := e.x.queries.Load()
	r := e.ok(e.do("GET", "/app/Admin/AdminOrder?orderId="+o1, staff, ""))
	if st, _ := nodes(r)[card].(map[string]any); st["hidden"] != true {
		t.Errorf("staff without a role see the card: %s", r.raw)
	}
	if n := e.x.queries.Load() - before; n != 0 {
		t.Errorf("a hidden node ran %d queries", n)
	}
	if r := e.do("GET", "/app/Admin/AdminOrder", adminS, ""); r.status != http.StatusBadRequest {
		t.Errorf("without a screen parameter: %d %s", r.status, r.raw)
	}
	// Table rows: the visibility of Confirm by the status of each row.
	list := e.ok(e.do("GET", "/app/Admin/AdminOrders", adminS, ""))
	table := e.placeID("Admin", "Admin.AdminOrders:Order.List")
	cancel := e.placeID("Admin", "Admin.AdminOrders:Order.Cancel")
	st, _ := nodes(list)[table].(map[string]any)
	rows, _ := st["rows"].(map[string]any)
	vis, _ := rows[cancel].([]any)
	if len(vis) != 1 || vis[0] != true {
		t.Errorf("rows: %s", list.raw)
	}
	// After cancelling, the if condition hides Edit on the card and Confirm in the row.
	e.ok(e.do("POST", "/api/Order/"+o1+"/Cancel", adminS, `{"reason":"test"}`))
	r = e.ok(e.do("GET", "/app/Admin/AdminOrder?orderId="+o1, adminS, ""))
	if es, _ := nodes(r)[edit].(map[string]any); es == nil || es["hidden"] != true {
		t.Errorf("Edit is visible for a cancelled order: %s", r.raw)
	}
	q := url.QueryEscape(`{"wanted":"cancelled","pageReq":{"size":20,"cursor":null}}`)
	page := e.ok(e.do("GET", "/app/Admin/AdminOrders/"+table+"?args="+q, adminS, ""))
	rows, _ = page.body["rows"].(map[string]any)
	if vis, _ := rows[cancel].([]any); len(vis) != 1 || vis[0] != false {
		t.Errorf("Confirm in the row of a cancelled order: %s", page.raw)
	}
	// A numbered page: its total, and the rows as for the cursor's page.
	q = url.QueryEscape(`{"wanted":"cancelled","pageReq":{"size":20,"cursor":null,"number":1}}`)
	page = e.ok(e.do("GET", "/app/Admin/AdminOrders/"+table+"?args="+q, adminS, ""))
	if data, _ := page.body["data"].(map[string]any); data["total"] != float64(1) || data["next"] != nil {
		t.Errorf("numbered page: %s", page.raw)
	}
	rows, _ = page.body["rows"].(map[string]any)
	if vis, _ := rows[cancel].([]any); len(vis) != 1 || vis[0] != false {
		t.Errorf("Confirm in the row of a numbered page: %s", page.raw)
	}
}

// TestPlaces: a place's command and query; a method that is not among the
// app's places cannot be called through the app API.
func TestPlaces(t *testing.T) {
	e := newEnv(t)
	e.order()
	edit := e.placeID("Admin", "Admin.AdminOrder:Order.Edit")
	r := e.ok(e.do("POST", "/app/Admin/AdminOrder/"+edit, adminS, `{"target":"`+o1+`","args":{"orderRoute":`+ride+`,"requestedClass":"comfort"}}`))
	if r.body["status"] != "accepted" {
		t.Fatalf("Edit: %s", r.raw)
	}
	after, _ := r.body["position"].(string)
	data := e.ok(e.do("GET", "/app/Admin/AdminOrder?orderId="+o1+"&after="+after, adminS, ""))
	card := e.placeID("Admin", "Admin.AdminOrder:Order.Details")
	if st, _ := nodes(data)[card].(map[string]any); st["data"].(map[string]any)["requestedClass"] != "comfort" {
		t.Errorf("after Edit: %s", data.raw)
	}
	// A node key instead of the number.
	if r := e.do("POST", "/app/Admin/AdminOrder/Order.Edit", adminS, `{"target":"`+o1+`","args":{"orderRoute":`+ride+`,"requestedClass":"comfort"}}`); r.status != http.StatusOK {
		t.Errorf("by key: %d %s", r.status, r.raw)
	}
	// A business error — as in the model API.
	// A rejected command is an answer the form shows, not a failed request.
	if r := e.do("POST", "/app/Admin/AdminOrder/"+edit, adminS, `{"target":"`+o1+`","args":{"orderRoute":`+ride+`}}`); r.status != http.StatusOK ||
		!strings.Contains(r.raw, `"status":"rejected"`) || !strings.Contains(r.raw, `"path":"requestedClass"`) {
		t.Errorf("without an argument: %d %s", r.status, r.raw)
	}
	// Not a place: the card is a query, a POST to it is 404; no node; another app's screen.
	if r := e.do("POST", "/app/Admin/AdminOrder/"+e.placeID("Admin", "Admin.AdminOrder:Order.Details"), adminS, `{}`); r.status != http.StatusNotFound {
		t.Errorf("POST to a query: %d", r.status)
	}
	if r := e.do("POST", "/app/Admin/AdminOrder/999", adminS, `{}`); r.status != http.StatusNotFound {
		t.Errorf("no node: %d", r.status)
	}
	if r := e.do("POST", "/app/Admin/Shift/1", adminS, `{}`); r.status != http.StatusNotFound {
		t.Errorf("a screen of another app: %d", r.status)
	}
	// A place query: the next page with a filter.
	list := e.placeID("Admin", "Admin.AdminOrders:Order.List")
	q := url.QueryEscape(`{"wanted":"searching","pageReq":{"size":1,"cursor":null}}`)
	page := e.ok(e.do("GET", "/app/Admin/AdminOrders/"+list+"?args="+q, adminS, ""))
	items, _ := page.body["data"].(map[string]any)["items"].([]any)
	if len(items) != 1 {
		t.Errorf("page: %s", page.raw)
	}
	// A primitive's query parameter: search of the EntityPicker of field customer.
	picker := ""
	for _, n := range e.ui.Screen("AdminNewOrder").Nodes[0].Children {
		if n.Field == "customer" {
			picker = itoa(n.ID)
		}
	}
	found := e.ok(e.do("GET", "/app/Admin/AdminNewOrder/"+picker+"?param=search&args="+url.QueryEscape(`{"phoneNumber":"+79990000001"}`), adminS, ""))
	if rows, _ := found.body["data"].([]any); len(rows) != 1 {
		t.Errorf("customer search: %s", found.raw)
	}
}

// TestUsageMarks: a screen the app API opens and a place it calls are used
// (compiler plan 0057, T3); the others are not.
func TestUsageMarks(t *testing.T) {
	e := newEnv(t)
	u := e.m.EnableUsage()
	e.order()
	edit := e.placeID("Admin", "Admin.AdminOrder:Order.Edit")
	e.ok(e.do("GET", "/app/Admin/AdminOrder?orderId="+o1, adminS, ""))
	e.ok(e.do("POST", "/app/Admin/AdminOrder/"+edit, adminS, `{"target":"`+o1+`","args":{"orderRoute":`+ride+`,"requestedClass":"comfort"}}`))
	bits := u.Take()
	used := map[string]bool{}
	for i, x := range u.Units() {
		if x.Kind == "screen" || x.Kind == "place" {
			used[x.Kind+" "+x.Name] = bits[i/8]&(1<<(i%8)) != 0
		}
	}
	for name, want := range map[string]bool{"screen Admin.Ordering.AdminOrder": true, "place Admin.AdminOrder:Order.Edit": true,
		"screen Admin.Ordering.AdminOrders": false, "place Admin.AdminOrder:Order.Details": false} {
		if got, ok := used[name]; !ok || got != want {
			t.Errorf("%s: used %v (a unit: %v), want %v", name, got, ok, want)
		}
	}
}

// TestReceipts: an app with receipts says so in its manifest and takes a
// batch of them; without, the route is not there (pilot plan F16).
func TestReceipts(t *testing.T) {
	e := newEnvWith(t, appapi.Options{Receipts: true})
	if m := e.ok(e.do("GET", "/app/Admin", adminS, "")); m.body["receipts"] != true {
		t.Fatalf("the manifest does not ask for receipts: %v", m.body["receipts"])
	}
	batch := `{"receipts":[{"kind":"screen","name":"Ordering.AdminOrders"},{"kind":"error","name":"cannotCancel"}]}`
	if r := e.do("POST", "/app/Admin/_receipts", adminS, batch); r.status != http.StatusNoContent {
		t.Fatalf("a batch: %d %s", r.status, r.raw)
	}
	// The screens' counts and times (compiler plan 0048, O4); a name the
	// app does not have is not counted.
	batch = `{"receipts":[{"kind":"screen","name":"Ordering.AdminOrders","ms":120},{"kind":"failed","name":"Ordering.AdminOrders"},` +
		`{"kind":"crash","name":"app"},{"kind":"failed","name":"+79990000000"}]}`
	if r := e.do("POST", "/app/Admin/_receipts", adminS, batch); r.status != http.StatusNoContent {
		t.Fatalf("a batch: %d %s", r.status, r.raw)
	}
	m := string(e.prom.Write())
	for _, want := range []string{`reasonr_ui_receipts_total{app="Admin",kind="screen",name="Ordering.AdminOrders"} 2`,
		`reasonr_ui_receipts_total{app="Admin",kind="failed",name="Ordering.AdminOrders"} 1`,
		`reasonr_ui_receipts_total{app="Admin",kind="crash",name="app"} 1`,
		`reasonr_ui_first_data_seconds_count{app="Admin",name="Ordering.AdminOrders"} 1`} {
		if !strings.Contains(m, want) {
			t.Errorf("no %s", want)
		}
	}
	if strings.Contains(m, "+7999") {
		t.Errorf("a value the app does not name is a label")
	}
	if r := e.do("POST", "/app/Admin/_receipts", adminS, `{"receipts":`); r.status != http.StatusBadRequest {
		t.Fatalf("a broken batch: %d", r.status)
	}
	if r := newEnv(t).do("POST", "/app/Admin/_receipts", adminS, batch); r.status != http.StatusNotFound {
		t.Fatalf("receipts off: %d", r.status)
	}
}

// TestThemes: the manifest carries the brand of the tenant's app (compiler
// plan 0053, U3), its map style in place of ui.map's.
func TestThemes(t *testing.T) {
	themes := map[string]*reasonr.Theme{
		"fareline": {Name: "fareline", Tokens: map[string]string{"primary": "#2f6fed"}},
		"lonestar": {Name: "lonestar", Tokens: map[string]string{"primary": "#b3261e", "radius": "2"}, MapStyle: "/brand/lonestar.json"},
	}
	e := newEnvWith(t, appapi.Options{Themes: themes, Theme: map[string]string{"": "fareline"}})
	m := e.ok(e.do("GET", "/app/Admin", adminS, ""))
	if th, _ := m.body["theme"].(map[string]any); th["name"] != "fareline" {
		t.Errorf("the apps' theme: %s", m.raw)
	}
	e = newEnvWith(t, appapi.Options{Themes: themes, Theme: map[string]string{"": "fareline"},
		TenantThemes: map[string]map[string]string{string(port.DefaultTenant): {"Admin": "lonestar"}}})
	m = e.ok(e.do("GET", "/app/Admin", adminS, ""))
	th, _ := m.body["theme"].(map[string]any)
	mp, _ := m.body["map"].(map[string]any)
	if th["name"] != "lonestar" || mp["style"] != "/brand/lonestar.json" || mp["tiles"] != nil {
		t.Errorf("the tenant's theme: %s", m.raw)
	}
	plain := newEnv(t)
	if m := plain.ok(plain.do("GET", "/app/Admin", adminS, "")); m.body["theme"] != nil {
		t.Errorf("no themes: %s", m.raw)
	}
}

// TestWebManifest: an app installs as its own (compiler plan 0053, U4):
// its manifest before sign-in, in the brand's colours; its pages link it.
func TestWebManifest(t *testing.T) {
	themes := map[string]*reasonr.Theme{"lonestar": {Name: "lonestar", Tokens: map[string]string{"primary": "#b3261e", "background": "#faf6f0"}, Logo: "/brand/lonestar.png"}}
	page := `<html><head><link rel="manifest" href="/ui/manifest.webmanifest" /></head></html>`
	e := newEnvWith(t, appapi.Options{Themes: themes, Theme: map[string]string{"Admin": "lonestar"}, Bundle: fstest.MapFS{"index.html": {Data: []byte(page)}}})
	m := e.ok(e.do("GET", "/ui/Admin/manifest.webmanifest", "", ""))
	icons, _ := m.body["icons"].([]any)
	if m.body["name"] != "Admin" || m.body["start_url"] != "/ui/Admin/" || m.body["scope"] != "/ui/Admin/" || m.body["theme_color"] != "#b3261e" ||
		m.body["background_color"] != "#faf6f0" || len(icons) != 1 || icons[0].(map[string]any)["src"] != "/brand/lonestar.png" {
		t.Errorf("the manifest: %s", m.raw)
	}
	resp, err := http.Get(e.srv.URL + "/ui/Admin/Ordering.AdminOrders")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `href="/ui/Admin/manifest.webmanifest"`) {
		t.Errorf("the app's page: %s", body)
	}
	if r := e.do("GET", "/ui/Nope/manifest.webmanifest", "", ""); strings.Contains(r.raw, "start_url") {
		t.Errorf("no app: %s", r.raw)
	}
}
