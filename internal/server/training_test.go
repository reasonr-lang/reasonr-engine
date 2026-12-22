package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// trainingModel: a staff member's notes, a demo of two, and a tour whose
// step acts (compiler plan 0059, R3).
const trainingModel = `role admin

value NoteRow
  noteId Note.Id
  text string

actor Staff
  id uuid
  name string

  @mcp(hidden)
  command(self) Join(staffName string)
    joined(n: staffName)

  event joined(n string)
    name = n

aggregate Note
  id uuid
  text string

  @create
  @mcp(hidden)
  command(Staff) Write(words string)
    written(w: words)

  event written(w string)
    text = w

  @mcp(hidden)
  query(Staff) All() list<NoteRow>
    return [Note].limit(100).select(NoteRow(noteId: id, text: text))

@title("Notes")
screen Notes
  List(Note.All)
    text
  Form(Note.Write)

@title("Office") @language(en)
app(Staff) Office
  Menu
    Notes

@title("Writing a note")
tour FirstNote(Staff) in Office
  step Notes at Note.Write do "Write a note"
`

const trainingDemo = `demo "Two notes"
  let s = new Staff.Id
  [s].Join(staffName: "Ann").as(s)
  [new Note.Id].Write(words: "first").as(s)
  [new Note.Id].Write(words: "second").as(s)
`

// TestTrainingTenants: outside test mode, with training: in engine.yaml, a
// person's training tenant is made once a day from the demo and admits
// them alone, with their own credentials at home; its fill's test sign-in
// is the engine's own (compiler plan 0059, R3).
func TestTrainingTenants(t *testing.T) {
	dir := t.TempDir()
	write := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	model := filepath.Join(dir, "model")
	write(filepath.Join(model, "notes.rr"), trainingModel)
	write(filepath.Join(model, "notes.demo.rr"), trainingDemo)
	key := filepath.Join(dir, "kms.key")
	write(key, "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=\n")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	cfg := filepath.Join(dir, "engine.yaml")
	// The home is a demo tenant only so that the test signs in there.
	write(cfg, fmt.Sprintf(`engine: stateless
stores:
  main: { type: memory }
state: main
ingress:
  - { type: http, listen: "%s" }
tenants:
  office: { demo: true }
training: { reset: "04:00", zone: Europe/Berlin }
crypto:
  kms: { type: local, key_file: %s }
`, addr, key))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int)
	var log strings.Builder
	go func() { done <- serve(ctx, []string{"--config", cfg, "--model", model}, &syncWriter{w: &log}, nil) }()
	defer func() { cancel(); <-done }()
	base := "http://" + addr
	if !waitHealthy(base, nil) {
		t.Fatalf("the engine did not start:\n%s", log.String())
	}
	ann := "Test tenant=office, actor=Staff:00000000-0000-0000-0000-0000000000a1"
	bob := "Test tenant=office, actor=Staff:00000000-0000-0000-0000-0000000000b2"
	call := func(method, path, auth, tenant, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, base+path, strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		if tenant != "" {
			req.Header.Set("X-Reasonr-Tenant", tenant)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := call("GET", "/app/_login", "", "", ""); code != 200 || !strings.Contains(body, `"training":true`) {
		t.Fatalf("login: %d %s", code, body)
	}
	tenantOf := func(auth string) string {
		t.Helper()
		code, body := call("POST", "/app/Office/_training", auth, "", `{"tour": "FirstNote"}`)
		var out struct{ Tenant string }
		if code != 200 || json.Unmarshal([]byte(body), &out) != nil || !strings.HasPrefix(out.Tenant, "training-office-") {
			t.Fatalf("training: %d %s\n%s", code, body, log.String())
		}
		return out.Tenant
	}
	mine := tenantOf(ann)
	if again := tenantOf(ann); again != mine {
		t.Fatalf("a second tour the same day: %s, then %s", mine, again)
	}
	if day := time.Now().In(mustZone(t, "Europe/Berlin")).Add(-4 * time.Hour).Format("20060102"); !strings.HasSuffix(mine, "-"+day) {
		t.Fatalf("the day of %s: %s", mine, day)
	}
	notes := func(auth, tenant string) (int, string) {
		return call("GET", "/app/Office/Notes", auth, tenant, "")
	}
	// The demo filled it once: two notes, not four (the search's rows come a moment later).
	var code int
	var body string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if code, body = notes(ann, mine); code != 200 || strings.Count(body, `"noteId"`) >= 2 {
			break
		}
	}
	if code != 200 || strings.Count(body, `"noteId"`) != 2 {
		t.Fatalf("the training tenant's notes: %d %s\n%s", code, body, log.String())
	}
	// At home there are none: the training leaves it as it was.
	if code, body := notes(ann, ""); code != 200 || strings.Count(body, `"noteId"`) != 0 {
		t.Fatalf("the home's notes: %d %s", code, body)
	}
	// Another person may not work in it, nor anyone sign in there by test sign-in.
	if code, body := notes(bob, mine); code != http.StatusForbidden {
		t.Fatalf("another person in it: %d %s", code, body)
	}
	if code, body := notes("Test tenant="+mine+", actor=Staff:00000000-0000-0000-0000-0000000000a1", ""); code != http.StatusUnauthorized {
		t.Fatalf("test sign-in there: %d %s", code, body)
	}
	if theirs := tenantOf(bob); theirs == mine {
		t.Fatalf("two people, one training tenant: %s", theirs)
	}
}

func mustZone(t *testing.T, name string) *time.Location {
	z, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return z
}

// syncWriter is a writer the server's goroutines share.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}
