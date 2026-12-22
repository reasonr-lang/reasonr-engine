package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/telemetry"
	"github.com/reasonr-lang/reasonr-engine/internal/egress"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// assistantEnv is the API server of the taxi model with the assistant.
func assistantEnv(t *testing.T, as *httpapi.Assistant) *env {
	return assistantEnvWith(t, httpapi.Options{AllPublic: true, Assistant: as})
}

func assistantEnvWith(t *testing.T, opts httpapi.Options) *env {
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
	s := httpapi.New(x, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}, Metrics: metrics}, opts)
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

// TestAssistantTours: a tour of the app the question names is offered to
// start, with the instructions or alone.
func TestAssistantTours(t *testing.T) {
	e := assistantEnv(t, &httpapi.Assistant{Instructions: []httpapi.Instruction{assignCar}})
	tours := `"tours":[{"name":"BookByPhone","title":"Booking a ride by phone","text":"A rider calls: open Book a ride"},{"name":"FirstLook","title":"Your first look"}]`
	r := e.do("POST", "/assistant", as("Customer", c1), `{"messages":[{"role":"user","text":"How do I book a ride by phone?"}],`+tours+`}`)
	if r.status != 200 || !strings.Contains(r.raw, `"tours":[{"name":"BookByPhone","title":"Booking a ride by phone"}]`) || !strings.Contains(r.raw, "shows it, step by step") {
		t.Fatalf("the tour: %d %s", r.status, r.raw)
	}
	both := e.do("POST", "/assistant", as("Customer", c1), `{"messages":[{"role":"user","text":"How do I sign up as a customer?"}],`+tours+`}`)
	if !strings.Contains(both.raw, "Open your profile") || strings.Contains(both.raw, `"tours"`) {
		t.Fatalf("an instruction, no tour: %s", both.raw)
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

// phones finds the phones of a text, as Presidio's analyzer would.
type phones struct{}

func (phones) Analyze(_ context.Context, text, _ string, _ []string) ([]ports.PIIFinding, error) {
	var out []ports.PIIFinding
	for _, m := range regexp.MustCompile(`\+7999[0-9]{7}`).FindAllStringIndex(text, -1) {
		out = append(out, ports.PIIFinding{Kind: "phone", Start: m[0], End: m[1], Score: 0.9})
	}
	return out, nil
}

// TestAssistantEgress: what reaches the language model passes the egress
// guard (compiler plan 0054): the phone the user typed and the customer's
// sensitive phone are placeholders there, the answer gives them back; the
// record names the kinds, never the values; a blocking policy refuses.
func TestAssistantEgress(t *testing.T) {
	model := &fakeModel{script: []string{
		`{"content":[{"type":"tool_use","id":"t1","name":"Ordering__Customer__Profile","input":{"id":"` + c1 + `"}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`,
		`{"content":[{"type":"text","text":"Your phone is ⟨phone#1⟩."}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`,
	}}
	fake := httptest.NewServer(model)
	defer fake.Close()
	var rec bytes.Buffer
	guard := &egress.Guard{Recognizer: phones{}, Log: slog.New(slog.NewTextHandler(&rec, nil))}
	e := assistantEnvWith(t, httpapi.Options{AllPublic: true, Egress: guard,
		Assistant: &httpapi.Assistant{Model: "claude-test", URL: fake.URL, Key: "k1"}})
	cust := as("Customer", c1)
	if r := e.do("POST", "/api/Customer/"+c1+"/SignUp", cust, `{"phoneNumber":"+79990000000"}`); r.status != 200 {
		t.Fatalf("sign up: %d %s", r.status, r.raw)
	}
	r := e.do("POST", "/assistant", cust, `{"messages":[{"role":"user","text":"Is +79990000000 my phone?"}]}`)
	if r.status != 200 || !strings.Contains(r.raw, "Your phone is +79990000000.") {
		t.Fatalf("the answer: %d %s", r.status, r.raw)
	}
	for i, asked := range model.asked {
		b, _ := json.Marshal(asked["messages"])
		if strings.Contains(string(b), "79990000000") {
			t.Errorf("the phone reached the model in call %d: %s", i+1, b)
		}
	}
	second, _ := json.Marshal(model.asked[1]["messages"])
	if !strings.Contains(string(second), "⟨phone#1⟩") {
		t.Errorf("the model got no placeholder: %s", second)
	}
	if !strings.Contains(rec.String(), "msg=egress") || !strings.Contains(rec.String(), "via=assistant") || strings.Contains(rec.String(), "79990000000") {
		t.Errorf("the record: %s", rec.String())
	}
	// A policy blocking phones refuses: nothing goes to the model.
	blocking := &egress.Guard{Mode: egress.Block, Kinds: []string{"phone"}, Recognizer: phones{}}
	model.script = []string{`{"content":[{"type":"text","text":"never"}],"stop_reason":"end_turn"}`}
	asked := len(model.asked)
	b := assistantEnvWith(t, httpapi.Options{AllPublic: true, Egress: blocking,
		Assistant: &httpapi.Assistant{Model: "claude-test", URL: fake.URL, Key: "k1"}})
	if r := b.do("POST", "/assistant", cust, `{"messages":[{"role":"user","text":"Call +79990000000"}]}`); !strings.Contains(r.raw, "The policy forbids sending phone") {
		t.Fatalf("blocked: %s", r.raw)
	}
	if len(model.asked) != asked {
		t.Error("a blocked call reached the model")
	}
}

// TestMCPEgress: an agent's tool results over MCP pass the guard (compiler
// plan 0054): a sensitive value is a placeholder in them, and the agent's
// next call in the session that passes it back gets the value.
func TestMCPEgress(t *testing.T) {
	e := assistantEnvWith(t, httpapi.Options{AllPublic: true, MCP: true, Egress: &egress.Guard{}})
	if r := e.do("POST", "/api/Customer/"+c1+"/SignUp", as("Customer", c1), `{"phoneNumber":"+79990000000"}`); r.status != 200 {
		t.Fatalf("sign up: %d %s", r.status, r.raw)
	}
	admin := "Test role=admin"
	call := func(id, args string) string {
		t.Helper()
		r := e.do("POST", "/mcp", admin, `{"jsonrpc":"2.0","id":`+id+`,"method":"tools/call","params":{"name":"Ordering.Customer.FindByPhone","arguments":`+args+`}}`, "Mcp-Session-Id", "s1")
		if r.status != 200 || r.body["error"] != nil {
			t.Fatalf("tools/call: %d %s", r.status, r.raw)
		}
		return r.raw
	}
	first := call("1", `{"phoneNumber":"+79990000000"}`)
	if strings.Contains(first, "79990000000") || !strings.Contains(first, "⟨CustomerRow.phone#1⟩") || !strings.Contains(first, c1) {
		t.Fatalf("the first answer: %s", first)
	}
	second := call("2", `{"phoneNumber":"⟨CustomerRow.phone#1⟩"}`)
	if !strings.Contains(second, c1) || strings.Contains(second, "79990000000") {
		t.Fatalf("the placeholder passed back: %s", second)
	}
}
