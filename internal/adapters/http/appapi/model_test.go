package appapi_test

import "testing"

// Every app API answer names the model it comes from (Reasonr-Model): an
// app that sees it change during a rollout takes the new model at its next
// screen (compiler plan 0046, Z6).
func TestModelHeader(t *testing.T) {
	e := newEnv(t)
	m := e.ok(e.do("GET", "/app/Taxi", customer, ""))
	d := e.ok(e.do("GET", "/app/Taxi/MyOrders", customer, ""))
	if m.model == "" || d.model != m.model {
		t.Fatalf("the model of the answers: %q, %q", m.model, d.model)
	}
}
