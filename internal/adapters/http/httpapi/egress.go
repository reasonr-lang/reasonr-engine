package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/egress"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// noGuard is the guard without a policy: everything goes through.
var noGuard = &egress.Guard{Mode: egress.Allow}

// egress is a conversation's session of the guard (compiler plan 0054):
// the request's tenant and language.
func (s *Server) egress(via string, r *http.Request, tenant port.Tenant) *egress.Session {
	g := s.opts.Egress
	if g == nil {
		g = noGuard
	}
	return g.Session(via, tenant, language(r))
}

// mcpEgress is an MCP session's guard: an agent's calls across a session
// share its placeholders, so the values it passes back are given back.
func (s *Server) mcpEgress(r *http.Request, tenant port.Tenant) *egress.Session {
	g := s.opts.Egress
	if g == nil {
		return noGuard.Session("mcp", "", "")
	}
	key := r.Header.Get("Mcp-Session-Id")
	if key == "" { // a client without sessions: by its credentials
		h := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		key = "auth:" + hex.EncodeToString(h[:12])
	}
	return g.Keep("mcp:"+string(tenant)+":"+key, "mcp", tenant, language(r))
}

// language is the request's language: Accept-Language's first, English by default.
func language(r *http.Request) string {
	tag, _, _ := strings.Cut(r.Header.Get("Accept-Language"), ",")
	tag, _, _ = strings.Cut(strings.TrimSpace(tag), ";")
	if tag == "" {
		return "en"
	}
	return tag
}

// maskTool masks a tool's answer: a query's result by its type; a
// command's notifications by their parameters.
func (s *Server) maskTool(ctx context.Context, g *egress.Session, sc *reasonr.Schema, mi *reasonr.MethodInfo, out map[string]any) (map[string]any, error) {
	if g.Allowed() || out == nil {
		return out, nil
	}
	masked := make(map[string]any, len(out))
	for k, v := range out {
		masked[k] = v
	}
	if raw, ok := out["result"].(json.RawMessage); ok && mi != nil && mi.Result != nil {
		m, err := g.Answer(ctx, sc, *mi.Result, raw, mi.SensitiveResult, mi.FreeTextResult)
		if err != nil {
			return nil, err
		}
		masked["result"] = json.RawMessage(m)
	}
	if list, ok := out["notifications"].([]any); ok {
		var notes []any
		for _, n := range list {
			nm, ok := n.(map[string]any)
			if !ok {
				notes = append(notes, n)
				continue
			}
			typ, _ := nm["type"].(string)
			name, _ := nm["name"].(string)
			args, _ := nm["args"].(map[string]any)
			if ti := typeByName(sc, typ); ti != nil && args != nil {
				for j := range ti.Methods {
					if ti.Methods[j].Name == name {
						a, err := g.Fields(ctx, sc, ti.Short()+"."+name, ti.Methods[j].Params, args)
						if err != nil {
							return nil, err
						}
						cp := map[string]any{}
						for k, v := range nm {
							cp[k] = v
						}
						cp["args"] = a
						nm = cp
					}
				}
			}
			notes = append(notes, nm)
		}
		masked["notifications"] = notes
	}
	return masked, nil
}

// typeByName is a type by its full or short name.
func typeByName(sc *reasonr.Schema, name string) *reasonr.TypeInfo {
	for i := range sc.Types {
		if ti := &sc.Types[i]; ti.Name == name || ti.Short() == name {
			return ti
		}
	}
	return nil
}
