package host_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/host"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestMoveContext: a bounded context moved to a main store of its own
// under load (compiler plan 0050, C5) — no command fails but for the
// moments it is held, which the apps repeat; its records are in the new
// store, the other context's events reach it there through the effect
// stream, and the store it left refuses it.
func TestMoveContext(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("taxi"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p := kernel.NewPrograms()
	p.Set(port.DefaultTenant, m)
	host.MoveWait = 5 * time.Second
	e, err := build(t, "stores:\n  main: { type: memory }\n  dispatch: { type: memory }\nstate: main\nevents: main\ncontext_stores: [dispatch]\n", p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = e.Run(ctx, []string{"dispatch"}) }()
	s := m.Schema()
	k := e.Executor.(kind.Kernel)
	tenant := port.DefaultTenant
	var held atomic.Int64
	var run func(typ *reasonr.TypeInfo, id reasonr.Value, cmd string, c reasonr.Caller, args ...func(a *reasonr.Arena) reasonr.Value) error
	once := func(typ *reasonr.TypeInfo, id reasonr.Value, cmd string, c reasonr.Caller, args ...func(a *reasonr.Arena) reasonr.Value) error {
		a := reasonr.NewArena()
		vals := make([]reasonr.Value, len(args))
		for i, f := range args {
			vals[i] = f(a)
		}
		res, err := k.Command(ctx, &kind.CommandRequest{Tenant: tenant, Call: reasonr.CommandCall{
			Entity: typ.Ref, ID: id, Command: typ.Method(cmd).Ref, Args: a.Record(0, vals...), Arena: a, Caller: c}})
		if err != nil {
			return err
		}
		defer res.Release()
		if len(res.Errors) > 0 {
			return fmt.Errorf("%s: %v", cmd, res.Errors)
		}
		return nil
	}
	// A command the engine holds is repeated, as the apps repeat it.
	run = func(typ *reasonr.TypeInfo, id reasonr.Value, cmd string, c reasonr.Caller, args ...func(a *reasonr.Arena) reasonr.Value) error {
		for {
			err := once(typ, id, cmd, c, args...)
			if err == nil || !port.Unavailable(err) {
				return err
			}
			held.Add(1)
			time.Sleep(10 * time.Millisecond)
		}
	}
	val := func(v reasonr.Value) func(*reasonr.Arena) reasonr.Value {
		return func(*reasonr.Arena) reasonr.Value { return v }
	}
	str := func(x string) func(*reasonr.Arena) reasonr.Value {
		return func(a *reasonr.Arena) reasonr.Value { return a.String(x) }
	}
	admin := reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"admin"}}
	driverT, carT, classT := s.Lookup("Dispatch.Driver"), s.Lookup("Dispatch.Car"), s.Lookup("Dispatch.CarClass")
	custT, orderT, routeT, pointT, oclassT := s.Lookup("Ordering.Customer"), s.Lookup("Ordering.Order"), s.Lookup("Ordering.Route"), s.Lookup("Ordering.GeoPoint"), s.Lookup("Ordering.CarClass")
	tripT := s.Lookup("Dispatch.Trip")
	uid := func(kind byte, i int) [16]byte { return [16]byte{kind, byte(i >> 16), byte(i >> 8), byte(i)} }
	register := func(i int) error {
		d := reasonr.ID(driverT.Ref, reasonr.UUID(uid(0xd1, i)))
		return run(driverT, d, "Register", admin, str(fmt.Sprintf("Driver %d", i)), func(a *reasonr.Arena) reasonr.Value {
			return a.Record(carT.Ref, a.String(fmt.Sprintf("P%07d", i)), a.String("Kia Rio"), reasonr.Enum(classT.Ref, 0)).Value()
		})
	}
	order := func(i int) error {
		c := reasonr.ID(custT.Ref, reasonr.UUID(uid(0xc1, i)))
		cust := reasonr.Caller{Kind: reasonr.CallerUser, Actor: custT.Ref, Subject: c}
		if err := run(custT, c, "SignUp", cust, str(fmt.Sprintf("+7999%07d", i))); err != nil {
			return err
		}
		o := reasonr.ID(orderT.Ref, reasonr.UUID(uid(0xa1, i)))
		return run(custT, c, "OrderTaxi", cust, val(o), func(a *reasonr.Arena) reasonr.Value {
			point := a.Record(pointT.Ref, reasonr.Float(55.75), reasonr.Float(37.62)).Value()
			return a.Record(routeT.Ref, point, point, reasonr.Float(3)).Value()
		}, val(reasonr.Enum(oclassT.Ref, 0)))
	}
	for i := range 20 {
		if err := register(i); err != nil {
			t.Fatal(err)
		}
		if err := order(i); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.ContextPlace("Dispatch"); got != "main" {
		t.Fatalf("Dispatch is in %q before the move", got)
	}

	// The load: new drivers in Dispatch, new orders in Ordering whose trips
	// open in Dispatch; repeated while the context is held, as the apps do.
	var wg sync.WaitGroup
	var done atomic.Bool
	var failed atomic.Int64
	var mu sync.Mutex
	var drivers, orders []int
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; !done.Load(); i++ {
				n := 1000 + w*100000 + i
				time.Sleep(time.Millisecond)
				f, list := register, &drivers
				if i%2 == 1 {
					f, list = order, &orders
				}
				if err := f(n); err != nil {
					t.Logf("a failed command: %v", err)
					failed.Add(1)
				} else {
					mu.Lock()
					*list = append(*list, n)
					mu.Unlock()
				}
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	if err := e.MoveContext(ctx, "Dispatch", "dispatch", t.Logf); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	done.Store(true)
	wg.Wait()
	if failed.Load() > 0 {
		t.Errorf("%d commands failed under the move", failed.Load())
	}
	t.Logf("%d drivers and %d orders, %d repeated while held", len(drivers), len(orders), held.Load())
	if got := e.ContextPlace("Dispatch"); got != "dispatch" {
		t.Fatalf("Dispatch is in %q after the move", got)
	}
	own, main := e.Stores["dispatch"].(kind.UnitStore), e.Stores["main"].(kind.UnitStore)
	a := reasonr.NewArena()
	for i := range 20 {
		drivers = append(drivers, i)
		orders = append(orders, i)
	}
	for _, i := range drivers {
		if _, _, ok, err := own.Load(ctx, tenant, a, driverT.Ref, reasonr.ID(driverT.Ref, reasonr.UUID(uid(0xd1, i)))); err != nil || !ok {
			t.Fatalf("driver %d is not in Dispatch's store: %v", i, err)
		}
	}
	// Every order's trip, the last ones' through the effect stream.
	deadline := time.Now().Add(5 * time.Second)
	for _, i := range orders {
		trip := reasonr.ID(tripT.Ref, reasonr.UUID(uid(0xa1, i)))
		for {
			if _, _, ok, _ := own.Load(ctx, tenant, a, tripT.Ref, trip); ok {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("order %d's trip is not in Dispatch's store", i)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, _, ok, _ := main.Load(ctx, tenant, a, orderT.Ref, reasonr.ID(orderT.Ref, reasonr.UUID(uid(0xa1, i)))); !ok {
			t.Fatalf("order %d is not in the state store", i)
		}
	}
	// A new driver goes to Dispatch's store; the store left refuses the context.
	if err := register(999999); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := own.Load(ctx, tenant, a, driverT.Ref, reasonr.ID(driverT.Ref, reasonr.UUID(uid(0xd1, 999999)))); !ok {
		t.Error("the new driver is not in Dispatch's store")
	}
	var moved *port.TenantMoved
	if _, err := main.Commit(ctx, tenant, &kind.Unit{Arena: a, Work: &reasonr.UnitOfWork{}, FiredTimer: reasonr.None, Fences: []string{"Dispatch"}}); !errors.As(err, &moved) || moved.To != "dispatch" {
		t.Errorf("main's commit of Dispatch: %v", err)
	}
	// Dropped from main, the context stays refused there.
	if err := e.DropMovedContext(ctx, "Dispatch", "main"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := main.Load(ctx, tenant, a, driverT.Ref, reasonr.ID(driverT.Ref, reasonr.UUID(uid(0xd1, 1)))); ok {
		t.Error("main keeps driver 1 after --drop-old")
	}
	if err := e.MoveContext(ctx, "Dispatch", "dispatch", t.Logf); err == nil {
		t.Error("moved to the store it is in")
	}
}
