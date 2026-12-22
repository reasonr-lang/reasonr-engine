package host_test

import (
	"context"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestCallJournal: a unit of work's call is kept beside its events
// (compiler plan 0051, G1) — the command, its arguments, the caller, the
// clock and the program — and read back by its position or its entity;
// the personal arguments the memory store keeps none of are named.
func TestCallJournal(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("taxi"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p := kernel.NewPrograms()
	p.Set(port.DefaultTenant, m)
	e, err := build(t, "stores:\n  main: { type: memory }\nstate: main\nevents: main\n", p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = e.Run(ctx, []string{"dispatch"}) }()
	s := m.Schema()
	k := e.Executor.(kind.Kernel)
	a := reasonr.NewArena()
	custT := s.Lookup("Ordering.Customer")
	c1 := reasonr.ID(custT.Ref, reasonr.UUID([16]byte{0xc1}))
	res, err := k.Command(ctx, &kind.CommandRequest{Tenant: port.DefaultTenant, Idempotency: "k1", Call: reasonr.CommandCall{
		Entity: custT.Ref, ID: c1, Command: custT.Method("SignUp").Ref, Args: a.Record(0, a.String("+79990000000")), Arena: a,
		Caller: reasonr.Caller{Kind: reasonr.CallerUser, Actor: custT.Ref, Subject: c1}}})
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("SignUp: %v %v", err, res)
	}
	pos := res.Position
	res.Release()
	j := e.CallJournal()
	if j == nil {
		t.Fatal("no call journal")
	}
	var calls []kind.JournaledCall
	deadline := time.Now().Add(5 * time.Second)
	for len(calls) == 0 {
		if calls, err = j.Calls(ctx, port.DefaultTenant, a, port.CallQuery{Position: pos}); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("no call at %d", pos)
		}
		time.Sleep(10 * time.Millisecond)
	}
	c := calls[0].Call
	if c.Kind != kind.CallCommand || c.Entity != custT.Ref || s.Type(c.Entity).Methods[c.Method].Name != "SignUp" ||
		c.Idempotency != "k1" || c.Program == "" || c.Caller != "Ordering.Customer:c1000000-0000-0000-0000-000000000000" || c.CallerKind != "user" {
		t.Errorf("the call: %+v", c)
	}
	if len(calls[0].Missing) != 1 {
		t.Errorf("the personal arguments not kept: %v", calls[0].Missing)
	}
	byEntity, err := j.Calls(ctx, port.DefaultTenant, a, port.CallQuery{Type: "Ordering.Customer", ID: []byte(`"c1000000-0000-0000-0000-000000000000"`)})
	if err != nil || len(byEntity) != 1 {
		t.Errorf("the customer's calls: %d %v", len(byEntity), err)
	}
}
