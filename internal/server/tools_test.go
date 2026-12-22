package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	plugin "github.com/reasonr-lang/reasonr-engine/port/registry"
)

// TestTools is reasonrd mcp --dev: an agent formats and checks a model,
// reads a code's explanation, runs its tests, runs it with its demo data
// and opens an app, all over MCP on stdio.
func TestTools(t *testing.T) {
	// The web runtime build comes from the binary (web/bundle); here a stub.
	plugin.RegisterUIBundle(fstest.MapFS{"index.html": {Data: []byte("<html>runtime</html>")}})
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("room.rr", `role clerk

value RoomRow
  roomId Room.Id
  name string

@auto
@title("Desk")
app(clerk) Desk

aggregate Room
  id uuid
  name string

  index byName(name)

  @mcp("Opens a room under a name.")
  command(clerk) Open(roomName string)
    opened(roomName: roomName)

  event opened(roomName string)
    name = roomName

  @mcp("The rooms by name, a page at a time.")
  query(clerk)   List(pageReq PageRequest) page<RoomRow>
    return [Room]
      .sort(name)
      .page(pageReq)
      .select(RoomRow(roomId: id, name: name))
`)
	write("room.test.rr", `test "A clerk opens a room"
  let r1 = new Room.Id
  when
    [r1].Open(roomName: "Blue").as(clerk)
  then
    Room.List().as(clerk).contains(roomId: r1, name: "Blue")
`)
	write("rooms.demo.rr", `## Two rooms
demo "Two rooms"
  [new Room.Id].Open(roomName: "Blue").as(clerk)
  [new Room.Id].Open(roomName: "Green").as(clerk)
`)
	calls := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"format"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"check"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"explain_code","arguments":{"code":"E0907"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"test"}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"demo_list"}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"dev_start"}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"demo_load","arguments":{"name":"Two rooms"}}}`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"deploy"}}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"manual_test","arguments":{"run":"opens"}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"manual_test"}}`,
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"explain","arguments":{"name":"Room"}}}`,
		`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"docs"}}`,
		`{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"sensitive"}}`,
		`{"jsonrpc":"2.0","id":16,"method":"tools/call","params":{"name":"states","arguments":{"type":"Room"}}}`,
		`{"jsonrpc":"2.0","id":17,"method":"tools/call","params":{"name":"graph","arguments":{"contexts":true}}}`,
		`{"jsonrpc":"2.0","id":18,"method":"tools/call","params":{"name":"graph","arguments":{"app":"Desk"}}}`,
		`{"jsonrpc":"2.0","id":19,"method":"tools/call","params":{"name":"graph","arguments":{"type":"Room"}}}`,
		`{"jsonrpc":"2.0","id":20,"method":"tools/call","params":{"name":"dev_status"}}`,
		`{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"dev_stop"}}`,
		`{"jsonrpc":"2.0","id":22,"method":"tools/call","params":{"name":"dev_stop"}}`,
		`{"jsonrpc":"2.0","id":23,"method":"tools/call","params":{"name":"dev_status"}}`,
		`{"jsonrpc":"2.0","id":24,"method":"tools/call","params":{"name":"impact"}}`,
		`{"jsonrpc":"2.0","id":25,"method":"ping"}`,
	}
	stdin, feed := io.Pipe()
	var out, errOut syncBuffer
	done := make(chan int, 1)
	go func() { done <- mcpCommand(context.Background(), []string{"--dev", dir}, stdin, &out, &errOut) }()
	results := map[float64]map[string]any{}
	var appErr error
	for _, call := range calls {
		if _, err := io.WriteString(feed, call+"\n"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(call, `"id"`) {
			continue
		}
		for len(results) < strings.Count(strings.Join(calls[:indexOf(calls, call)+1], "\n"), `"id"`) {
			dec := json.NewDecoder(strings.NewReader(out.String()))
			for {
				var r map[string]any
				if dec.Decode(&r) != nil {
					break
				}
				results[r["id"].(float64)] = r
			}
		}
		if strings.Contains(call, `"id":8,`) { // the app, while the model runs
			if r, ok := results[8]["result"].(map[string]any); ok {
				content, _ := r["content"].([]any)
				if len(content) > 0 {
					start := content[0].(map[string]any)["text"].(string)
					if i := strings.Index(start, "- Desk: "); i >= 0 {
						app := strings.TrimSpace(strings.SplitN(start[i+len("- Desk: "):], "\n", 2)[0])
						resp, err := http.Get(app)
						if err == nil {
							resp.Body.Close()
							if resp.StatusCode != 200 {
								err = fmt.Errorf("%s: %s", app, resp.Status)
							}
						}
						appErr = err
					}
				}
			}
		}
	}
	text := func(id float64) string {
		r := results[id]
		res, _ := r["result"].(map[string]any)
		content, _ := res["content"].([]any)
		if len(content) == 0 {
			t.Fatalf("call %v: %v", id, r)
		}
		return content[0].(map[string]any)["text"].(string)
	}
	failed := func(id float64) bool { return results[id]["result"].(map[string]any)["isError"] == true }

	if b, _ := json.Marshal(results[2]); !strings.Contains(string(b), `"name":"manual_test"`) || strings.Contains(string(b), "deploy") {
		t.Errorf("tools/list: %s", b)
	}
	if got := text(3); failed(3) || !strings.Contains(got, "room.rr") {
		t.Errorf("format: %s", got)
	}
	if src, _ := os.ReadFile(filepath.Join(dir, "room.rr")); !strings.Contains(string(src), "  query(clerk) List(") {
		t.Errorf("format did not write room.rr:\n%s", src)
	}
	if got := text(4); failed(4) || !strings.HasPrefix(got, "no errors, no warnings") {
		t.Errorf("check: %s", got)
	}
	if got := text(5); !strings.Contains(got, "@sensitive") {
		t.Errorf("explain_code: %s", got)
	}
	if got := text(6); failed(6) || !strings.HasPrefix(got, "every test passed") || results[6]["result"].(map[string]any)["structuredContent"] == nil {
		t.Errorf("test: %s", got)
	}
	if got := text(7); !strings.Contains(got, "Two rooms") {
		t.Errorf("demo_list: %s", got)
	}
	start := text(8)
	if failed(8) || !strings.Contains(start, "- Desk: http://127.0.0.1:") {
		t.Fatalf("dev_start: %s\n%s", start, errOut.String())
	}
	if appErr != nil {
		t.Errorf("the app: %v", appErr)
	}
	if got := text(9); failed(9) {
		t.Errorf("demo_load: %s", got)
	}
	if e, _ := results[10]["error"].(map[string]any); e["message"] != "no tool deploy" {
		t.Errorf("an unknown tool: %v", results[10])
	}
	if got := text(11); failed(11) || !strings.Contains(got, "the checklist http://localhost:") {
		t.Errorf("manual_test: %s", got)
	}
	if got := text(12); !strings.Contains(got, "a manual run is going on") {
		t.Errorf("manual_test again: %s", got)
	}
	if got := text(13); failed(13) || !strings.Contains(got, "Room") {
		t.Errorf("explain: %s", got)
	}
	if got := text(14); failed(14) || got == "" {
		t.Errorf("docs: %s", got)
	}
	if got := text(15); failed(15) {
		t.Errorf("sensitive: %s", got)
	}
	if got := text(16); !failed(16) || !strings.Contains(got, "no state machines") {
		t.Errorf("states of a model without machines: %s", got)
	}
	for _, id := range []float64{17, 18, 19} {
		if got := text(id); failed(id) || got == "" {
			t.Errorf("call %v: %s", id, got)
		}
	}
	if got := text(20); !strings.Contains(got, "the model runs at http://") {
		t.Errorf("dev_status: %s", got)
	}
	if got := text(21); got != "stopped" {
		t.Errorf("dev_stop: %s", got)
	}
	if got := text(22); got != "the model is not running" {
		t.Errorf("dev_stop again: %s", got)
	}
	if got := text(23); !strings.Contains(got, "the model is not running: dev_start runs it") {
		t.Errorf("dev_status after the stop: %s", got)
	}
	_ = text(24) // impact outside a repository: its answer, whatever it is
	if _, ok := results[25]["result"]; !ok {
		t.Errorf("ping: %v", results[25])
	}
	feed.Close() // the run stops with the server
	if code := <-done; code != 0 {
		t.Fatalf("code %d\n%s", code, errOut.String())
	}
	var b bytes.Buffer
	b.WriteString(out.String())
	if strings.Count(b.String(), "\n") != len(results) {
		t.Errorf("a notification was answered:\n%s", b.String())
	}
}

func indexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return -1
}
