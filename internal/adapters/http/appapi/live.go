package appapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/livehub"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Live screens (compiler plan 0049, T4): GET /app/{app}/{screen} with
// Accept: text/event-stream streams a screen that has live nodes — its data
// first (event: data, as GET answers it), then, whenever a committed change
// touches what the live nodes read, a patch of the nodes that changed
// (event: patch). A node's rows come as row patches when they are rows of
// one identifier field, the node's state whole otherwise:
//
//	event: patch
//	data: {"position":"…","nodes":{"3":{"rows":{"key":"rideId","upsert":[…],"remove":[…]},"visible":{…}},"5":{"state":{…}}}}
//
// Watchers of one screen, with the same parameters and caller, share one
// rerun; a gateway serves them, so a thousand watchers of a dispatch board
// load the processes that commit with nothing.

// hasLiveNode reports whether a screen has a node bound with live: true.
func hasLiveNode(nodes []reasonr.UINode) bool {
	for i := range nodes {
		n := &nodes[i]
		if n.Bind != nil && !n.Bind.Command && isLive(n) || hasLiveNode(n.Children) {
			return true
		}
	}
	return false
}

func (s *Server) liveScreen(w http.ResponseWriter, r *http.Request, q *req, sc *reasonr.UIScreen) {
	rc := http.NewResponseController(w)
	fl := livehub.Flusher{RC: rc}
	_ = rc.SetWriteDeadline(time.Time{}) // a stream outlives the server's write timeout
	// A shared rerun outlives this request: it reads with a request of its
	// own, the caller's subject in an arena of its own.
	own := reasonr.NewArena()
	subject := ""
	if q.caller.Subject.Ref.Len > 0 && q.caller.Subject.Kind != reasonr.KindRecord {
		subject = q.a.Text(q.caller.Subject)
	}
	caller := q.caller
	caller.Subject = own.Copy(q.a, caller.Subject)
	base := *q
	query := r.URL.Query()
	query.Del("after")
	run := func(ctx context.Context, after port.Position) ([]byte, error) {
		a := reasonr.GetArena()
		defer reasonr.PutArena(a)
		rq := base
		rq.a, rq.caller = a, caller
		rq.caller.Subject = a.Copy(own, caller.Subject)
		pr := httptest.NewRequest(http.MethodGet, "/?"+query.Encode(), nil)
		params, ok := s.screenParams(httptest.NewRecorder(), pr, &rq, sc)
		if !ok {
			return nil, errBadParams
		}
		return s.screenData(ctx, &rq, sc, params, after)
	}
	key := livehub.Key{Tenant: q.tenant, Query: q.app.Name + "/" + sc.Name, Args: sortedQuery(query),
		Caller: livehub.CallerKey(q.caller) + "/" + subject + "/" + q.acting}
	first := s.lives.Last(key)
	if first == nil {
		var err error
		if first, err = run(r.Context(), 0); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(sse("data", first))
	fl.Flush()
	s.lives.Follow()
	lq, ch, poll := s.lives.Join(key, liveReads(q.sc, sc.Nodes), run, first)
	heart := time.NewTicker(s.lives.Opts().Heartbeat)
	defer heart.Stop()
	var tick <-chan time.Time
	if poll {
		t := time.NewTicker(s.lives.Opts().Poll)
		defer t.Stop()
		tick = t.C
	} else {
		defer s.lives.Leave(lq, ch)
	}
	last := first
	send := func(b []byte) bool {
		p, err := screenPatch(last, b)
		if err != nil {
			p = sse("data", b)
		}
		last = b
		if _, err := w.Write(p); err != nil {
			return false
		}
		fl.Flush()
		return true
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			if !send(b) {
				return
			}
		case <-tick:
			b, err := run(r.Context(), 0)
			if err == nil && !bytes.Equal(b, last) && !send(b) {
				return
			}
		case <-heart.C:
			if _, err := w.Write([]byte(": keep\n\n")); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// errBadParams: a rerun's parameters no longer decode (a model changed).
var errBadParams = errors.New("appapi: the screen's parameters do not decode")

// sse is a server-sent event of a name with its data.
func sse(event string, data []byte) []byte {
	b := append([]byte("event: "+event+"\ndata: "), data...)
	return append(b, "\n\n"...)
}

// sortedQuery is the query string of the screen's parameters, sorted: the
// watchers of one screen with the same parameters share a rerun.
func sortedQuery(v map[string][]string) string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		vs := slices.Clone(v[k])
		sort.Strings(vs)
		b.WriteString(k + "=" + strings.Join(vs, ",") + "&")
	}
	return b.String()
}

// screenPatch is the patch event from a screen's data to the next: the
// nodes whose state changed, each as row patches when its data are rows of
// one identifier field and nothing else of it changed, its whole state
// otherwise (null — a node gone).
func screenPatch(prev, next []byte) ([]byte, error) {
	var p, n Data
	if err := json.Unmarshal(prev, &p); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(next, &n); err != nil {
		return nil, err
	}
	nodes := map[string]json.RawMessage{}
	for k, ns := range n.Nodes {
		ps := p.Nodes[k]
		nb, err := json.Marshal(ns)
		if err != nil {
			return nil, err
		}
		if ps != nil {
			pb, err := json.Marshal(ps)
			if err != nil {
				return nil, err
			}
			if bytes.Equal(pb, nb) {
				continue
			}
			if patch, ok := nodeRows(ps, ns); ok {
				nodes[k] = patch
				continue
			}
		}
		nodes[k] = append(append([]byte(`{"state":`), nb...), '}')
	}
	for k := range p.Nodes {
		if _, ok := n.Nodes[k]; !ok {
			nodes[k] = json.RawMessage(`{"state":null}`)
		}
	}
	body, err := json.Marshal(struct {
		Position string                     `json:"position,omitempty"`
		Nodes    map[string]json.RawMessage `json:"nodes"`
	}{n.Position, nodes})
	if err != nil {
		return nil, err
	}
	return sse("patch", body), nil
}

// nodeRows is a row patch between two states of a node that differ only by
// their data's rows (a list, or a page's items), known by one identifier
// field, and by the rows' visibility of their nodes, which comes whole;
// ok is false otherwise.
func nodeRows(p, n *State) ([]byte, bool) {
	pc, nc := *p, *n
	pc.Data, nc.Data, pc.Rows, nc.Rows = nil, nil, nil, nil
	pb, _ := json.Marshal(pc)
	nb, _ := json.Marshal(nc)
	if !bytes.Equal(pb, nb) {
		return nil, false // the node itself changed
	}
	page := bytes.HasPrefix(bytes.TrimSpace(n.Data), []byte("{"))
	key := rowField(n.Data, page)
	if key == "" {
		return nil, false
	}
	patch, ok := livehub.RowPatch(p.Data, n.Data, key, page)
	if !ok {
		return nil, false
	}
	patch = bytes.TrimSuffix(bytes.TrimPrefix(patch, []byte("event: patch\ndata: ")), []byte("\n\n"))
	out := append([]byte(`{"rows":`), patch...)
	if len(n.Rows) > 0 || len(p.Rows) > 0 {
		vis, err := json.Marshal(n.Rows)
		if err != nil {
			return nil, false
		}
		out = append(append(out, `,"visible":`...), vis...)
	}
	return append(out, '}'), true
}

// rowField is the identifier field of a node's rows: the first field
// ending in Id that every row has, with a value each of its own; "" — none.
func rowField(data json.RawMessage, page bool) string {
	var rows []map[string]json.RawMessage
	if page {
		var pg struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		if json.Unmarshal(data, &pg) != nil {
			return ""
		}
		rows = pg.Items
	} else if json.Unmarshal(data, &rows) != nil {
		return ""
	}
	if len(rows) == 0 {
		return ""
	}
	var names []string
	for k := range rows[0] {
		if strings.HasSuffix(k, "Id") || k == "id" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	for _, k := range names {
		seen := map[string]bool{}
		ok := true
		for _, r := range rows {
			v, has := r[k]
			if !has || seen[string(v)] {
				ok = false
				break
			}
			seen[string(v)] = true
		}
		if ok {
			return k
		}
	}
	return ""
}
