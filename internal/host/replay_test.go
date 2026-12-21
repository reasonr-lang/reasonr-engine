package host_test

import (
	"context"
	"strings"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/host"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestReplay: a unit of work replayed from the call journal on the state
// folded from its entities' events (compiler plan 0051, G2) makes the
// events kept; found by its entity's event too; without the keys it stops
// at the first sealed value the state needs.
func TestReplay(t *testing.T) {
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
	custT, routeT, pointT, oclassT := s.Lookup("Ordering.Customer"), s.Lookup("Ordering.Route"), s.Lookup("Ordering.GeoPoint"), s.Lookup("Ordering.CarClass")
	orderT := s.Lookup("Ordering.Order")
	c1 := reasonr.ID(custT.Ref, reasonr.UUID([16]byte{0xc1}))
	cust := reasonr.Caller{Kind: reasonr.CallerUser, Actor: custT.Ref, Subject: c1}
	run := func(cmd string, args func(a *reasonr.Arena) reasonr.Record) port.Position {
		t.Helper()
		a := reasonr.NewArena()
		res, err := k.Command(ctx, &kind.CommandRequest{Tenant: port.DefaultTenant, Call: reasonr.CommandCall{
			Entity: custT.Ref, ID: c1, Command: custT.Method(cmd).Ref, Args: args(a), Arena: a, Caller: cust}})
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("%s: %v %v", cmd, err, res)
		}
		defer res.Release()
		return res.Position
	}
	run("SignUp", func(a *reasonr.Arena) reasonr.Record { return a.Record(0, a.String("+79990000000")) })
	pos := run("OrderTaxi", func(a *reasonr.Arena) reasonr.Record {
		point := a.Record(pointT.Ref, reasonr.Float(55.75), reasonr.Float(37.62)).Value()
		return a.Record(0, reasonr.ID(orderT.Ref, reasonr.UUID([16]byte{0xa1})), a.Record(routeT.Ref, point, point, reasonr.Float(3)).Value(),
			reasonr.Enum(oclassT.Ref, 0))
	})
	// The event store has the unit once the effect stream wrote it.
	deadline := time.Now().Add(5 * time.Second)
	var res *host.ReplayResult
	for {
		res, err = e.Replay(ctx, host.ReplayOptions{Tenant: port.DefaultTenant, Position: pos, Keys: true})
		if err == nil && len(res.Kept) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the replay: %v %+v", err, res)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !res.Exact || !res.Same || len(res.Made) == 0 || res.Stopped != "" {
		t.Fatalf("not exact: %+v", res)
	}
	if !strings.Contains(res.Call, "Ordering.Customer.OrderTaxi") {
		t.Errorf("the call: %s", res.Call)
	}
	// Found by the order's event.
	byEvent, err := e.Replay(ctx, host.ReplayOptions{Tenant: port.DefaultTenant, Type: "Ordering.Order", ID: "a1000000-0000-0000-0000-000000000000", Event: "placed", Keys: true})
	if err != nil || byEvent.Position != pos || !byEvent.Exact {
		t.Errorf("by the order's event: %v %+v", err, byEvent)
	}
	// Without the keys: the customer's phone is sealed.
	nokeys, err := e.Replay(ctx, host.ReplayOptions{Tenant: port.DefaultTenant, Position: pos})
	if err != nil || nokeys.Stopped == "" || !strings.Contains(nokeys.Stopped, "phone") {
		t.Errorf("without the keys: %v %+v", err, nokeys)
	}
}
