package httpapi_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tycheg/reasonr-engine/internal/adapters/auth"
	"github.com/tycheg/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/tycheg/reasonr-engine/internal/adapters/memory"
	"github.com/tycheg/reasonr-engine/internal/adapters/telemetry"
	"github.com/tycheg/reasonr-engine/internal/kernel"
	"github.com/tycheg/reasonr-engine/internal/ports"
	"github.com/tycheg/reasonr-engine/port"
)

// assistantEnv is the API server of the taxi model with the assistant.
func assistantEnv(t *testing.T, as *httpapi.Assistant) *env {
	m := taxi(t)
	programs := kernel.NewPrograms()
	programs.Set(port.DefaultTenant, m)
	store := memory.NewStore(programs)
	metrics := telemetry.NewPrometheus()
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: memory.NewHub(false),
		Clock: memory.NewClock(memory.DefaultNow), Metrics: metrics})
	if err != nil {
		t.Fatal(err)
	}
	x := &wrapped{Executor: k}
	s := httpapi.New(x, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}, Metrics: metrics},
		httpapi.Options{AllPublic: true, Assistant: as})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, k: k, metrics: metrics, x: x}
}

var assignCar = httpapi.Instruction{Title: "Signing a customer up", URL: "https://docs.example.com/sign-up.en.md",
	Text: "# Signing a customer up\n\nWho: Customer.\n\n## 1.\n\nOpen your profile, enter your phone number and press Sign up.\n\n![Step 1](step-1.en.png)\n"}

// TestAssistantWithoutModel: without a language model the assistant finds
// the instruction the question's words name and answers with its step.
func TestAssistantWithoutModel(t *testing.T) {
	e := assistantEnv(t, &httpapi.Assistant{Instructions: []httpapi.Instruction{assignCar}})
	r := e.do("POST", "/assistant", as("Customer", c1), `{"messages":[{"role":"user","text":"How do I sign up as a customer?"}]}`)
	if r.status != 200 || !strings.Contains(r.raw, "Open your profile, enter your phone number and press Sign up.") ||
		!strings.Contains(r.raw, "https://docs.example.com/sign-up.en.md") {
		t.Fatalf("the answer: %d %s", r.status, r.raw)
	}
	none := e.do("POST", "/assistant", as("Customer", c1), `{"messages":[{"role":"user","text":"What is the weather?"}]}`)
	if !strings.Contains(none.raw, "I found no instruction") {
		t.Fatalf("no instruction: %s", none.raw)
	}
}

// fakeModel answers the Messages API with its script, one reply a call,
// and keeps what it was asked.
type fakeModel struct {
	mu     sync.Mutex
	script []string
	asked  []map[string]any
	keys   []string
}

func (f *fakeModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := io.ReadAll(r.Body)
	var req map[string]any
	_ = json.Unmarshal(b, &req)
	f.asked = append(f.asked, req)
	f.keys = append(f.keys, r.Header.Get("x-api-key"))
	reply := f.script[0]
	f.script = f.script[1:]
	_, _ = w.Write([]byte(reply))
}

// TestAssistantWithModel: the model's query runs at once as the user; its
// command is proposed, runs only once the user confirms it, and is in the
// audit as made through the assistant; a proposal runs once.
func TestAssistantWithModel(t *testing.T) {
	model := &fakeModel{script: []string{
		`{"content":[{"type":"tool_use","id":"t1","name":"Ordering__Customer__Profile","input":{"id":"` + c1 + `"}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`,
		`{"content":[{"type":"text","text":"You are not signed up yet: I will sign you up."},{"type":"tool_use","id":"t2","name":"Ordering__Customer__SignUp","input":{"id":"` + c1 + `","phoneNumber":"+79990000000"}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`,
	}}
	fake := httptest.NewServer(model)
	defer fake.Close()
	var audit bytes.Buffer
	e := assistantEnv(t, &httpapi.Assistant{Model: "claude-test", URL: fake.URL, Key: "k1", Instructions: []httpapi.Instruction{assignCar},
		Audit: slog.New(slog.NewTextHandler(&audit, nil))})
	cust := as("Customer", c1)
	r := e.do("POST", "/assistant", cust, `{"messages":[{"role":"user","text":"Sign me up with +79990000000"}]}`)
	if r.status != 200 {
		t.Fatalf("the answer: %d %s", r.status, r.raw)
	}
	p, _ := r.body["proposal"].(map[string]any)
	if p == nil || p["tool"] != "Ordering.Customer.SignUp" || !strings.Contains(r.raw, "I will sign you up") {
		t.Fatalf("no proposal: %s", r.raw)
	}
	if len(model.asked) != 2 || model.keys[0] != "k1" {
		t.Fatalf("the model was asked %d times, key %v", len(model.asked), model.keys)
	}
	tools, _ := json.Marshal(model.asked[0]["tools"])
	if !strings.Contains(string(tools), `"Ordering__Customer__OrderTaxi"`) || strings.Contains(string(tools), `"Dispatch__Driver__Register"`) {
		t.Fatalf("the user's tools: %s", tools)
	}
	second, _ := json.Marshal(model.asked[1]["messages"])
	if !strings.Contains(string(second), `"tool_result"`) {
		t.Fatalf("the query's result did not reach the model: %s", second)
	}
	// Nothing ran before the user confirms.
	if prof := e.do("GET", "/api/Customer/Profile?id="+c1, cust, ""); strings.Contains(prof.raw, "+79990000000") {
		t.Fatalf("the command ran before the confirmation: %s", prof.raw)
	}
	done := e.do("POST", "/assistant", cust, `{"confirm":"`+p["id"].(string)+`"}`)
	if done.status != 200 || !strings.HasPrefix(done.body["reply"].(string), "Done") {
		t.Fatalf("the confirmation: %d %s", done.status, done.raw)
	}
	if !strings.Contains(audit.String(), "via=assistant") || !strings.Contains(audit.String(), "tool=Ordering.Customer.SignUp") {
		t.Fatalf("the audit: %s", audit.String())
	}
	again := e.do("POST", "/assistant", cust, `{"confirm":"`+p["id"].(string)+`"}`)
	if !strings.Contains(again.raw, "That proposal is gone") {
		t.Fatalf("a proposal ran twice: %s", again.raw)
	}
}
