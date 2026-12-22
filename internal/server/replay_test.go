package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// serving starts reasonrd serve on the environment: its dispatcher keeps
// the event store and the call journal the operator's commands read.
func (e *env) serving() {
	e.t.Helper()
	_, stop := server(e.t, "--config", e.config, "--model", e.model)
	e.t.Cleanup(stop)
}

// events waits until the event store keeps n events.
func (e *env) events(n int) {
	e.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); len(e.store.Events()) < n; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("the event store keeps %d events, want %d", len(e.store.Events()), n)
		}
	}
}

const servedBank = `events: main
ingress:
  - { type: http, listen: "127.0.0.1:0", drain: 0s }
`

// TestReplayCommand: reasonrd replay runs a unit's journaled call again
// on its entities' state before it, by position or by an entity's last
// event, and finds the same events.
func TestReplayCommand(t *testing.T) {
	e := newEnv(t, testmodels.Dir("bank"), servedBank)
	e.serving()
	const (
		ann = "00000000-0000-4000-8000-0000000000a1"
		acc = "00000000-0000-4000-8000-0000000000b1"
	)
	as := "Accounts.Client:" + ann
	e.ok("call", "--as", as, as+".Join", `{"clientName": "Ann"}`)
	e.ok("call", "--as", as, "Accounts.Account:"+acc+".Open")
	e.ok("call", "--role", "compliance", "--operator", "bob", "Accounts.Account:"+acc+".SetOverdraft", `{"limit": "100"}`)
	e.events(3)
	has(t, e.ok("replay", "--position", "1"), "unit 1:", "Join", "exact: the same 1 events", "made ")
	has(t, e.ok("replay", "--entity", "Accounts.Account:"+acc, "--event", "accountCreated"), "unit 2:", "exact")
	has(t, e.ok("replay", "--entity", "Accounts.Account:"+acc, "--no-keys"), "unit 3:", "SetOverdraft", "exact")
	var res struct {
		Position int
		Exact    bool
	}
	if err := json.Unmarshal([]byte(e.ok("replay", "--position", "3", "--format", "json")), &res); err != nil || res.Position != 3 || !res.Exact {
		t.Fatalf("replay json: %+v %v", res, err)
	}
	e.fails(2, "reasonrd replay --config", "replay")
	e.fails(2, "reasonrd replay --config", "replay", "--position", "1", "--entity", "Accounts.Account:"+acc)
	e.fails(2, "reasonrd replay --config", "replay", "--entity", "Accounts.Account")
	e.fails(1, "reasonrd replay:", "replay", "--position", "99")
}
