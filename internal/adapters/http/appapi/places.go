package appapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/streamout"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testwatch"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Places (RFC §22): the app API calls only the method of a node of its
// screen. The arguments come from the client whole — fixed values are user
// input too: the method checks access and rules (RFC §22.4).

// placeNode finds the screen and the node: by node number or key.
// placeOf is the bound node nearest to node id among its ancestors and
// itself: the place a field's primitive belongs to.
func placeOf(nodes []reasonr.UINode, id int, place *reasonr.UINode) (*reasonr.UINode, bool) {
	for i := range nodes {
		n := &nodes[i]
		p := place
		if n.Bind != nil {
			p = n
		}
		if n.ID == id {
			return p, true
		}
		if found, ok := placeOf(n.Children, id, p); ok {
			return found, true
		}
	}
	return nil, false
}

// appRoot names the app's root layout in a place's address: /app/{app}/_app/{node}.
const appRoot = "_app"

func placeNode(r *http.Request, q *req) (*reasonr.UIScreen, *reasonr.UINode) {
	if r.PathValue("screen") == appRoot {
		// The app's root layout: the menu and what stands beside it — a
		// primitive there may call its command parameter (presence).
		sc := &reasonr.UIScreen{Nodes: q.app.Nodes}
		ref := r.PathValue("node")
		if id, err := strconv.Atoi(ref); err == nil {
			return sc, sc.Node(id)
		}
		return sc, byKey(sc.Nodes, ref)
	}
	sc := q.model.UI().Screen(r.PathValue("screen"))
	if sc == nil || !contains(q.app.Screens, sc.Name) {
		return nil, nil
	}
	ref := r.PathValue("node")
	if id, err := strconv.Atoi(ref); err == nil {
		return sc, sc.Node(id)
	}
	return sc, byKey(sc.Nodes, ref)
}

func byKey(nodes []reasonr.UINode, key string) *reasonr.UINode {
	for i := range nodes {
		if nodes[i].Key == key && nodes[i].Bind != nil {
			return &nodes[i]
		}
		if n := byKey(nodes[i].Children, key); n != nil {
			return n
		}
	}
	return nil
}

// placeQuery is GET /app/{app}/{screen}/{node}?args={…}[&param=name][&after=…]:
// a place query — the next page, filters — or a primitive's query
// parameter (search of EntityPicker).
func (s *Server) placeQuery(w http.ResponseWriter, r *http.Request, q *req) {
	sc, n := placeNode(r, q)
	if n == nil {
		http.NotFound(w, r)
		return
	}
	q.model.UsedPlace(q.app.Name, sc.Name, n.ID) // the usage (compiler plan 0057, T3)
	bind := n.Bind
	var via *kind.Method
	if name := r.URL.Query().Get("param"); name != "" {
		// The search may run for a caller the place's method is permitted.
		if p, _ := placeOf(sc.Nodes, n.ID, nil); p != nil {
			if vt, vm := methodOf(q.sc, p.Bind); vm != nil {
				via = &kind.Method{Type: vt.Ref, Method: vm.Ref}
			}
		}
		bind = nil
		for _, pv := range n.Params {
			if pv.Name == name && pv.Query != nil {
				bind = pv.Query
			}
		}
	}
	if bind == nil || bind.Command {
		http.NotFound(w, r)
		return
	}
	ti, mi := methodOf(q.sc, bind)
	if mi == nil && bind != n.Bind {
		ti, mi = externalOf(q.sc, bind)
	}
	if mi == nil || mi.Result == nil {
		http.NotFound(w, r)
		return
	}
	var after port.Position
	if v := r.URL.Query().Get("after"); v != "" {
		p, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			invalid(w, "after", "type")
			return
		}
		after = port.Position(p)
	}
	body := []byte(r.URL.Query().Get("args"))
	if len(body) == 0 {
		body = []byte("{}")
	}
	args, err := q.codec.DecodeArgs(q.a, mi.Params, body)
	if err != nil {
		invalidArgs(w, err)
		return
	}
	if mi.Stream {
		s.stream(w, r, q, ti, mi, via, args, after)
		return
	}
	out, err := s.x.Query(r.Context(), &kind.QueryRequest{Tenant: q.tenant, After: after, Via: via, Schema: q.sc,
		Call: reasonr.QueryCall{Type: ti.Ref, Query: mi.Ref, Args: args, Arena: q.a, Caller: q.caller}})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer out.Release()
	if len(out.Errors) > 0 {
		s.rejected(w, r, q, out.Arena, out.Errors, httpapi.ErrorStatus(out.Errors))
		return
	}
	st := &State{}
	if st.Data, err = q.codec.Append(nil, out.Arena, *mi.Result, out.Result); err != nil {
		s.fail(w, r, err)
		return
	}
	if bind == n.Bind {
		l := &loader{s: s, q: q, ctx: r.Context(), data: map[int]typed{}, out: map[string]*State{}}
		l.rows(n, typed{v: q.a.Copy(out.Arena, out.Result), t: *mi.Result}, st)
		if l.err != nil {
			s.fail(w, r, l.err)
			return
		}
	}
	data, err := json.Marshal(st)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, data)
}

// command is the body of a place POST: the target and the command arguments
// in canonical JSON, and the screen's parameters when the layout computes
// the target from them.
type command struct {
	Target json.RawMessage            `json:"target"`
	Args   json.RawMessage            `json:"args"`
	Params map[string]json.RawMessage `json:"params"`
	// Row is the row the place stands in, when the layout computes the
	// target from its fields ([Profile.Id(Key(kind: kind))].Configure in a
	// row): the client's, as a target the client sends itself would be.
	Row map[string]json.RawMessage `json:"row"`
}

// placeCommand is POST /app/{app}/{screen}/{node}[?param=name]: a place
// command, or a primitive's command parameter (a board moving a card) that
// the primitive calls for a row of its data; the response is as in the
// model API (RFC §31.3).
func (s *Server) placeCommand(w http.ResponseWriter, r *http.Request, q *req) {
	sc, n := placeNode(r, q)
	if n == nil {
		http.NotFound(w, r)
		return
	}
	q.model.UsedPlace(q.app.Name, sc.Name, n.ID, r.URL.Query().Get("param")) // the usage (compiler plan 0057, T3; a primitive's command, plan 0067)
	bind := n.Bind
	if name := r.URL.Query().Get("param"); name != "" {
		bind = nil
		for _, pv := range n.Params {
			if pv.Name == name && pv.Command != nil {
				bind = pv.Command
			}
		}
	}
	if bind == nil || !bind.Command {
		http.NotFound(w, r)
		return
	}
	ti, mi := methodOf(q.sc, bind)
	if mi == nil || ti.ID == reasonr.IDNone {
		http.NotFound(w, r)
		return
	}
	actor := ""
	if s.opts.Test && s.opts.Watch != nil {
		actor = s.actorText(q)
		cw := &captured{ResponseWriter: w, status: http.StatusOK}
		w = cw
		defer func() {
			if cw.args == nil {
				return // not decoded: no command ran
			}
			s.opts.Watch.Record(string(q.tenant), testwatch.Entry{App: q.app.Name, Screen: sc.Name, Node: n.ID,
				Type: ti.Name, Command: mi.Name, Actor: actor, ID: cw.id, Args: cw.args, Status: cw.status,
				Response: cw.body, At: time.Now()})
		}()
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.opts.MaxBody))
	if err != nil {
		http.Error(w, "request body: "+err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	var body command
	if err := json.Unmarshal(raw, &body); err != nil {
		invalid(w, "", "type")
		return
	}
	id := reasonr.None // a create command: the engine issues the identifier
	if t := bind.Target; t != nil && t.From == reasonr.UIFromExpr && t.Expr != nil && !mi.Create {
		// A target the layout computes — a constant identifier
		// ([Policy.Id("policy")].SetCap), or one from the screen's
		// parameters and me ([WeekPlan.Id(WeekKey(seller, monday))].Set):
		// the server's, not the client's.
		params, ok := s.bodyParams(q, sc, body.Params)
		if !ok {
			invalid(w, "params", "type")
			return
		}
		l := &loader{s: s, q: q, ctx: r.Context(), params: params, data: map[int]typed{}, out: map[string]*State{}, row: body.Row}
		if v, ok := l.expr(t.Expr, nil); ok && l.err == nil && v.Kind == reasonr.KindID && v.Type == ti.Ref {
			id = v
		}
	}
	if id.Kind == reasonr.KindNone && mi.Create && s.opts.Test && s.opts.Watch != nil && (len(body.Target) == 0 || string(body.Target) == "null") {
		// The manual test driver chose the identifier of the entity its
		// step creates (plan 0036): a person's create takes it.
		if t := s.opts.Watch.Target(string(q.tenant), ti.Name, mi.Name, actor); t != nil {
			body.Target = t
		}
	}
	if id.Kind == reasonr.KindNone && (!mi.Create || s.opts.Test && len(body.Target) > 0 && string(body.Target) != "null") {
		// In test mode a create command may name its identifier, as the model
		// API's POST /api/{Type}/{id}/{Command} does: the test chose it.
		if id, err = q.codec.Decode(q.a, reasonr.Type{Kind: reasonr.KindID, Ref: ti.Ref}, body.Target); err != nil {
			invalid(w, "target", "type")
			return
		}
	}
	if len(body.Args) == 0 {
		body.Args = []byte("{}")
	}
	args, err := q.codec.DecodeArgs(q.a, mi.Params, body.Args)
	if err != nil {
		path, rule := httpapi.ErrorPath(err)
		writeJSON(w, http.StatusOK, invalidBody(path, rule))
		return
	}
	if cw, ok := w.(*captured); ok {
		cw.args = body.Args
		if id.Kind == reasonr.KindID {
			cw.id, _ = q.codec.Append(nil, q.a, reasonr.Type{Kind: reasonr.KindID, Ref: ti.Ref}, id)
		}
	}
	ctx := r.Context()
	if q.acting != "" {
		ctx = kind.WithImpersonator(ctx, q.by)
	}
	res, err := s.x.Command(ctx, &kind.CommandRequest{Tenant: q.tenant, Idempotency: r.Header.Get("Idempotency-Key"), Schema: q.sc,
		Call: reasonr.CommandCall{Entity: ti.Ref, ID: id, Command: mi.Ref, Args: args, Arena: q.a, Caller: q.caller}})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer res.Release()
	if q.acting != "" {
		s.log.Info("a command acting as another actor", "tenant", string(q.tenant), "app", q.app.Name, "command", ti.Name+"."+mi.Name,
			"actor", auth.CallerText(q.a, q.caller), "by", q.acting, "position", uint64(res.Position), "rejected", len(res.Errors) > 0)
	}
	if len(res.Errors) > 0 {
		s.rejected(w, r, q, res.Arena, res.Errors, http.StatusOK)
		return
	}
	b := append([]byte(`{"status":"accepted","position":"`), strconv.FormatUint(uint64(res.Position), 10)...)
	b = append(b, '"')
	if res.ID.Kind == reasonr.KindID {
		b = append(b, `,"id":`...)
		at := len(b)
		if b, err = q.codec.Append(b, res.Arena, reasonr.Type{Kind: reasonr.KindID, Ref: res.ID.Type}, res.ID); err != nil {
			s.fail(w, r, err)
			return
		}
		if cw, ok := w.(*captured); ok {
			cw.id = append([]byte(nil), b[at:]...)
		}
	}
	b = append(b, `,"notifications":[`...)
	for i, nt := range res.Notifications {
		if i > 0 {
			b = append(b, ',')
		}
		if b, err = httpapi.AppendNotification(b, q.codec, res.Arena, nt); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, append(b, "]}"...))
}

// rejected answers business errors as the model API does, with the status
// given: a rejected command is 200, an answer the form shows rather than a
// failed request the browser logs; a query keeps the model API's status.
func (s *Server) rejected(w http.ResponseWriter, r *http.Request, q *req, a *reasonr.Arena, errs []reasonr.BusinessError, status int) {
	b := []byte(`{"status":"rejected","errors":[`)
	for i, be := range errs {
		if i > 0 {
			b = append(b, ',')
		}
		var err error
		if b, err = httpapi.AppendError(b, q.codec, a, be); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	writeJSON(w, status, append(b, "]}"...))
}

// invalidArgs answers 400 for an argument decoding error.
func invalidArgs(w http.ResponseWriter, err error) {
	path, rule := httpapi.ErrorPath(err)
	invalid(w, path, rule)
}

// captured keeps a place command's answer for the test journal.
type captured struct {
	http.ResponseWriter
	status   int
	body     []byte
	id, args json.RawMessage
}

func (c *captured) WriteHeader(code int) {
	c.status = code
	c.ResponseWriter.WriteHeader(code)
}

func (c *captured) Write(b []byte) (int, error) {
	c.body = append(c.body, b...)
	return c.ResponseWriter.Write(b)
}

// actorText is the caller's actor as Type:id, as a test names it; "" — a
// caller by roles only.
func (s *Server) actorText(q *req) string {
	c := q.caller.Subject
	if c.Kind != reasonr.KindID {
		return ""
	}
	ti := q.sc.Type(c.Type)
	b, err := q.codec.Append(nil, q.a, reasonr.Type{Kind: reasonr.KindID, Ref: c.Type}, c)
	if ti == nil || err != nil {
		return ""
	}
	return ti.Name + ":" + strings.Trim(string(b), `"`)
}

// bodyParams decodes the screen parameters a command's body carries, by
// the screen's types; a parameter not sent is none.
func (s *Server) bodyParams(q *req, sc *reasonr.UIScreen, raw map[string]json.RawMessage) (map[string]reasonr.Value, bool) {
	out := map[string]reasonr.Value{}
	for _, p := range sc.Params {
		v, given := raw[p.Name]
		if !given || string(v) == "null" {
			out[p.Name] = reasonr.None
			continue
		}
		t, err := typeOf(q.sc, p.Type)
		if err != nil {
			return nil, false
		}
		x, err := q.codec.Decode(q.a, t, v)
		if err != nil {
			return nil, false
		}
		out[p.Name] = x
	}
	return out, true
}

// stream answers a place's query of stream<T> (compiler plan 0047): the
// download of a report, in the format the request asks for.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, q *req, ti *reasonr.TypeInfo, mi *reasonr.MethodInfo,
	via *kind.Method, args reasonr.Record, after port.Position) {
	row := q.sc.Type(mi.Result.Ref)
	if row == nil {
		http.NotFound(w, r)
		return
	}
	out, err := streamout.New(w, r, mi.Name, row, q.codec)
	if errors.Is(err, streamout.ErrFormat) {
		invalid(w, "format", "enum")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	res, err := s.x.Query(r.Context(), &kind.QueryRequest{Tenant: q.tenant, After: after, Via: via, Schema: q.sc,
		Call: reasonr.QueryCall{Type: ti.Ref, Query: mi.Ref, Args: args, Arena: q.a, Caller: q.caller, Stream: out.Sink}})
	if res != nil {
		defer res.Release()
	}
	switch {
	case err != nil && !out.Started():
		s.fail(w, r, err)
	case err != nil:
		out.Fail(err)
	case len(res.Errors) > 0 && !out.Started():
		s.rejected(w, r, q, res.Arena, res.Errors, httpapi.ErrorStatus(res.Errors))
	default:
		out.Close()
	}
}
