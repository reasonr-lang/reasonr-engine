package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestStreamAPI: a query of stream<T> answers through the HTTP API with
// its items as they come — NDJSON, CSV, XLSX by the format asked — and an
// unknown format is an invalid argument.
func TestStreamAPI(t *testing.T) {
	base, stop := server(t, "--model", testmodels.Dir("analytics"), "--test")
	defer stop()
	const admin = "Test role=admin"
	for i, c := range []string{"economy", "comfort", "economy"} {
		id := "00000000-0000-4000-8000-00000000000" + string(rune('1'+i))
		if code, body := call(t, base, "POST", "/api/Ride/"+id+"/Complete", admin, `{"classCode":"`+c+`","amount":"10","minutesLate":7,"driver":"d"}`); code != 200 {
			t.Fatalf("Complete: %d %s", code, body)
		}
	}
	get := func(query, accept string) (int, http.Header, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", base+"/api/Ride/Export"+query, nil)
		req.Header.Set("Authorization", admin)
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(b)
	}
	code, h, body := get("", "")
	if code != 200 || h.Get("Content-Type") != "application/x-ndjson" || strings.Count(body, "\n") != 2 || !strings.Contains(body, `"classCode":"economy"`) || !strings.Contains(body, `"rides":2`) {
		t.Fatalf("ndjson: %d %s %q", code, h, body)
	}
	code, h, body = get("?format=csv", "")
	if code != 200 || !strings.Contains(h.Get("Content-Disposition"), "Export.csv") || !strings.HasPrefix(body, "day,classCode,rides,fares,late,avgFare\n") {
		t.Fatalf("csv: %d %s %q", code, h, body)
	}
	code, h, body = get("", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	if code != 200 || !strings.HasPrefix(body, "PK") || !strings.Contains(h.Get("Content-Disposition"), "Export.xlsx") {
		t.Fatalf("xlsx: %d %s", code, h)
	}
	if code, _, body := get("?format=pdf", ""); code != 400 && code != 422 || !strings.Contains(body, "format") {
		t.Fatalf("an unknown format: %d %s", code, body)
	}
}

// TestOperatorMCP: an operator's MCP client lists the switches' tools,
// turns detail on for a context, reads the switches and resets them; a
// caller without the role has no such tool.
func TestOperatorMCP(t *testing.T) {
	base, stop := server(t, "--model", testmodels.Dir("bank"), "--test")
	defer stop()
	session := ""
	rpc := func(who, body string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest("POST", base+"/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", who)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
			session = s
		}
		var out map[string]any
		b, _ := io.ReadAll(resp.Body)
		_ = json.Unmarshal(b, &out)
		if out == nil {
			t.Fatalf("mcp %s: %d %s", body, resp.StatusCode, b)
		}
		return out
	}
	const op = "Test role=operator"
	rpc(op, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	list, _ := json.Marshal(rpc(op, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	if !strings.Contains(string(list), "operator.telemetry_set") {
		t.Fatalf("an operator's tools: %s", list)
	}
	set, _ := json.Marshal(rpc(op, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"operator.telemetry_set","arguments":{"set":{"logs.level":"debug"},"scope":{"context":"Accounts"},"for":"30m"}}}`))
	if !strings.Contains(string(set), "logs.level") || strings.Contains(string(set), `"isError":true`) {
		t.Fatalf("telemetry_set: %s", set)
	}
	show, _ := json.Marshal(rpc(op, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"operator.telemetry_show","arguments":{}}}`))
	if !strings.Contains(string(show), "Accounts") {
		t.Fatalf("telemetry_show: %s", show)
	}
	reset, _ := json.Marshal(rpc(op, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"operator.telemetry_reset","arguments":{"scope":{"context":"Accounts"}}}}`))
	if !strings.Contains(string(reset), "changes") {
		t.Fatalf("telemetry_reset: %s", reset)
	}
	bad, _ := json.Marshal(rpc(op, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"operator.telemetry_set","arguments":{"set":{"logs.level":"loud"}}}}`))
	if !strings.Contains(string(bad), "error") {
		t.Fatalf("a bad switch: %s", bad)
	}
	session = ""
	const admin = "Test role=admin"
	rpc(admin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if list, _ := json.Marshal(rpc(admin, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)); strings.Contains(string(list), "operator.") {
		t.Fatalf("an admin sees the operator's tools: %s", list)
	}
	if out, _ := json.Marshal(rpc(admin, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"operator.telemetry_show","arguments":{}}}`)); !strings.Contains(string(out), "no tool operator.telemetry_show") {
		t.Fatalf("an admin's call of the operator's tool: %s", out)
	}
}
