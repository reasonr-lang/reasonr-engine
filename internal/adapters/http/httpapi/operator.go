package httpapi

import (
	"encoding/json"
	"net/http"
	"slices"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// OperatorRole is the role of the operator API (compiler plan 0048, §5):
// the run-time switches of the logs and the traces.
const OperatorRole = "operator"

// The operator API:
//
//	GET    /_operator/telemetry — the switches and the values in effect
//	POST   /_operator/telemetry {"set": {"logs.level": "info"}, "scope": {...}, "for": "2h"}
//	DELETE /_operator/telemetry {"keys": ["logs.level"], "scope": {...}} — no keys: every switch of the scope
//
// Every change goes to the switches' journal with the caller as its author.

// telemetryRequest is a change of the switches through the operator API or its MCP tools.
type telemetryRequest struct {
	Set   map[string]string   `json:"set,omitempty"`
	Keys  []string            `json:"keys,omitempty"`
	Scope port.TelemetryScope `json:"scope"`
	For   string              `json:"for,omitempty"` // a duration; "0" — never ends
}

// operator authenticates an operator: a caller with the role operator.
func (s *Server) operator(w http.ResponseWriter, r *http.Request, c *call) (reasonr.Caller, bool) {
	a := reasonr.GetArena()
	defer reasonr.PutArena(a)
	_, caller, _, ok := s.authenticate(w, r, c, a, false)
	if !ok {
		return caller, false
	}
	if !slices.Contains(caller.Roles, OperatorRole) {
		writeJSON(w, http.StatusForbidden, []byte(`{"status":"rejected","errors":[{"name":"forbidden","args":{}}]}`))
		return caller, false
	}
	if s.deps.Switches == nil || s.deps.Switches.Store == nil {
		http.Error(w, "the main store keeps no telemetry switches", http.StatusNotImplemented)
		return caller, false
	}
	return caller, true
}

func (s *Server) operatorTelemetry(w http.ResponseWriter, r *http.Request, c *call) {
	caller, ok := s.operator(w, r, c)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		out, err := s.telemetryShow(r)
		if err != nil {
			s.fail(w, r, c, err)
			return
		}
		b, _ := json.Marshal(out)
		writeJSON(w, http.StatusOK, b)
	default:
		var req telemetryRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
			http.Error(w, "a JSON body {set|keys, scope, for} is expected", http.StatusBadRequest)
			return
		}
		changes, err := s.telemetryChange(r, req, r.Method == http.MethodDelete, by(c, caller))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]string{"error": err.Error()}))
			return
		}
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"changes": changes}))
	}
}

// by names the author of a change: the caller as the request log names it.
func by(c *call, caller reasonr.Caller) string {
	if c != nil && c.caller != "" {
		return c.caller
	}
	if len(caller.Roles) > 0 {
		return "role=" + caller.Roles[0]
	}
	return "api"
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// telemetryShow is the switches and the environment's values in effect.
func (s *Server) telemetryShow(r *http.Request) (map[string]any, error) {
	sw := s.deps.Switches
	list, err := sw.Store.TelemetrySwitches(r.Context())
	if err != nil {
		return nil, err
	}
	if err := sw.Load(r.Context()); err != nil {
		return nil, err
	}
	eff := map[string]any{}
	for _, key := range []string{obs.KeyLogsLevel, obs.KeyTracesSample} {
		v, from := sw.Effective(key, obs.Call{})
		eff[key] = map[string]string{"value": v, "from": from}
	}
	return map[string]any{"switches": list, "environment": eff}, nil
}

// telemetryChange applies a change of the switches and journals it.
func (s *Server) telemetryChange(r *http.Request, req telemetryRequest, reset bool, author string) ([]port.TelemetryChange, error) {
	sw := s.deps.Switches
	ctx := r.Context()
	var forD time.Duration
	if req.For != "" {
		d, err := time.ParseDuration(req.For)
		if err != nil {
			return nil, err
		}
		forD = d
		if d == 0 {
			forD = -1
		}
	}
	old := map[string]string{}
	if list, err := sw.Store.TelemetrySwitches(ctx); err == nil {
		for _, x := range list {
			if x.Scope == req.Scope {
				old[x.Key] = x.Value
			}
		}
	}
	now := time.Now().UTC()
	var changes []port.TelemetryChange
	switch {
	case reset && len(req.Keys) == 0:
		changes = append(changes, port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Scope: req.Scope}, Reset: true})
	case reset:
		for _, k := range req.Keys {
			if k != obs.KeyLogsLevel && k != obs.KeyTracesSample {
				return nil, obs.CheckSwitch(k, "")
			}
			changes = append(changes, port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Key: k, Scope: req.Scope}, Reset: true, Old: old[k]})
		}
	default:
		if len(req.Set) == 0 {
			return nil, obs.CheckSwitch("", "")
		}
		for k, v := range req.Set {
			if err := obs.CheckSwitch(k, v); err != nil {
				return nil, err
			}
			changes = append(changes, port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Key: k, Value: v, Scope: req.Scope,
				Expires: obs.Expires(k, v, now, forD)}, Old: old[k]})
		}
	}
	for i := range changes {
		changes[i].By, changes[i].At = author, now
		if err := sw.Store.ChangeTelemetry(ctx, changes[i]); err != nil {
			return nil, err
		}
	}
	return changes, sw.Load(ctx)
}

// operatorTools are the operator's MCP tools: the switches.
func operatorTools() []map[string]any {
	scope := map[string]any{"type": "object", "properties": map[string]any{
		"tenant":  map[string]any{"type": "string", "description": "a data tenant"},
		"context": map[string]any{"type": "string", "description": "a bounded context"},
		"method":  map[string]any{"type": "string", "description": "a method: Context.Type.Method"},
	}}
	return []map[string]any{
		{"name": "operator.telemetry_show", "description": "The run-time switches of the logs and the traces, and the environment's values in effect.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
		{"name": "operator.telemetry_set", "description": "Turn detail on where an incident is: logs.level (debug, info, warn, error, critical, fatal) or traces.sample (0%–100%) for a scope, for a while (a switch that adds detail without for lives 24 hours).",
			"inputSchema": map[string]any{"type": "object", "required": []string{"set"}, "properties": map[string]any{
				"set":   map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"scope": scope,
				"for":   map[string]any{"type": "string", "description": "a duration: 30m, 2h; 0 — never ends"},
			}}},
		{"name": "operator.telemetry_reset", "description": "Remove switches of a scope: the keys named, or every one.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
				"keys":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"scope": scope,
			}}},
	}
}

// operatorCall is a call of an operator's MCP tool; ok is false for another tool.
func (s *Server) operatorCall(r *http.Request, c *call, caller reasonr.Caller, name string, args map[string]json.RawMessage) (map[string]any, bool, *rpcError) {
	switch name {
	case "operator.telemetry_show", "operator.telemetry_set", "operator.telemetry_reset":
	default:
		return nil, false, nil
	}
	if !slices.Contains(caller.Roles, OperatorRole) || s.deps.Switches == nil || s.deps.Switches.Store == nil {
		return nil, true, &rpcError{Code: -32602, Message: "no tool " + name}
	}
	if name == "operator.telemetry_show" {
		out, err := s.telemetryShow(r)
		if err != nil {
			return nil, true, &rpcError{Code: -32603, Message: err.Error()}
		}
		return out, true, nil
	}
	raw, _ := json.Marshal(args)
	var req telemetryRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, true, &rpcError{Code: -32602, Message: err.Error()}
	}
	changes, err := s.telemetryChange(r, req, name == "operator.telemetry_reset", by(c, caller)+" (mcp)")
	if err != nil {
		return map[string]any{"error": err.Error()}, true, nil
	}
	return map[string]any{"changes": changes}, true, nil
}
