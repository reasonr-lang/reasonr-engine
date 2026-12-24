// Package appapi is the app API (RFC §31.4, §22): what the platform runtime
// works with. The manifest and screen descriptions, screen data in one
// request, place queries and commands — only those the app has, the web
// runtime build. The model is not in the API: everything the runtime needs
// is in the screen descriptions; methods are called through the executor,
// as in the model API.
package appapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/livehub"
	"github.com/reasonr-lang/reasonr-engine/internal/filelink"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/internal/streams"
	"github.com/reasonr-lang/reasonr-engine/internal/testwatch"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/telemetry"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/training"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Options are the app API settings.
type Options struct {
	Catalog ports.UICatalog
	// Training gives the person's training tenant for a tour whose steps
	// act (compiler plan 0059, R3): POST /app/{app}/_training; nil — none.
	Training func(ctx context.Context, home port.Tenant, person, scenario string) (port.Tenant, error)
	// FileLinks signs the links of the files a screen shows (compiler plan
	// 0028); nil — files have no links.
	FileLinks *filelink.Links
	// Receipts: the runtime sends what reached the user to
	// POST /app/{app}/_receipts, counted in reasonr_ui_receipts_total
	// (ingress.ui.receipts; on in test mode).
	Receipts bool
	// Test is the engine's test mode: "sign in as".
	Test bool
	// Assistant: the apps' assistant is at POST /assistant (compiler plan
	// 0045, T4): the runtime shows its chat.
	Assistant bool
	// Demo holds the tenants with demo: true (RFC §27.5): the test sign-in
	// and the sign-in portal work in them on a production server.
	Demo map[string]bool
	// Reader reads the main store: the sign-in portal lists the actors of
	// a type with it; nil — the portal lists no one.
	Reader kind.Reader
	// Dir is the runtime build directory (ingress.ui.dir); "" — Bundle, or
	// the default bundle a binary links (registry.RegisterUIBundle).
	Dir    string
	Bundle fs.FS
	// Proxy is the address of a runtime dev server (ingress.ui.proxy,
	// reasonrd dev --ui http://localhost:5173): /ui/ is proxied to it
	// instead of Dir and Bundle; "" — none.
	Proxy string
	// OIDC is sign-in through OIDC (ingress.ui.auth.oidc); nil — not configured.
	OIDC *OIDC
	// Session: the engine signs people in and keeps their session
	// (ingress.ui.auth.session, /auth/…): the runtime goes to /auth/login.
	Session bool
	// Map is the tile source of Map primitives (ingress.ui.map, plan 0033);
	// nil — OpenStreetMap's tiles (DefaultMap).
	Map *reasonr.MapTiles
	// Themes are the brands (ingress.ui.themes, compiler plan 0053, U3) by
	// name; Theme the app's ("" — every app's) when its tenant names none
	// in TenantThemes (tenants.<t>.theme), by tenant and app.
	Themes map[string]*reasonr.Theme
	// PushKey is the VAPID public key the browsers subscribe with
	// (ingress.ui.push_key, compiler plan 0053, U4); the manifest carries it.
	PushKey      string
	Theme        map[string]string
	TenantThemes map[string]map[string]string
	// MaxBody is the largest request body; 0 — 1 MB.
	MaxBody int64
	// Now is the clock for layout expressions; nil — time.Now.
	Now func() time.Time
	// Watch keeps the commands places send in test mode, for the manual
	// test driver (plan 0036), and the identifiers its tests chose for
	// create commands; nil — not kept.
	Watch *testwatch.Journal
	// Live streams live screens (compiler plan 0049, T4): their data again
	// as patches whenever a change touches what their live nodes read;
	// Live.Changes nil — the runtime rereads the screen on change signals.
	Live livehub.Options
}

// DefaultMap is OpenStreetMap's tile server: fit for development and small
// loads under its usage policy; production sets ingress.ui.map.
var DefaultMap = &reasonr.MapTiles{Tiles: "https://tile.openstreetmap.org/{z}/{x}/{y}.png", Attribution: "© OpenStreetMap contributors"}

// OIDC holds the sign-in settings: authorization code and PKCE.
type OIDC struct {
	Issuer   string   `json:"issuer"`
	ClientID string   `json:"clientId"`
	Scopes   []string `json:"scopes,omitempty"`
}

// Server is the app API over an executor.
type Server struct {
	receipts  port.Counter   // UI receipts (F16); nil without metrics
	firstData port.Histogram // the screens' time to their first data (compiler plan 0048, O4)
	x         kind.Executor
	auth      ports.Authenticator
	// impersonator lets a caller act as an actor; nil — no one may.
	impersonator ports.Impersonator
	// streams pass the external systems' streams (compiler plan 0065).
	streams *streams.Hub
	log     *slog.Logger
	opts    Options

	mu     sync.Mutex
	codecs map[*reasonr.Schema]*codecs.Values
	views  map[viewKey]*view // screen descriptions in JSON
	lives  *livehub.Hub      // live screens; nil — none
}

type viewKey struct {
	ui                *reasonr.UI
	app, screen, lang string
}

// New returns the app API of the executor x.
func New(x kind.Executor, deps ports.EdgeDeps, opts Options) *Server {
	if opts.MaxBody == 0 {
		opts.MaxBody = 1 << 20
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{x: x, auth: deps.Auth, impersonator: deps.ActAs, log: deps.Logger, opts: opts,
		codecs: map[*reasonr.Schema]*codecs.Values{}, views: map[viewKey]*view{}, streams: deps.Streams}
	if s.log == nil {
		s.log = telemetry.Discard()
	}
	if opts.Live.Changes != nil {
		s.lives = livehub.New(opts.Live)
	}
	if deps.Metrics != nil {
		s.receipts = obs.CounterOf(deps.Metrics, obs.ScreensTotal)
		s.firstData = obs.HistogramOf(deps.Metrics, obs.ScreenSeconds)
	}
	return s
}

// Handler returns the /app/ and /ui/ handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /app/_login", s.login)
	mux.HandleFunc("GET /app/_portal", s.portal)
	mux.HandleFunc("GET /app/_portal/actors", s.portalActorsPage)
	mux.HandleFunc("GET /app/{app}", s.withApp(s.manifest))
	mux.HandleFunc("POST /app/{app}/_receipts", s.withApp(s.receive))
	mux.HandleFunc("POST /app/{app}/_training", s.withApp(s.training))
	mux.HandleFunc("GET /app/{app}/screens/{file}", s.withApp(s.screen))
	mux.HandleFunc("GET /app/{app}/openapi.json", s.withApp(s.openapi))
	mux.HandleFunc("GET /app/{app}/_streams/{system}/{stream}", s.withApp(s.streamWatch))
	mux.HandleFunc("GET /app/{app}/{screen}", s.withApp(s.data))
	mux.HandleFunc("GET /app/{app}/{screen}/{node}", s.withApp(s.placeQuery))
	mux.HandleFunc("POST /app/{app}/{screen}/{node}", s.withApp(s.placeCommand))
	mux.Handle("GET /ui/", s.static())
	return mux
}

// login is GET /app/_login: how to sign in (before authentication): test
// mode "sign in as" or OIDC, and whether the sign-in portal is there
// (/app/_portal): in test mode, with demo tenants, and for those who may
// act as others.
func (s *Server) login(w http.ResponseWriter, _ *http.Request) {
	body := struct {
		Test    bool     `json:"test,omitempty"`
		OIDC    *OIDC    `json:"oidc,omitempty"`
		Session bool     `json:"session,omitempty"`
		Portal  bool     `json:"portal,omitempty"`
		Demo    []string `json:"demo,omitempty"` // the demo tenants: the test sign-in works there
		// Assistant: the chat with the apps' assistant (POST /assistant).
		Assistant bool `json:"assistant,omitempty"`
		// Training: a tour that acts plays in the person's training tenant
		// (POST /app/{app}/_training).
		Training bool `json:"training,omitempty"`
	}{Training: s.opts.Training != nil, Test: s.opts.Test, OIDC: s.opts.OIDC, Session: s.opts.Session, Portal: s.opts.Test || len(s.opts.Demo) > 0 || s.impersonator != nil,
		Assistant: s.opts.Assistant}
	for t := range s.opts.Demo {
		body.Demo = append(body.Demo, t)
	}
	slices.Sort(body.Demo)
	data, _ := json.Marshal(body)
	writeJSON(w, http.StatusOK, data)
}

// req is a request to an app after authentication.
type req struct {
	tenant port.Tenant
	caller reasonr.Caller
	sc     *reasonr.Schema
	codec  *codecs.Values
	model  *reasonr.Model
	app    *reasonr.UIApp
	a      *reasonr.Arena
	acting string         // the caller acting as caller (X-Reasonr-Act-As); "" — none
	by     reasonr.Caller // the real caller when acting
}

// withApp authenticates the caller, finds the model and the app and checks
// that the caller is admitted to it.
// ModelHeader names the model every app API answer comes from.
const ModelHeader = "Reasonr-Model"

func (s *Server) withApp(h func(w http.ResponseWriter, r *http.Request, q *req)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := reasonr.GetArena()
		defer reasonr.PutArena(a)
		q := &req{a: a}
		// The runtime's traceparent and the app's screen go with the call's
		// span (compiler plan 0048, §4).
		ctx := obs.FromHeader(r.Context(), r.Header.Get("traceparent"))
		r = r.WithContext(obs.WithOrigin(ctx, r.PathValue("app"), r.PathValue("screen")))
		hdr := r.Header.Get("Authorization")
		if hdr == "" || s.auth == nil {
			unauthorized(w, "no credentials")
			return
		}
		cred := auth.ParseAuthorization(hdr)
		cred.Tenant = port.Tenant(r.Header.Get("X-Reasonr-Tenant"))
		var err error
		if q.tenant, q.caller, err = s.auth.Authenticate(r.Context(), cred, a); err != nil {
			if errors.Is(err, ports.ErrForbidden) {
				http.Error(w, err.Error(), http.StatusForbidden)
			} else {
				unauthorized(w, err.Error())
			}
			return
		}
		q.caller.Zone = auth.Zone(r.Header.Get(auth.ZoneHeader))
		if q.sc, err = s.x.Schema(q.tenant); err != nil {
			unauthorized(w, err.Error())
			return
		}
		if s.opts.Catalog != nil {
			q.model = s.opts.Catalog.UI(q.sc)
		}
		if q.model == nil || q.model.UI().App(r.PathValue("app")) == nil {
			http.NotFound(w, r)
			return
		}
		q.app = q.model.UI().App(r.PathValue("app"))
		// The model the answer comes from: an app that sees it change (a
		// rollout, compiler plan 0046) takes the new one at its next screen.
		w.Header().Set(ModelHeader, q.model.SourceHash())
		if actAs := r.Header.Get(ports.ActAsHeader); actAs != "" && !s.actAs(w, r, q, actAs) {
			return
		}
		if !enters(q.sc, q.app, q.caller) {
			http.Error(w, "the caller is not admitted to app "+q.app.Name, http.StatusForbidden)
			return
		}
		if fx, ok := s.x.(ports.FeatureExecutor); ok && fx.Features() != nil {
			q.caller.Features = fx.Features().Features(q.tenant, q.sc, &q.caller, a)
		}
		q.codec = s.codec(q.sc)
		if l := s.opts.FileLinks; l != nil {
			tenant := q.tenant
			q.codec = q.codec.WithFileURL(func(id string) string { return l.URL(tenant, id) })
		}
		h(w, r, q)
	}
}

// actAs makes the caller the actor it acts as (X-Reasonr-Act-As): Type:id,
// or a bare id of the app's first actor type. On an error it answers
// itself and returns false.
func (s *Server) actAs(w http.ResponseWriter, r *http.Request, q *req, actor string) bool {
	if s.impersonator == nil {
		http.Error(w, ports.ActAsHeader+": acting as another actor is off", http.StatusForbidden)
		return false
	}
	if !strings.Contains(actor, ":") {
		typ := q.app.Me
		if typ == "" && len(q.app.Actors) > 0 {
			typ = q.app.Actors[0]
		}
		actor = typ + ":" + actor
	}
	by := q.caller
	c, err := s.impersonator.ActAs(r.Context(), q.tenant, by, actor, q.a)
	if err != nil {
		if errors.Is(err, ports.ErrForbidden) {
			http.Error(w, err.Error(), http.StatusForbidden)
		} else {
			unauthorized(w, err.Error())
		}
		return false
	}
	q.caller, q.acting, q.by = c, auth.CallerText(q.a, by), by
	return true
}

// enters reports whether the caller is admitted to the app: an actor type
// or a role from app(…) (RFC §22.6).
func enters(sc *reasonr.Schema, app *reasonr.UIApp, c reasonr.Caller) bool {
	if c.Actor != 0 {
		if ti := sc.Type(c.Actor); ti != nil {
			for _, name := range app.Actors {
				if name == ti.Name {
					return true
				}
			}
		}
	}
	for _, r := range c.Roles {
		for _, name := range app.Roles {
			if r == name {
				return true
			}
		}
	}
	return false
}

func (s *Server) codec(sc *reasonr.Schema) *codecs.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.codecs[sc]
	if c == nil {
		c = codecs.JSONOf(sc, codecs.Options{})
		s.codecs[sc] = c
	}
	return c
}

// lang is the response language: the lang parameter, then Accept-Language
// among the languages of the model texts, otherwise the app's base language.
func lang(r *http.Request, ui *reasonr.UI, app *reasonr.UIApp) string {
	if l := r.URL.Query().Get("lang"); l != "" {
		return l
	}
	for _, part := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		tag, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		for _, c := range langCandidates(tag) {
			if strings.EqualFold(c, app.Language) {
				return app.Language
			}
			for t := range ui.Texts {
				if strings.EqualFold(t, c) {
					return t
				}
			}
		}
	}
	return app.Language
}

// langCandidates are the texts' languages a browser's tag may be read in,
// the closest first: the tag itself (zh-Hant, pt-BR), the script a
// Chinese region writes in (zh-TW and zh-HK in zh-Hant, zh-CN in
// zh-Hans), then the language alone.
func langCandidates(tag string) []string {
	tag = strings.TrimSpace(tag)
	if tag == "" || tag == "*" {
		return nil
	}
	out := []string{tag}
	parts := strings.Split(strings.ToLower(tag), "-")
	if parts[0] == "zh" {
		switch parts[len(parts)-1] {
		case "tw", "hk", "mo", "hant":
			out = append(out, "zh-Hant")
		default:
			out = append(out, "zh-Hans") // zh alone is written in Simplified
		}
	}
	return append(out, parts[0])
}

// manifest is GET /app/{app}: the menu, screens with description hashes, places.
func (s *Server) manifest(w http.ResponseWriter, r *http.Request, q *req) {
	m := q.model.Manifest(q.app.Name, lang(r, q.model.UI(), q.app), platform(r))
	m.Test = s.opts.Test
	if ti := q.sc.Type(q.caller.Actor); q.caller.Actor != 0 && ti != nil {
		m.Actor = ti.Name
	}
	m.Receipts = s.opts.Receipts
	m.Map = cmp.Or(s.opts.Map, DefaultMap)
	m.PushKey = s.opts.PushKey
	if th := s.theme(q.tenant, q.app.Name); th != nil {
		m.Theme = th
		if th.MapStyle != "" {
			mt := *m.Map
			mt.Tiles, mt.Style, mt.StyleDark = "", th.MapStyle, cmp.Or(th.MapStyleDark, th.MapStyle)
			m.Map = &mt
		}
	}
	m.Permissions, m.PermissionGroups = q.sc.Permissions, q.sc.PermissionGroups // for PermissionTree (plan 0029)
	m.Scopes = grantable(q.sc.Scopes)                                           // for ScopeInput
	for i, f := range q.sc.Features {
		if q.caller.Features.Has(i) {
			m.Features = append(m.Features, f.Name)
		}
	}
	// The if conditions of the app layout: the visibility of menu nodes for the caller.
	l := &loader{s: s, q: q, ctx: r.Context(), data: map[int]typed{}, out: map[string]*State{}}
	l.appNodes(q.app.Nodes)
	if l.err != nil {
		s.fail(w, r, l.err)
		return
	}
	if len(l.out) > 0 {
		m.States = map[string]any{}
		for k, st := range l.out {
			m.States[k] = st
		}
	}
	data, err := json.Marshal(m)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, data)
}

// theme is the brand of a tenant's app: the tenant's for the app, for its
// every app, then the configuration's for the app, for every app; nil —
// the catalog's own look.
func (s *Server) theme(t port.Tenant, app string) *reasonr.Theme {
	for _, choice := range []map[string]string{s.opts.TenantThemes[string(t)], s.opts.Theme} {
		for _, key := range []string{app, ""} {
			if name, ok := choice[key]; ok {
				return s.opts.Themes[name]
			}
		}
	}
	return nil
}

func platform(r *http.Request) string {
	if p := r.URL.Query().Get("platform"); p != "" {
		return p
	}
	return "web"
}

// screen is GET /app/{app}/screens/{Screen}.{hash}.json: a screen
// description. The address with the hash never changes, so the description
// is cached forever; an outdated hash is 404: the runtime rereads the manifest.
func (s *Server) screen(w http.ResponseWriter, r *http.Request, q *req) {
	// <screen>.<hash>.json; the screen name is full, with dots (Ordering.MyOrder).
	file, ok := strings.CutSuffix(r.PathValue("file"), ".json")
	i := strings.LastIndex(file, ".")
	name, hash := file, ""
	if i >= 0 {
		name, hash = file[:i], file[i+1:]
	}
	v := s.view(q, name, lang(r, q.model.UI(), q.app), platform(r))
	switch {
	case v == nil:
		http.NotFound(w, r)
	case !ok || hash != v.hash:
		http.Error(w, "the screen description changed: reread the manifest", http.StatusNotFound)
	default:
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
		writeJSON(w, http.StatusOK, v.data)
	}
}

type view struct {
	data []byte
	hash string
}

// view returns a screen description in JSON and its hash; nil — no screen.
func (s *Server) view(q *req, name, l, plat string) *view {
	key := viewKey{q.model.UI(), q.app.Name, name + "/" + plat, l}
	s.mu.Lock()
	v, ok := s.views[key]
	s.mu.Unlock()
	if ok {
		return v
	}
	d := q.model.Screen(q.app.Name, name, l, plat)
	if d == nil {
		return nil
	}
	data, err := json.Marshal(d)
	if err != nil {
		return nil
	}
	v = &view{data: data, hash: reasonr.ViewHash(d)}
	s.mu.Lock()
	s.views[key] = v
	s.mu.Unlock()
	return v
}

func writeJSON(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, msg, http.StatusUnauthorized)
}

// eval evaluates a layout expression with a model function.
func (s *Server) eval(ctx context.Context, q *req, name string, args []reasonr.Value) (reasonr.Value, error) {
	return q.model.Eval(ctx, name, args, q.a, q.caller, s.opts.Now())
}

// grantable is the names of the scopes a role may grant: all but the
// defaults, sorted, once each.
func grantable(scopes []reasonr.ScopeInfo) []string {
	var out []string
	for _, sc := range scopes {
		if !sc.Default && !slices.Contains(out, sc.Name) {
			out = append(out, sc.Name)
		}
	}
	slices.Sort(out)
	return out
}

// receive is POST /app/{app}/_receipts: what reached the user of the app —
// {"receipts": [{"kind": "error"|"notification"|"screen", "name": …}]} —
// counted by kind and name (pilot plan F16). The names are the model's:
// an unknown one is dropped, so the labels stay bounded.
func (s *Server) receive(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.opts.Receipts {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Receipts []struct {
			Kind, Name string
			Ms         *float64 // a screen's time to its first data
		} `json:"receipts"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || len(body.Receipts) > 100 {
		http.Error(w, "a batch of at most 100 receipts is expected", http.StatusBadRequest)
		return
	}
	for _, rc := range body.Receipts {
		known := false
		switch rc.Kind {
		case "screen", "failed":
			known = contains(q.app.Screens, rc.Name)
		case "crash":
			known = rc.Name == "app" || contains(q.app.Screens, rc.Name)
		case "error", "notification":
			known = rc.Name != "" && len(rc.Name) <= 64
		case "tour":
			// A tour's step reached, or the tour done or skipped
			// (compiler plan 0059): Tour#3, Tour#done, Tour#skipped.
			known = tourReceipt(q.model.UI(), q.app.Name, rc.Name)
		}
		if !known || s.receipts == nil {
			continue // a name the app does not have is not counted: the labels stay the model's
		}
		s.receipts.Add(1, q.app.Name, rc.Kind, rc.Name)
		if rc.Kind == "screen" && rc.Ms != nil && *rc.Ms >= 0 && s.firstData != nil {
			s.firstData.Observe(*rc.Ms/1000, q.app.Name, rc.Name)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// tourReceipt reports whether a tour receipt's name is one of the app's
// tours: its name and a step's number, done or skipped.
// training is POST /app/{app}/_training {"tour": "…"} → {"tenant": "…"}:
// the caller's training tenant for the app's tour, filled by its demo
// (compiler plan 0059, R3). The runtime then names it (X-Reasonr-Tenant)
// with the caller's own credentials until the tour ends.
func (s *Server) training(w http.ResponseWriter, r *http.Request, q *req) {
	if s.opts.Training == nil {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Tour string `json:"tour"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
		http.Error(w, "the tour is expected: {\"tour\": \"…\"}", http.StatusBadRequest)
		return
	}
	var tour *reasonr.UITour
	for i, t := range q.model.UI().Tours {
		if t.App == q.app.Name && t.Name == body.Tour {
			tour = &q.model.UI().Tours[i]
		}
	}
	if tour == nil {
		http.Error(w, "the app has no tour "+strconv.Quote(body.Tour), http.StatusNotFound)
		return
	}
	person := training.Person(q.sc, q.a, q.caller)
	if person == "" && !s.opts.Test {
		http.Error(w, "a caller with roles alone has no training tenant", http.StatusForbidden)
		return
	}
	t, err := s.opts.Training(r.Context(), q.tenant, person, tour.Demo)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	data, _ := json.Marshal(map[string]string{"tenant": string(t)})
	writeJSON(w, http.StatusOK, data)
}

func tourReceipt(ui *reasonr.UI, app, name string) bool {
	tour, what, ok := strings.Cut(name, "#")
	if !ok {
		return false
	}
	for _, t := range ui.Tours {
		if t.App != app || t.Name != tour {
			continue
		}
		if what == "done" || what == "skipped" {
			return true
		}
		n, err := strconv.Atoi(what)
		return err == nil && n >= 1 && n <= len(t.Steps)
	}
	return false
}
