package appapi_test

import (
	"bufio"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/appapi"
)

// TestStreams: an app's primitive subscribes to a run's stream, the system
// posts text for the run, and the subscriber gets it as it comes (compiler
// plan 0065). Only the system's role posts; a subscriber the reads query
// refuses, an unknown key or stream get no stream.
func TestStreams(t *testing.T) {
	e := newEnvOf(t, "streams", appapi.Options{})
	const run = "00000000-0000-4000-8000-0000000000a1"
	const clerk, llm = "Test role=clerk", "Test role=llm"
	if r := e.do("POST", "/api/Run/"+run+"/Start", clerk, `{"prompt":"Hi","who":"ann"}`); r.status != http.StatusOK {
		t.Fatalf("start: %d %s", r.status, r.raw)
	}

	req, _ := http.NewRequest("GET", e.srv.URL+`/app/Desk/_streams/Llm/output?key="`+run+`"`, nil)
	req.Header.Set("Authorization", clerk)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("subscribe: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	next := func() string {
		select {
		case l := <-lines:
			return l
		case <-time.After(5 * time.Second):
			t.Fatal("no line from the stream")
		}
		return ""
	}
	if l := next(); l != ": subscribed" {
		t.Fatalf("first line: %q", l)
	}

	post := func(who, key, text string) response {
		return e.do("POST", "/api/_streams/Llm/output", who, `{"key":`+key+`,"text":"`+text+`"}`)
	}
	if r := post(llm, `"`+run+`"`, "Hel"); r.status != http.StatusAccepted || r.body["subscribers"] != float64(1) {
		t.Fatalf("post: %d %s", r.status, r.raw)
	}
	post(llm, `"`+strings.ToUpper(run)+`"`, "lo") // the same key spelled otherwise
	var got []string
	for len(got) < 2 {
		if d, ok := strings.CutPrefix(next(), "data: "); ok {
			got = append(got, d)
		}
	}
	if strings.Join(got, " ") != `{"text":"Hel"} {"text":"lo"}` {
		t.Fatalf("the stream: %q", got)
	}

	if r := post(clerk, `"`+run+`"`, "x"); r.status != http.StatusForbidden {
		t.Fatalf("a clerk posts to the system's stream: %d", r.status)
	}
	if r := post(llm, `"not-a-uuid"`, "x"); r.status != http.StatusBadRequest {
		t.Fatalf("a malformed key: %d %s", r.status, r.raw)
	}
	if r := e.do("POST", "/api/_streams/Llm/complete", llm, `{"key":"`+run+`","text":"x"}`); r.status != http.StatusNotFound {
		t.Fatalf("a request is not a stream: %d", r.status)
	}
	other := "00000000-0000-4000-8000-0000000000a2"
	if r := e.do("GET", `/app/Desk/_streams/Llm/output?key="`+other+`"`, clerk, ""); r.status != http.StatusUnprocessableEntity || !strings.Contains(r.raw, "notFound") {
		t.Fatalf("a run the reads query does not find: %d %s", r.status, r.raw)
	}
	if r := e.do("GET", `/app/Desk/_streams/Llm/output`, clerk, ""); r.status != http.StatusUnprocessableEntity || !strings.Contains(r.raw, `"path":"key"`) {
		t.Fatalf("no key: %d %s", r.status, r.raw)
	}
}
