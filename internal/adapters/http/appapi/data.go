package appapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/engerr"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Screen data (RFC §22): one request per screen — the server runs the node
// queries over the tree, evaluates if conditions and node availability.
// Hidden nodes return no data, and their nested queries do not run. Nodes
// in a table or list row get per-row visibility. A query whose argument
// the user enters and has no default waits for input (pending): a place
// query runs it.

// State is a node state in screen data.
type State struct {
	Data    json.RawMessage   `json:"data,omitempty"`
	Errors  []json.RawMessage `json:"errors,omitempty"`
	Hidden  bool              `json:"hidden,omitempty"`
	Pending bool              `json:"pending,omitempty"`
	// Rows hold the visibility of the row's nodes (by number) in each row of Data.
	Rows map[string][]bool `json:"rows,omitempty"`
	// Target is the record a command node acts on when the layout computes
	// it (a constant identifier, [Policy.Id("policy")].SetCap), in test
	// mode: the UI test runner runs only the steps on that record there.
	Target json.RawMessage `json:"target,omitempty"`
	// Members are the caller's view of a section's members (compiler plan
	// 0066), in the section's order: a member whose screen the caller may
	// run nothing of is not among its tabs.
	Members []bool `json:"members,omitempty"`
}

// Data is the response of GET /app/{app}/{screen}.
type Data struct {
	Position string            `json:"position,omitempty"`
	Nodes    map[string]*State `json:"nodes"`
	// Reads are the types the screen's live nodes read (compiler plan
	// 0027): a change signal of other types does not reread the screen.
	// Empty — no live node, or one whose reads are unknown.
	Reads []string `json:"reads,omitempty"`
	// Params are the screen parameters as their types read them: a string
	// id written without quotes (?dealId=2019) is the string "2019" here,
	// and the app passes it on as such.
	Params map[string]json.RawMessage `json:"params,omitempty"`
}

type loader struct {
	s      *Server
	q      *req
	ctx    context.Context
	after  port.Position
	params map[string]reasonr.Value
	data   map[int]typed // the results of node queries in q.a
	out    map[string]*State
	err    error
	// held are the caller's permissions (grants.go); cur is the record
	// the nearest enclosing query node shows, for @when guards.
	held map[reasonr.TypeRef]map[string]bool
	cur  *typed
	// row is a command's row as the client sent it (places.go), for a
	// target the layout computes from the row's fields.
	row map[string]json.RawMessage
}

// typed is a value and its schema type.
type typed struct {
	v reasonr.Value
	t reasonr.Type
}

// row is a table or list row of the node node.
type row struct {
	node int
	rec  typed
}

func (s *Server) data(w http.ResponseWriter, r *http.Request, q *req) {
	sc := q.model.UI().Screen(r.PathValue("screen"))
	if sc == nil || !contains(q.app.Screens, sc.Name) {
		http.NotFound(w, r)
		return
	}
	q.model.UsedScreen(q.app.Name, sc.Name) // the usage (compiler plan 0057, T3)
	var after port.Position
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			invalid(w, "after", "type")
			return
		}
		after = port.Position(n)
	}
	params, ok := s.screenParams(w, r, q, sc)
	if !ok {
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") && s.lives != nil && hasLiveNode(sc.Nodes) {
		s.liveScreen(w, r, q, sc)
		return
	}
	data, err := s.screenData(r.Context(), q, sc, params, after)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, data)
}

// screenData is a screen's data (Data's JSON) with its parameters, read
// after the position after.
func (s *Server) screenData(ctx context.Context, q *req, sc *reasonr.UIScreen, params map[string]reasonr.Value, after port.Position) ([]byte, error) {
	l := &loader{s: s, q: q, ctx: ctx, data: map[int]typed{}, out: map[string]*State{}, after: after, params: params}
	l.nodes(sc.Nodes)
	if l.err != nil {
		return nil, l.err
	}
	out := map[string]json.RawMessage{}
	for _, p := range sc.Params {
		v, given := l.params[p.Name]
		if !given || v == reasonr.None {
			continue
		}
		t, err := typeOf(q.sc, p.Type)
		if err != nil {
			return nil, err
		}
		b, err := q.codec.Append(nil, q.a, t, v)
		if err != nil {
			return nil, err
		}
		out[p.Name] = b
	}
	return json.Marshal(Data{Position: positionText(l.after), Nodes: l.out, Reads: liveReads(q.sc, sc.Nodes), Params: out})
}

func positionText(p port.Position) string {
	if p == 0 {
		return ""
	}
	return strconv.FormatUint(uint64(p), 10)
}

// screenParams decodes the screen parameters from the query string: a value
// is canonical JSON; strings and identifiers may be written without quotes.
func (s *Server) screenParams(w http.ResponseWriter, r *http.Request, q *req, sc *reasonr.UIScreen) (map[string]reasonr.Value, bool) {
	out := map[string]reasonr.Value{}
	for _, p := range sc.Params {
		t, err := typeOf(q.sc, p.Type)
		if err != nil {
			s.fail(w, r, err)
			return nil, false
		}
		raw, given := r.URL.Query()[p.Name]
		if !given {
			if !t.Optional {
				invalid(w, p.Name, "required")
				return nil, false
			}
			out[p.Name] = reasonr.None
			continue
		}
		var v reasonr.Value
		for _, text := range paramTexts(raw[0]) {
			if v, err = q.codec.Decode(q.a, t, text); err == nil {
				break
			}
		}
		if err != nil {
			invalid(w, p.Name, "type")
			return nil, false
		}
		out[p.Name] = v
	}
	return out, true
}

// paramTexts are the readings of a parameter value as JSON, in order: the
// value itself when it is JSON, then the value as a string. A string
// written without quotes may read as JSON of another type — the id 2019
// of a record from an external system is a number — and a string
// parameter takes it as written.
func paramTexts(s string) [][]byte {
	quoted, _ := json.Marshal(s)
	if json.Valid([]byte(s)) {
		return [][]byte{[]byte(s), quoted}
	}
	return [][]byte{quoted}
}

func (l *loader) state(id int) *State {
	k := strconv.Itoa(id)
	st := l.out[k]
	if st == nil {
		st = &State{}
		l.out[k] = st
	}
	return st
}

// nodes walks the nodes outside rows.
func (l *loader) nodes(nodes []reasonr.UINode) {
	for i := range nodes {
		if l.err != nil {
			return
		}
		l.node(&nodes[i])
	}
}

func (l *loader) node(n *reasonr.UINode) {
	if n.Section != nil {
		l.members(n)
	}
	if n.Frame && n.Bind != nil && !l.allowed(n.Bind) {
		// A section's frame the caller may not read the title of still
		// frames the member: it shows the title without the record.
		l.nodes(n.Children)
		return
	}
	if n.Bind != nil && (!l.allowed(n.Bind) || !l.guarded(n.Bind, l.cur)) {
		l.state(n.ID).Hidden = true
		return
	}
	if n.If != nil {
		v, ok := l.expr(n.If, nil)
		if ok && v.Kind == reasonr.KindBool && !v.Bool() {
			l.state(n.ID).Hidden = true
			return
		}
	}
	if b := n.Bind; b != nil && b.Command && l.s.opts.Test && b.Target != nil && b.Target.From == reasonr.UIFromExpr && b.Target.Expr != nil {
		if v, ok := l.expr(b.Target.Expr, nil); ok && l.err == nil && v.Kind == reasonr.KindID {
			if js, err := l.q.codec.Append(nil, l.q.a, reasonr.Type{Kind: reasonr.KindID, Ref: v.Type}, v); err == nil {
				l.state(n.ID).Target = js
			}
		}
	}
	if n.Bind != nil && !n.Bind.Command {
		if !l.query(n) {
			if n.Frame && l.err == nil {
				// The title's record not read: the frame still frames its member.
				l.nodes(n.Children)
				return
			}
			if l.err == nil && !l.state(n.ID).Pending {
				l.hideOnData(n.Children, n.ID)
			}
			return
		}
		if res, ok := l.data[n.ID]; ok && res.t.Kind == reasonr.KindRecord {
			prev := l.cur
			l.cur = &res
			defer func() { l.cur = prev }()
		}
	}
	l.nodes(n.Children)
}

// hideOnData hides the commands whose target is a field of node data's
// result when the query of that node returned errors: there is no record
// to act on, so the UI offers no action that would fail without a target.
func (l *loader) hideOnData(nodes []reasonr.UINode, data int) {
	for i := range nodes {
		n := &nodes[i]
		if b := n.Bind; b != nil && b.Command && b.Target != nil && b.Target.From == reasonr.UIFromData && b.Target.Node == data {
			l.state(n.ID).Hidden = true
			continue
		}
		l.hideOnData(n.Children, data)
	}
}

// allowed is the caller's access to the binding method (RFC §22.6): by
// roles and actor type. self and field access are checked by the command.
// appNodes computes the visibility of the app layout nodes: binding access
// and the if condition (with a feature flag too). Menu nodes have no data.
func (l *loader) appNodes(nodes []reasonr.UINode) {
	for i := range nodes {
		n := &nodes[i]
		if l.err != nil {
			return
		}
		if n.Section != nil {
			// A menu item of a section: shown while the caller sees one of its members.
			if !l.members(n) {
				l.state(n.ID).Hidden = true
			}
			continue
		}
		if n.Bind != nil && !l.allowed(n.Bind) || n.To != nil && !l.screenAllowed(n.To.Screen) {
			l.state(n.ID).Hidden = true
			continue
		}
		if n.If != nil {
			if v, ok := l.expr(n.If, nil); ok && v.Kind == reasonr.KindBool && !v.Bool() {
				l.state(n.ID).Hidden = true
				continue
			}
		}
		l.appNodes(n.Children)
	}
}

func (l *loader) allowed(b *reasonr.UIBind) bool {
	ti, mi := methodOf(l.q.sc, b)
	if mi == nil {
		return false
	}
	return allowed(l.q.sc, mi, l.q.caller) && l.permitted(ti, mi)
}

func allowed(sc *reasonr.Schema, mi *reasonr.MethodInfo, c reasonr.Caller) bool {
	for _, acc := range mi.Access {
		switch acc.Kind {
		case reasonr.AccessAny, reasonr.AccessSelf, reasonr.AccessField:
			return true
		case reasonr.AccessActor:
			if c.Actor != 0 && c.Actor == acc.Actor {
				return true
			}
			// An actor of another bounded context that acts as this actor
			// by an ACL (actor Auth.User as Customer, RFC §23.2), or by a
			// field of it (actor Customer = Auth.User by account, compiler
			// plan 0050): the engine finds the customer, and a user with
			// none gets the query's or command's own answer.
			if ti := sc.Type(acc.Actor); ti != nil && (ti.ActsAs(c.Actor) || ti.By(c.Actor) != nil) {
				return true
			}
		case reasonr.AccessRole:
			for _, r := range c.Roles {
				if r == acc.Role {
					return true
				}
			}
		}
	}
	return false
}

func methodOf(sc *reasonr.Schema, b *reasonr.UIBind) (*reasonr.TypeInfo, *reasonr.MethodInfo) {
	ti := sc.Lookup(b.Type)
	if ti == nil {
		return nil, nil
	}
	mi := ti.Method(b.Method)
	if mi == nil || !mi.Public {
		return nil, nil
	}
	return ti, mi
}

// liveReads is the union of the read sets of the live nodes' queries,
// sorted; nil when a live node's query has no read set.
func liveReads(sc *reasonr.Schema, nodes []reasonr.UINode) []string {
	set := map[string]bool{}
	known := true
	var walk func([]reasonr.UINode)
	walk = func(ns []reasonr.UINode) {
		for i := range ns {
			n := &ns[i]
			if n.Bind != nil && !n.Bind.Command && isLive(n) {
				if _, mi := methodOf(sc, n.Bind); mi != nil && len(mi.Reads) > 0 {
					for _, t := range mi.Reads {
						set[t] = true
					}
				} else {
					known = false
				}
			}
			walk(n.Children)
		}
	}
	walk(nodes)
	if !known || len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// isLive reports whether a node is bound with live: true.
func isLive(n *reasonr.UINode) bool {
	for _, p := range n.Params {
		if p.Name == "live" && p.Value != nil && string(p.Value.Value) == "true" {
			return true
		}
	}
	return false
}

// externalOf finds an external system's query that a primitive's query
// parameter binds (SuggestInput, compiler plan 0026): the app API proxies
// it, and only for a binding of the screen.
func externalOf(sc *reasonr.Schema, b *reasonr.UIBind) (*reasonr.TypeInfo, *reasonr.MethodInfo) {
	ti := sc.Lookup(b.Type)
	if ti == nil || ti.Kind != reasonr.TypeExternal {
		return nil, nil
	}
	mi := ti.Method(b.Method)
	if mi == nil || mi.Kind != reasonr.MethodQuery {
		return nil, nil
	}
	return ti, mi
}

// query runs a node's query; false — no data (waiting for input or an
// error), the nested nodes are not walked.
func (l *loader) query(n *reasonr.UINode) bool {
	q := l.q
	ti, mi := methodOf(q.sc, n.Bind)
	if mi == nil || mi.Result == nil {
		l.err = errors.New("appapi: no query " + n.Bind.Type + "." + n.Bind.Method)
		return false
	}
	if mi.Stream {
		// A stream (compiler plan 0047) is read when the user asks for it —
		// a download — not with the screen.
		return false
	}
	args, ok := l.args(n, mi, nil)
	if !ok {
		l.state(n.ID).Pending = true
		return false
	}
	out, err := l.s.x.Query(l.ctx, &kind.QueryRequest{Tenant: q.tenant, After: l.after, Schema: q.sc,
		Call: reasonr.QueryCall{Type: ti.Ref, Query: mi.Ref, Args: args, Arena: q.a, Caller: q.caller}})
	if err != nil {
		l.err = err
		return false
	}
	defer out.Release()
	st := l.state(n.ID)
	if len(out.Errors) > 0 {
		for _, be := range out.Errors {
			b, err := httpapi.AppendError(nil, q.codec, out.Arena, be)
			if err != nil {
				l.err = err
				return false
			}
			st.Errors = append(st.Errors, b)
		}
		return false
	}
	if st.Data, err = q.codec.Append(nil, out.Arena, *mi.Result, out.Result); err != nil {
		l.err = err
		return false
	}
	res := typed{v: q.a.Copy(out.Arena, out.Result), t: *mi.Result}
	l.data[n.ID] = res
	l.rows(n, res, st)
	return true
}

// rows computes the visibility of a row's nodes for each result row.
func (l *loader) rows(n *reasonr.UINode, res typed, st *State) {
	items, elem, ok := l.items(res)
	if !ok {
		return
	}
	var walk func([]reasonr.UINode)
	walk = func(nodes []reasonr.UINode) {
		for i := range nodes {
			c := &nodes[i]
			byIf := c.If != nil && usesRow(c.If, n.ID)
			byState := c.Bind != nil && c.Bind.Command
			if byIf || byState {
				vis := make([]bool, len(items))
				hides := false
				for j, it := range items {
					rec := typed{v: it, t: elem}
					vis[j] = l.guarded(c.Bind, &rec)
					if vis[j] && byIf {
						v, ok := l.expr(c.If, &row{node: n.ID, rec: rec})
						vis[j] = !ok || v.Kind != reasonr.KindBool || v.Bool()
					}
					hides = hides || !vis[j]
				}
				if byIf || hides {
					if st.Rows == nil {
						st.Rows = map[string][]bool{}
					}
					st.Rows[strconv.Itoa(c.ID)] = vis
				}
			}
			walk(c.Children)
		}
	}
	walk(n.Children)
}

// items are the rows of a page or list and their type.
func (l *loader) items(res typed) ([]reasonr.Value, reasonr.Type, bool) {
	a := l.q.a
	switch res.t.Kind {
	case reasonr.KindPage:
		// The items and the cursor; the totals and a numbered page's total follow.
		if e := a.Elems(res.v); len(e) >= 2 && res.t.Elem != nil {
			return a.Elems(e[0]), *res.t.Elem, true
		}
	case reasonr.KindList:
		if res.t.Elem != nil {
			return a.Elems(res.v), *res.t.Elem, true
		}
	}
	return nil, reasonr.Type{}, false
}

func usesRow(e *reasonr.UIExpr, node int) bool {
	for _, a := range e.Args {
		if a.From == reasonr.UIFromRow && a.Node == node {
			return true
		}
		if a.Expr != nil && usesRow(a.Expr, node) {
			return true
		}
	}
	return false
}

// args assembles the arguments of a node's query or command: values from
// scopes, defaults of inputs; ok == false — the user enters an argument
// and there is no value.
func (l *loader) args(n *reasonr.UINode, mi *reasonr.MethodInfo, r *row) (reasonr.Record, bool) {
	body := []byte{'{'}
	for _, a := range n.Bind.Args {
		var p *reasonr.FieldInfo
		for i := range mi.Params {
			if mi.Params[i].Name == a.Name {
				p = &mi.Params[i]
			}
		}
		if p == nil {
			continue
		}
		switch {
		case a.From == reasonr.UIFromPrimitive:
			// The page of the primitive's size; with pages (Table), the
			// first numbered page, which has the total.
			size, pages := 20, false
			for _, pv := range n.Params {
				if pv.Value == nil || len(pv.Value.Value) == 0 {
					continue
				}
				switch pv.Name {
				case "size":
					_ = json.Unmarshal(pv.Value.Value, &size)
				case "pages":
					_ = json.Unmarshal(pv.Value.Value, &pages)
				}
			}
			req := `{"size":` + strconv.Itoa(size) + `,"cursor":null}`
			if pages {
				req = `{"size":` + strconv.Itoa(size) + `,"cursor":null,"number":1}`
			}
			body = l.field(body, a.Name, []byte(req))
			continue
		case a.From == reasonr.UIFromInput:
			if a.Default || p.Type.Optional {
				continue // a default value or none
			}
			return reasonr.Record{}, false
		}
		v, ok := l.value(a, r)
		if !ok || v.Kind == reasonr.KindNone && !p.Type.Optional {
			// No value, or none for a parameter that takes none: the node
			// waits for it (a card beside a list, no row opened yet).
			return reasonr.Record{}, false
		}
		if v.Kind == reasonr.KindID && p.Type.Kind == reasonr.KindID && v.Type != p.Type.Ref {
			// Another context's id of the same record, translated 1:1 at
			// the boundary (a section's frame reads the record of the
			// context the section belongs to, compiler plan 0066).
			v.Type = p.Type.Ref
		}
		b, err := l.q.codec.Append(nil, l.q.a, p.Type, v)
		if err != nil {
			l.err = err
			return reasonr.Record{}, false
		}
		body = l.field(body, a.Name, b)
	}
	body = append(body, '}')
	rec, err := l.q.codec.DecodeArgs(l.q.a, mi.Params, body)
	if err != nil {
		l.err = err
		return reasonr.Record{}, false
	}
	return rec, true
}

func (l *loader) field(body []byte, name string, value []byte) []byte {
	if len(body) > 1 {
		body = append(body, ',')
	}
	nb, _ := json.Marshal(name)
	return append(append(append(body, nb...), ':'), value...)
}

// value is an argument value from a scope; ok == false — the server does
// not have it (a row without a row, a form, an event, an input).
func (l *loader) value(a reasonr.UIArg, r *row) (reasonr.Value, bool) {
	switch a.From {
	case reasonr.UIFromParam:
		v, ok := l.params[a.Field]
		return v, ok
	case reasonr.UIFromMe:
		return l.me(a.Type)
	case reasonr.UIFromData:
		if d, ok := l.data[a.Node]; ok {
			return l.recordField(d, a.Field)
		}
	case reasonr.UIFromRow:
		if r != nil && r.node == a.Node {
			return l.recordField(r.rec, a.Field)
		}
		if raw, ok := l.row[a.Field]; ok && r == nil {
			t, err := typeOf(l.q.sc, a.Type)
			if err != nil {
				return reasonr.None, false
			}
			v, err := l.q.codec.Decode(l.q.a, t, raw)
			return v, err == nil
		}
	case reasonr.UIFromExpr:
		if a.Expr != nil {
			return l.expr(a.Expr, r)
		}
	}
	return reasonr.None, false
}

// me is the caller's identifier as the actor the layout reads it as: in
// an app one user enters as several actors (Crm.Staff, Surveys.Staff are
// both Auth.User), me on a Surveys screen is Surveys.Staff with the same
// identifier.
func (l *loader) me(want string) (reasonr.Value, bool) {
	me := l.q.caller.Subject
	if me.Kind == reasonr.KindNone {
		return reasonr.None, false
	}
	ti := l.q.sc.Lookup(strings.TrimSuffix(strings.TrimSuffix(want, "?"), ".Id"))
	if ti == nil || ti.Ref == me.Type {
		return me, true
	}
	if ti.ActsAs(l.q.caller.Actor) || oneUser(l.q.sc, ti, l.q.caller.Actor) {
		me.Type = ti.Ref
	}
	return me, true
}

// oneUser reports whether actor t and the caller's actor are acted as by
// one actor: the same user in two bounded contexts.
func oneUser(sc *reasonr.Schema, t *reasonr.TypeInfo, actor reasonr.TypeRef) bool {
	c := sc.Type(actor)
	if c == nil {
		return false
	}
	for _, x := range t.Callers {
		if slices.Contains(c.Callers, x) {
			return true
		}
	}
	return false
}

// recordField is a value object field by name.
func (l *loader) recordField(d typed, name string) (reasonr.Value, bool) {
	if d.t.Kind != reasonr.KindRecord || d.v.Kind != reasonr.KindRecord {
		return reasonr.None, false
	}
	ti := l.q.sc.Type(d.t.Ref)
	if ti == nil {
		return reasonr.None, false
	}
	elems := l.q.a.Elems(d.v)
	for i, f := range ti.Fields {
		if f.Name == name && i < len(elems) {
			return elems[i], true
		}
	}
	return reasonr.None, false
}

// expr evaluates a layout expression: a constant or a model function over
// scope values.
func (l *loader) expr(e *reasonr.UIExpr, r *row) (reasonr.Value, bool) {
	if e.Func == "" {
		if string(e.Value) == "true" || string(e.Value) == "false" {
			return reasonr.Bool(string(e.Value) == "true"), true
		}
		return reasonr.None, false
	}
	args := make([]reasonr.Value, len(e.Args))
	for i, a := range e.Args {
		v, ok := l.value(a, r)
		if !ok {
			return reasonr.None, false
		}
		args[i] = v
	}
	v, err := l.s.eval(l.ctx, l.q, e.Func, args)
	if err != nil {
		l.err = err
		return reasonr.None, false
	}
	return v, true
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// invalid answers 400 invalidArgument(path, rule).
func invalid(w http.ResponseWriter, path, rule string) {
	writeJSON(w, http.StatusBadRequest, invalidBody(path, rule))
}

// invalidBody is a rejection with invalidArgument(path, rule).
func invalidBody(path, rule string) []byte {
	body, _ := json.Marshal(map[string]any{"status": "rejected", "errors": []any{
		map[string]any{"name": "invalidArgument", "args": map[string]string{"path": path, "rule": rule}}}})
	return body
}

// fail answers 500 and logs the reason; a store unavailable for now 503,
// which the apps repeat.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, port.ErrNotReady) {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, []byte(`{"status":"rejected","errors":[{"name":"notReady"}]}`))
		return
	}
	if errors.Is(err, engerr.ErrTooHeavy) {
		// A report past its time (compiler plan 0047): narrow it, or download it.
		writeJSON(w, http.StatusUnprocessableEntity, []byte(`{"status":"rejected","errors":[{"name":"tooHeavy"}]}`))
		return
	}
	if port.Unavailable(err) {
		s.log.WarnContext(r.Context(), "appapi: the store is unavailable for now", "path", r.URL.Path, "error", err)
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, []byte(`{"status":"rejected","errors":[{"name":"unavailable"}]}`))
		return
	}
	if r.Context().Err() != nil && errors.Is(err, context.Canceled) {
		// The caller went away (a closed tab, a client's timeout): no fault.
		s.log.InfoContext(r.Context(), "appapi: the caller went away", "path", r.URL.Path)
		return
	}
	obs.Critical(r.Context(), s.log, "execution fault", "path", r.URL.Path, "error", err) // an incident: logged at the default level
	writeJSON(w, http.StatusInternalServerError, []byte(`{"status":"rejected","errors":[{"name":"internalError"}]}`))
}

// members records which of a section's members the caller sees (compiler
// plan 0066) and reports whether one is.
func (l *loader) members(n *reasonr.UINode) bool {
	any := false
	vis := make([]bool, len(n.Section.Members))
	for i, m := range n.Section.Members {
		vis[i] = l.screenAllowed(m.Screen)
		any = any || vis[i]
	}
	l.state(n.ID).Members = vis
	return any
}
