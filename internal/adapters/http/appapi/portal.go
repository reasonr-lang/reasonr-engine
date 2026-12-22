package appapi

import (
	"cmp"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The sign-in portal (reasonr-auth plan 0035, §3): a person chooses an app,
// an actor type, a role, then a concrete actor. In test mode and in demo
// tenants anyone may list the people and sign in as them with the test
// scheme; elsewhere only a caller who may act as someone (impersonation)
// lists them, and acts as the one chosen.

// Portal modes: how the runtime signs in as the actor chosen.
const (
	portalTest  = "test"  // Authorization: Test actor=…
	portalActAs = "actAs" // the caller's own session and X-Reasonr-Act-As
)

// portalPage is GET /app/_portal: the apps and who signs in to them.
type portalPage struct {
	Mode    string        `json:"mode"`
	Tenant  string        `json:"tenant"`
	Tenants []string      `json:"tenants,omitempty"`
	Apps    []portalApp   `json:"apps"`
	Roles   []portalRoles `json:"roles,omitempty"` // configurable roles by actor type
}

type portalApp struct {
	Name     string        `json:"name"`
	Title    string        `json:"title,omitempty"`
	Language string        `json:"language,omitempty"`
	Actors   []portalActor `json:"actors,omitempty"`
	// Roles are the app's static roles (app(…, admin)): the identity
	// provider gives them; the portal adds the chosen one to the session,
	// with an actor or alone.
	Roles []string `json:"roles,omitempty"`
}

// portalActor is an actor type that signs in to an app.
type portalActor struct {
	Type  string `json:"type"`
	Title string `json:"title"`
	// SignInAs is the actor type of the session: the identity actor the
	// type acts for through an ACL (actor Rider = Auth.User), as the token
	// of the identity provider names it, or the type itself.
	SignInAs string `json:"signInAs"`
	// New: the type is an identity: a person may sign in as a new one, who
	// has no records yet (registration).
	New bool `json:"new,omitempty"`
	// Configurable: the actor's roles are data (plan 0029); the portal
	// filters the people by them.
	Configurable bool `json:"configurable,omitempty"`
}

type portalRoles struct {
	Type  string       `json:"type"`
	Roles []portalRole `json:"roles"`
}

type portalRole struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// portalPeople is GET /app/_portal/actors: a page of actors of a type.
type portalPeople struct {
	Items []portalPerson `json:"items"`
	Next  *string        `json:"next"`
}

type portalPerson struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
	// Detail tells apart people with one name: the second string field
	// (a phone, an email).
	Detail string   `json:"detail,omitempty"`
	State  string   `json:"state,omitempty"`
	Roles  []string `json:"roles,omitempty"`
}

// portalAccess says whether the request may use the portal in the tenant
// it names (tenant=), and how it signs in. In test mode and in a demo
// tenant: anyone, without credentials. Otherwise the caller authenticates
// and must be allowed to act as someone; the tenant is the caller's.
func (s *Server) portalAccess(w http.ResponseWriter, r *http.Request) (mode string, tenant port.Tenant, ok bool) {
	tenant = port.Tenant(cmp.Or(r.URL.Query().Get("tenant"), string(port.DefaultTenant)))
	hdr := r.Header.Get("Authorization")
	if hdr == "" || strings.HasPrefix(hdr, "Test ") {
		if s.opts.Test || s.opts.Demo[string(tenant)] {
			return portalTest, tenant, true
		}
		unauthorized(w, "the sign-in portal: sign in as someone who may act as others")
		return "", "", false
	}
	if s.auth == nil || s.impersonator == nil {
		http.Error(w, "the sign-in portal: acting as another actor is off", http.StatusForbidden)
		return "", "", false
	}
	a := reasonr.GetArena()
	defer reasonr.PutArena(a)
	cred := auth.ParseAuthorization(hdr)
	t, caller, err := s.auth.Authenticate(r.Context(), cred, a)
	if err != nil {
		if errors.Is(err, ports.ErrForbidden) {
			http.Error(w, err.Error(), http.StatusForbidden)
		} else {
			unauthorized(w, err.Error())
		}
		return "", "", false
	}
	if !s.impersonator.May(t, caller) {
		http.Error(w, "the sign-in portal: the caller may not act as others", http.StatusForbidden)
		return "", "", false
	}
	return portalActAs, t, true
}

// portal is GET /app/_portal.
func (s *Server) portal(w http.ResponseWriter, r *http.Request) {
	mode, tenant, ok := s.portalAccess(w, r)
	if !ok {
		return
	}
	sc, err := s.x.Schema(tenant)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	page := portalPage{Mode: mode, Tenant: string(tenant), Apps: []portalApp{}}
	if mode == portalTest {
		page.Tenants = s.portalTenants(tenant)
	}
	var m *reasonr.Model
	if s.opts.Catalog != nil {
		m = s.opts.Catalog.UI(sc)
	}
	if m != nil {
		roled := map[string]bool{}
		for _, app := range m.UI().Apps {
			pa := portalApp{Name: app.Name, Title: app.Title, Language: app.Language, Roles: app.Roles, Actors: portalActors(sc, &app)}
			page.Apps = append(page.Apps, pa)
			for _, act := range pa.Actors {
				if act.Configurable && !roled[act.Type] {
					roled[act.Type] = true
					roles, err := s.portalRoleList(r, tenant, sc, sc.Lookup(act.Type))
					if err != nil {
						s.fail(w, r, err)
						return
					}
					page.Roles = append(page.Roles, portalRoles{Type: act.Type, Roles: roles})
				}
			}
		}
	}
	data, err := json.Marshal(page)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, data)
}

// portalTenants are the tenants the test sign-in reaches: in test mode
// the one asked for, the default one and the demo tenants; otherwise the
// demo tenants.
func (s *Server) portalTenants(tenant port.Tenant) []string {
	var out []string
	if s.opts.Test {
		out = append(out, string(port.DefaultTenant), string(tenant))
	}
	for t := range s.opts.Demo {
		out = append(out, t)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// portalActors are the actor types of app(…): the domain actors first,
// then the identity ones they act for.
func portalActors(sc *reasonr.Schema, app *reasonr.UIApp) []portalActor {
	in := map[string]bool{}
	for _, name := range app.Actors {
		in[name] = true
	}
	identity := map[string]bool{} // the types other actors of the app act for
	var out []portalActor
	for _, name := range app.Actors {
		ti := sc.Lookup(name)
		if ti == nil || ti.Kind != reasonr.TypeActor {
			continue
		}
		pa := portalActor{Type: name, Title: shortName(name), SignInAs: name, Configurable: ti.Grants != "" && roleField(sc, ti) != nil}
		for _, c := range ti.Callers {
			if ct := sc.Type(c); ct != nil && in[ct.Name] {
				pa.SignInAs = ct.Name
				identity[ct.Name] = true
				break
			}
		}
		out = append(out, pa)
	}
	for i := range out {
		out[i].New = identity[out[i].Type]
	}
	slices.SortStableFunc(out, func(x, y portalActor) int {
		if x.New != y.New {
			if x.New {
				return 1
			}
			return -1
		}
		return 0
	})
	return out
}

func shortName(name string) string {
	return name[strings.LastIndexByte(name, '.')+1:]
}

// roleField is the field of a configurable actor with its roles: a set of
// ids of a role type (a type with a set of permissions, std.Role); nil —
// none.
func roleField(sc *reasonr.Schema, ti *reasonr.TypeInfo) *reasonr.FieldInfo {
	for i := range ti.Fields {
		f := &ti.Fields[i]
		if f.Type.Kind != reasonr.KindSet || f.Type.Elem == nil || f.Type.Elem.Kind != reasonr.KindID {
			continue
		}
		if rt := sc.Type(f.Type.Elem.Ref); rt != nil && isRoleType(rt) {
			return f
		}
	}
	return nil
}

// formatPermission is the format of the Permission type (plan 0029).
const formatPermission = "permission"

func isRoleType(ti *reasonr.TypeInfo) bool {
	for _, f := range ti.Fields {
		if f.Type.Kind == reasonr.KindSet && f.Type.Elem != nil && f.Type.Elem.Format == formatPermission {
			return true
		}
	}
	return false
}

// portalRoleList is the tenant's roles of a configurable actor, by name.
func (s *Server) portalRoleList(r *http.Request, tenant port.Tenant, sc *reasonr.Schema, ti *reasonr.TypeInfo) ([]portalRole, error) {
	f := roleField(sc, ti)
	if f == nil || s.opts.Reader == nil {
		return []portalRole{}, nil
	}
	rt := sc.Type(f.Type.Elem.Ref)
	rows, err := s.portalRows(r, tenant, sc, rt)
	if err != nil {
		return nil, err
	}
	out := []portalRole{}
	for _, row := range rows {
		out = append(out, portalRole{ID: row.ID, Name: row.Label})
	}
	slices.SortFunc(out, func(x, y portalRole) int { return cmp.Or(cmp.Compare(x.Name, y.Name), cmp.Compare(x.ID, y.ID)) })
	return out, nil
}

// portalActorsPage is GET /app/_portal/actors?type=&role=&text=&after=&limit=.
func (s *Server) portalActorsPage(w http.ResponseWriter, r *http.Request) {
	_, tenant, ok := s.portalAccess(w, r)
	if !ok {
		return
	}
	sc, err := s.x.Schema(tenant)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	ti := sc.Lookup(q.Get("type"))
	if ti == nil || ti.Kind != reasonr.TypeActor {
		http.Error(w, "type: not an actor of the model: "+q.Get("type"), http.StatusBadRequest)
		return
	}
	if s.opts.Reader == nil {
		http.Error(w, "the main store does not list records", http.StatusNotImplemented)
		return
	}
	rows, err := s.portalRows(r, tenant, sc, ti)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The role filter: an id of a configurable role; its name on each person.
	names := map[string]string{}
	if f := roleField(sc, ti); f != nil {
		roles, err := s.portalRoleList(r, tenant, sc, ti)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		for _, x := range roles {
			names[x.ID] = x.Name
		}
	}
	role, text := q.Get("role"), strings.ToLower(strings.TrimSpace(q.Get("text")))
	var found []portalPerson
	for _, p := range rows {
		if role != "" && !slices.Contains(p.Roles, role) {
			continue
		}
		if text != "" && !strings.Contains(strings.ToLower(p.Label), text) && !strings.Contains(strings.ToLower(p.Detail), text) && !strings.HasPrefix(p.ID, text) {
			continue
		}
		for i, id := range p.Roles {
			p.Roles[i] = cmp.Or(names[id], id)
		}
		slices.Sort(p.Roles)
		found = append(found, p)
	}
	slices.SortFunc(found, func(x, y portalPerson) int {
		return cmp.Or(cmp.Compare(strings.ToLower(x.Label), strings.ToLower(y.Label)), cmp.Compare(x.ID, y.ID))
	})
	from, _ := strconv.Atoi(q.Get("after"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	from = min(max(from, 0), len(found))
	to := min(from+limit, len(found))
	page := portalPeople{Items: found[from:to]}
	if page.Items == nil {
		page.Items = []portalPerson{}
	}
	if to < len(found) {
		next := strconv.Itoa(to)
		page.Next = &next
	}
	data, err := json.Marshal(page)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, data)
}

// portalRows reads every record of a stored type in the tenant: its id,
// label (the first string field, as the automatic UI labels a record), the
// state of its first state machine and the ids in its role field. The
// portal serves development, demos and support, where a scan is fine.
func (s *Server) portalRows(r *http.Request, tenant port.Tenant, sc *reasonr.Schema, ti *reasonr.TypeInfo) ([]portalPerson, error) {
	a := reasonr.GetArena()
	defer reasonr.PutArena(a)
	rows, err := s.opts.Reader.Find(r.Context(), tenant, a, &reasonr.FindSpec{Type: ti.Ref, Index: reasonr.NoIndex, Limit: -1, Cursor: reasonr.None})
	if err != nil {
		return nil, err
	}
	c := codecs.JSONOf(sc, codecs.Options{})
	label, detail, state, roles := -1, -1, -1, -1
	for i, f := range ti.Fields {
		if f.Type.Kind != reasonr.KindString || f.Type.Format != "" {
			continue
		}
		if label < 0 {
			label = i
		} else if detail < 0 {
			detail = i
		}
	}
	if len(ti.Machines) > 0 {
		state = slices.IndexFunc(ti.Fields, func(f reasonr.FieldInfo) bool { return f.Name == ti.Machines[0].Field })
	}
	if f := roleField(sc, ti); f != nil {
		roles = slices.IndexFunc(ti.Fields, func(x reasonr.FieldInfo) bool { return x.Name == f.Name })
	}
	text := func(t reasonr.Type, v reasonr.Value) string {
		if v.Kind == reasonr.KindNone {
			return ""
		}
		b, err := c.Append(nil, a, t, v)
		if err != nil {
			return ""
		}
		var s string
		if json.Unmarshal(b, &s) == nil {
			return s
		}
		return string(b)
	}
	var out []portalPerson
	for _, rec := range a.Elems(rows.Records) {
		fields := a.Elems(rec)
		id := fields[len(fields)-1]
		p := portalPerson{ID: text(reasonr.Type{Kind: reasonr.KindID, Ref: ti.Ref}, id)}
		if label >= 0 && label < len(fields)-1 {
			p.Label = text(ti.Fields[label].Type, fields[label])
		}
		if detail >= 0 && detail < len(fields)-1 {
			p.Detail = text(ti.Fields[detail].Type, fields[detail])
		}
		if state >= 0 && state < len(fields)-1 {
			p.State = text(ti.Fields[state].Type, fields[state])
		}
		if roles >= 0 && roles < len(fields)-1 && fields[roles].Kind != reasonr.KindNone {
			elem := *ti.Fields[roles].Type.Elem
			for _, x := range a.Elems(fields[roles]) {
				p.Roles = append(p.Roles, text(elem, x))
			}
			slices.Sort(p.Roles)
		}
		out = append(out, p)
	}
	return out, nil
}
