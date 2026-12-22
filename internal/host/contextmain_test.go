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

// TestContextStores: a bounded context in a main store of its own
// (compiler plan 0050, C1) keeps its records there; an event of another
// context reaches its ACL reaction through the effect stream, in its own
// unit of work, and its events reach the other context's reactions back.
func TestContextStores(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("taxi"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p := kernel.NewPrograms()
	p.Set(port.DefaultTenant, m)
	e, err := build(t, "stores:\n  main: { type: memory }\n  dispatch: { type: memory }\nstate: main\nevents: main\ncontexts:\n  Dispatch: { main: dispatch }\n", p, nil)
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
	do := func(typ, id reasonr.Value, cmd string, c reasonr.Caller, args ...reasonr.Value) {
		t.Helper()
		ti := s.Type(typ.Type)
		res, err := k.Command(ctx, &kind.CommandRequest{Tenant: port.DefaultTenant, Call: reasonr.CommandCall{
			Entity: ti.Ref, ID: id, Command: ti.Method(cmd).Ref, Args: a.Record(0, args...), Arena: a, Caller: c}})
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("%s: %v %v", cmd, err, res)
		}
		res.Release()
	}
	admin := reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"admin"}}
	driverT, carT, classT := s.Lookup("Dispatch.Driver"), s.Lookup("Dispatch.Car"), s.Lookup("Dispatch.CarClass")
	d1 := reasonr.ID(driverT.Ref, reasonr.UUID([16]byte{0xd1}))
	do(d1, d1, "Register", admin, a.String("John"), a.Record(carT.Ref, a.String("A001AA77"), a.String("Kia Rio"), reasonr.Enum(classT.Ref, 0)).Value())
	own, _ := e.Stores["dispatch"].(kind.UnitStore)
	main, _ := e.Stores["main"].(kind.UnitStore)
	if _, _, ok, _ := own.Load(ctx, port.DefaultTenant, a, driverT.Ref, d1); !ok {
		t.Fatal("the driver is not in Dispatch's store")
	}
	if _, _, ok, _ := main.Load(ctx, port.DefaultTenant, a, driverT.Ref, d1); ok {
		t.Fatal("the driver is in the state store")
	}
	// An order of Ordering (in the state store) opens a trip in Dispatch's,
	// through the effect stream.
	custT, orderT, routeT, pointT, oclassT := s.Lookup("Ordering.Customer"), s.Lookup("Ordering.Order"), s.Lookup("Ordering.Route"), s.Lookup("Ordering.GeoPoint"), s.Lookup("Ordering.CarClass")
	c1 := reasonr.ID(custT.Ref, reasonr.UUID([16]byte{0xc1}))
	cust := reasonr.Caller{Kind: reasonr.CallerUser, Actor: custT.Ref, Subject: c1}
	do(c1, c1, "SignUp", cust, a.String("+79990000000"))
	o1 := reasonr.ID(orderT.Ref, reasonr.UUID([16]byte{0xa1}))
	point := a.Record(pointT.Ref, reasonr.Float(55.75), reasonr.Float(37.62)).Value()
	do(c1, c1, "OrderTaxi", cust, o1, a.Record(routeT.Ref, point, point, reasonr.Float(3)).Value(), reasonr.Enum(oclassT.Ref, 0))
	tripT := s.Lookup("Dispatch.Trip")
	trip := reasonr.ID(tripT.Ref, reasonr.UUID([16]byte{0xa1}))
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, ok, _ := own.Load(ctx, port.DefaultTenant, a, tripT.Ref, trip); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the trip did not open in Dispatch's store")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, ok, _ := main.Load(ctx, port.DefaultTenant, a, orderT.Ref, o1); !ok {
		t.Fatal("the order is not in the state store")
	}
}
