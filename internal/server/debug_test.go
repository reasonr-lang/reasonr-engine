package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// dapSession is an editor's side of reasonrd debug: requests to its stdin,
// the messages of its stdout.
type dapSession struct {
	t    *testing.T
	in   io.WriteCloser
	msgs chan map[string]any
	seq  int
	done chan int
	err  strings.Builder
}

func debugSession(t *testing.T) *dapSession {
	cr, cw := io.Pipe()
	sr, sw := io.Pipe()
	s := &dapSession{t: t, in: cw, msgs: make(chan map[string]any, 100), done: make(chan int, 1)}
	go func() {
		s.done <- debugCommand(context.Background(), nil, cr, sw, &s.err)
		_ = sw.Close()
	}()
	go func() {
		in := bufio.NewReader(sr)
		tp := textproto.NewReader(in)
		defer close(s.msgs)
		for {
			h, err := tp.ReadMIMEHeader()
			if err != nil {
				return
			}
			n, _ := strconv.Atoi(h.Get("Content-Length"))
			b := make([]byte, n)
			if _, err := io.ReadFull(in, b); err != nil {
				return
			}
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			s.msgs <- m
		}
	}()
	return s
}

func (s *dapSession) send(command string, args any) {
	s.seq++
	b, _ := json.Marshal(map[string]any{"seq": s.seq, "type": "request", "command": command, "arguments": args})
	fmt.Fprintf(s.in, "Content-Length: %d\r\n\r\n%s", len(b), b)
}

// output collects the session's output events until it terminates; the
// launch's error, if any, is in the launch response.
func (s *dapSession) output() (string, string) {
	s.t.Helper()
	var out strings.Builder
	launchErr := ""
	timeout := time.After(20 * time.Second)
	for {
		select {
		case m, ok := <-s.msgs:
			if !ok {
				return out.String(), launchErr
			}
			if m["type"] == "response" && m["command"] == "launch" && m["success"] == false {
				launchErr, _ = m["message"].(string)
			}
			if m["type"] == "event" && m["event"] == "output" {
				out.WriteString(m["body"].(map[string]any)["output"].(string))
			}
			if m["type"] == "event" && (m["event"] == "terminated" || m["event"] == "exited") {
				return out.String(), launchErr
			}
		case <-timeout:
			s.t.Fatalf("the session did not end; output so far:\n%s", out.String())
		}
	}
}

func (s *dapSession) close() {
	s.send("disconnect", map[string]any{})
	_ = s.in.Close()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		s.t.Fatal("reasonrd debug did not stop")
	}
}

func debugLaunch(t *testing.T, launch map[string]any) (string, string) {
	s := debugSession(t)
	defer s.close()
	s.send("initialize", map[string]any{})
	s.send("launch", launch)
	s.send("configurationDone", map[string]any{})
	return s.output()
}

// TestDebugCommand: reasonrd debug runs a test of a module, or replays a
// journaled unit of work, under the Debug Adapter Protocol; a launch
// without a module, a test or a position is refused.
func TestDebugCommand(t *testing.T) {
	bank := testmodels.Dir("bank")
	out, err := debugLaunch(t, map[string]any{"module": bank, "test": "An account opens once"})
	if err != "" || !strings.Contains(out, "An account opens once") {
		t.Fatalf("a test: %q\n%s", err, out)
	}
	out, _ = debugLaunch(t, map[string]any{"module": bank, "test": "No such test"})
	has(t, out, `no test "No such test"`)
	out, _ = debugLaunch(t, map[string]any{})
	has(t, out, `launch: "module"`)
	out, _ = debugLaunch(t, map[string]any{"module": bank})
	has(t, out, `launch: "test"`)

	e := newEnv(t, bank, servedBank)
	e.serving()
	const ann = "00000000-0000-4000-8000-0000000000a1"
	e.ok("call", "--as", "Accounts.Client:"+ann, "Accounts.Client:"+ann+".Join", `{"clientName": "Ann"}`)
	e.events(1)
	out, _ = debugLaunch(t, map[string]any{"module": bank, "config": e.config, "position": 1})
	has(t, out, "unit 1: Accounts.Client.Join", "exact, 1 events")
	out, _ = debugLaunch(t, map[string]any{"module": bank, "config": e.config, "position": 9})
	if strings.Contains(out, "exact") {
		t.Fatalf("a unit not journaled: %s", out)
	}

	var stderr strings.Builder
	if code := debugCommand(context.Background(), []string{"x"}, strings.NewReader(""), io.Discard, &stderr); code != 2 {
		t.Fatalf("an argument: %d", code)
	}
}
