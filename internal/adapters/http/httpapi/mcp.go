package httpapi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/egress"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The model's MCP server (RFC §31.3.2): the interface for AI agents working
// on behalf of a user or a role. The protocol is MCP Streamable HTTP
// (JSON-RPC 2.0 in POST /mcp, the response is JSON). Tools are the public
// commands and queries available to the caller; a call goes through the
// same handlers as /api, with the same authentication and retry key. No
// resources or templates: all reading is query tools.

// MCPProtocol is the server's MCP protocol version.
const MCPProtocol = "2025-06-18"

// mcpKey marks an /api call from an MCP tool (in the request context).
type mcpKey struct{}

func fromMCP(ctx context.Context) bool { return ctx.Value(mcpKey{}) != nil }

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// mcp — POST /mcp.
func (s *Server) mcp(w http.ResponseWriter, r *http.Request, c *call) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.opts.MaxBody))
	if err != nil {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil || req.JSONRPC != "2.0" || req.Method == "" {
		rpcReply(w, nil, nil, &rpcError{Code: -32700, Message: "expected a JSON-RPC 2.0 request"})
		return
	}
	if len(req.ID) == 0 { // a client notification: notifications/initialized and others
		w.WriteHeader(http.StatusAccepted)
		return
	}
	// Every request needs the caller's credentials, initialize too: an agent
	// without a token, or with an expired one, gets 401 naming the resource
	// metadata, and signs in by it (the MCP authorization).
	a := reasonr.GetArena()
	defer reasonr.PutArena(a)
	if len(s.opts.Issuers) > 0 {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.resourceMetadata(r)+`"`)
	}
	_, caller, sc, ok := s.authenticate(w, r, c, a, false)
	if !ok {
		return
	}
	w.Header().Del("WWW-Authenticate")
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := MCPProtocol
		if p.ProtocolVersion != "" && p.ProtocolVersion < MCPProtocol {
			version = p.ProtocolVersion
		}
		id := make([]byte, 16)
		_, _ = rand.Read(id)
		w.Header().Set("Mcp-Session-Id", hex.EncodeToString(id))
		rpcReply(w, req.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "reasonr", "version": "1"},
			"instructions":    "The tools are the model commands and queries available to you. Commands change data; ask the user before a destructive one.",
		}, nil)
	case "ping":
		rpcReply(w, req.ID, map[string]any{}, nil)
	case "tools/list":
		list := tools(sc, caller)
		if slices.Contains(caller.Roles, OperatorRole) && s.deps.Switches != nil && s.deps.Switches.Store != nil {
			list = append(list, operatorTools()...)
		}
		rpcReply(w, req.ID, map[string]any{"tools": list}, nil)
	case "tools/call":
		s.mcpCall(w, r, req, c, caller, sc)
	default:
		rpcReply(w, req.ID, nil, &rpcError{Code: -32601, Message: "no method " + req.Method})
	}
}

// tools are the caller's tools: public commands and queries whose access
// the caller can pass (like UI places), by name; @mcp(hidden) keeps one out.
func tools(sc *reasonr.Schema, caller reasonr.Caller) []map[string]any {
	out := []map[string]any{}
	for i := range sc.Types {
		ti := &sc.Types[i]
		if ti.Kind == reasonr.TypeExternal {
			continue
		}
		for j := range ti.Methods {
			mi := &ti.Methods[j]
			switch {
			case !mi.Public, mi.MCPHidden, mi.Kind != reasonr.MethodCommand && mi.Kind != reasonr.MethodQuery,
				mi.Kind == reasonr.MethodQuery && mi.Result == nil, !mayCall(sc, mi, caller),
				mi.Stream: // a stream is a download, not an answer an agent reads (compiler plan 0047)
				continue
			}
			out = append(out, reasonr.Tool(sc, ti, mi))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["name"].(string) < out[j]["name"].(string) })
	return out
}

// mayCall reports whether the caller can pass a method's access: any
// authenticated caller, self and field — the interpreter checks; an actor
// — the caller itself or one acting as it by an ACL; a role — among the
// caller's roles.
func mayCall(sc *reasonr.Schema, mi *reasonr.MethodInfo, c reasonr.Caller) bool {
	for _, acc := range mi.Access {
		switch acc.Kind {
		case reasonr.AccessAny, reasonr.AccessSelf, reasonr.AccessField:
			return true
		case reasonr.AccessActor:
			if ti := sc.Type(acc.Actor); ti != nil && ti.ActsAs(c.Actor) {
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

// mcpCall is tools/call: a call of this server's /api from the request's caller.
func (s *Server) mcpCall(w http.ResponseWriter, r *http.Request, req rpcRequest, c *call, caller reasonr.Caller, sc *reasonr.Schema) {
	var p struct {
		Name      string                     `json:"name"`
		Arguments map[string]json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		rpcReply(w, req.ID, nil, &rpcError{Code: -32602, Message: "wrong tools/call parameters"})
		return
	}
	key := ""
	if sid := r.Header.Get("Mcp-Session-Id"); sid != "" { // an agent repeats a call — the same response
		key = "mcp:" + sid + ":" + string(req.ID)
	}
	// The agent's model is external (compiler plan 0054): the values it
	// passes back as placeholders are given back, the answer is masked.
	guard := s.mcpEgress(r, c.tenant)
	defer guard.Close()
	for k, v := range p.Arguments {
		p.Arguments[k] = guard.RehydrateJSON(v)
	}
	out, code, err := map[string]any(nil), http.StatusOK, (*rpcError)(nil)
	if o, ok, oerr := s.operatorCall(r, c, caller, p.Name, p.Arguments); ok {
		out, err = o, oerr
		if o != nil && o["error"] != nil {
			code = http.StatusBadRequest
		}
	} else {
		out, code, err = s.callTool(r, p.Name, p.Arguments, key)
		if err == nil {
			var mi *reasonr.MethodInfo
			if i := strings.LastIndex(p.Name, "."); i > 0 {
				mi = s.method(r, p.Name[:i], p.Name[i+1:])
			}
			if sc != nil {
				masked, merr := s.maskTool(r.Context(), guard, sc, mi, out)
				var blocked *egress.Blocked
				switch {
				case errors.As(merr, &blocked):
					out, code = map[string]any{"error": blocked.Error()}, http.StatusForbidden
				case merr != nil:
					err = &rpcError{Code: -32603, Message: merr.Error()}
				default:
					out = masked
				}
			}
		}
	}
	if err != nil {
		rpcReply(w, req.ID, nil, err)
		return
	}
	text, _ := json.Marshal(out)
	rpcReply(w, req.ID, map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": string(text)}},
		"structuredContent": out,
		"isError":           code != http.StatusOK,
	}, nil)
}

// callTool calls a tool — a public command or query, Type.Method — through
// this server's /api with the request's caller: the same handlers,
// authentication and retry key (key, "" — none). It gives the answer, the
// status of the call and a fault of the call itself.
func (s *Server) callTool(r *http.Request, name string, args map[string]json.RawMessage, key string) (map[string]any, int, *rpcError) {
	i := strings.LastIndex(name, ".")
	if i < 0 {
		return nil, 0, &rpcError{Code: -32602, Message: "no tool " + name}
	}
	typ, method := name[:i], name[i+1:]
	mi := s.method(r, typ, method)
	if mi != nil && mi.MCPHidden { // @mcp(hidden): not a tool
		return nil, 0, &rpcError{Code: -32602, Message: "no tool " + name}
	}
	a := map[string]json.RawMessage{}
	for k, v := range args {
		a[k] = v
	}
	var in *http.Request
	query := false
	if id, ok := a["id"]; ok {
		delete(a, "id")
		var text string
		if json.Unmarshal(id, &text) != nil {
			text = string(id)
		}
		body, _ := json.Marshal(a)
		in = httptest.NewRequest(http.MethodPost, "/api/"+url.PathEscape(typ)+"/"+url.PathEscape(text)+"/"+url.PathEscape(method), bytes.NewReader(body))
	} else if mi != nil && mi.Kind == reasonr.MethodCommand {
		body, _ := json.Marshal(a)
		in = httptest.NewRequest(http.MethodPost, "/api/"+url.PathEscape(typ)+"/"+url.PathEscape(method), bytes.NewReader(body))
	} else {
		q := url.Values{}
		for k, v := range a {
			var text string
			if json.Unmarshal(v, &text) != nil {
				text = string(v)
			}
			q.Set(k, text)
		}
		query = true
		in = httptest.NewRequest(http.MethodGet, "/api/"+url.PathEscape(typ)+"/"+url.PathEscape(method)+"?"+q.Encode(), nil)
	}
	in = in.WithContext(context.WithValue(r.Context(), mcpKey{}, true))
	for _, h := range []string{"Authorization", VersionHeader, TimeOffsetHeader, "X-Reasonr-Tenant"} {
		if v := r.Header.Get(h); v != "" {
			in.Header.Set(h, v)
		}
	}
	if key != "" {
		in.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	s.apiHandler().ServeHTTP(rec, in)
	var out map[string]any
	switch {
	case rec.Code == http.StatusOK && query: // any JSON: an object, a list, a value
		out = map[string]any{"result": json.RawMessage(rec.Body.Bytes())}
	case json.Unmarshal(rec.Body.Bytes(), &out) != nil:
		return nil, 0, &rpcError{Code: -32603, Message: strings.TrimSpace(rec.Body.String())}
	case rec.Code == http.StatusOK, out["status"] == "rejected":
	case rec.Code == http.StatusNotFound:
		return nil, 0, &rpcError{Code: -32602, Message: "no tool " + name}
	default:
		return nil, 0, &rpcError{Code: -32603, Message: strings.TrimSpace(rec.Body.String())}
	}
	return out, rec.Code, nil
}

// isCommand reports whether the method is a command (a create command has no id).
// method returns a method of the caller's model, or nil.
func (s *Server) method(r *http.Request, typ, name string) *reasonr.MethodInfo {
	a := reasonr.GetArena()
	defer reasonr.PutArena(a)
	if s.auth == nil {
		return nil
	}
	tenant, _, err := s.auth.Authenticate(r.Context(), credentials(r, r.Header.Get("Authorization")), a)
	if err != nil {
		return nil
	}
	sc, err := s.x.Schema(tenant)
	if err != nil {
		return nil
	}
	_, mi := sc.Method(typ, name)
	return mi
}

func rpcReply(w http.ResponseWriter, id json.RawMessage, result any, rerr *rpcError) {
	resp := map[string]any{"jsonrpc": "2.0", "id": id}
	if rerr != nil {
		resp["error"] = rerr
	} else {
		resp["result"] = result
	}
	b, _ := json.Marshal(resp)
	writeJSON(w, http.StatusOK, b)
}

// protectedResource is the protected resource metadata (RFC 9728) for MCP
// clients: where to get a token; the server itself is the resource server.
func (s *Server) protectedResource(w http.ResponseWriter, r *http.Request) {
	// An issuer per tenant ({tenant}, a realm per tenant) is the tenant's
	// the request names: ?tenant= or X-Reasonr-Tenant, the default one else.
	tenant := cmp.Or(r.URL.Query().Get("tenant"), r.Header.Get("X-Reasonr-Tenant"), string(port.DefaultTenant))
	servers := make([]string, len(s.opts.Issuers))
	for i, iss := range s.opts.Issuers {
		servers[i] = strings.Replace(iss, "{tenant}", tenant, 1)
	}
	b, _ := json.Marshal(map[string]any{
		"resource":                 origin(r) + "/mcp",
		"authorization_servers":    servers,
		"bearer_methods_supported": []string{"header"},
	})
	writeJSON(w, http.StatusOK, b)
}

// resourceMetadata is the address of the protected resource metadata for
// a request to /mcp, with the tenant it names.
func (s *Server) resourceMetadata(r *http.Request) string {
	u := origin(r) + "/.well-known/oauth-protected-resource"
	if t := cmp.Or(r.URL.Query().Get("tenant"), r.Header.Get("X-Reasonr-Tenant")); t != "" {
		u += "?tenant=" + url.QueryEscape(t)
	}
	return u
}

// origin is the scheme and the host the request came to.
func origin(r *http.Request) string {
	if r.TLS == nil {
		return "http://" + r.Host
	}
	return "https://" + r.Host
}
