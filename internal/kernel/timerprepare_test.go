package kernel_test

import (
	"context"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestPrepareTimer: a fired timer's command is prepared apart from its unit
// of work (a kind's gateway), and Fire of a prepared timer runs on what that
// prepare read: a tariff changed in between does not reach the command.
func TestPrepareTimer(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("timerprepare"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	programs := kernel.NewPrograms()
	programs.Set(tenant, m)
	store := memory.NewStore(programs)
	clock := memory.NewClock(start)
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: memory.NewHub(false), Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := m.Schema()
	tariff, order := s.Lookup("Tariff"), s.Lookup("Order")
	a := reasonr.NewArena()
	clerk := reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"clerk"}}
	day := a.ID(tariff.Ref, a.String("day"))
	o1 := reasonr.ID(order.Ref, reasonr.UUID([16]byte{1}))
	do := func(typ *reasonr.TypeInfo, id reasonr.Value, cmd string, args ...reasonr.Value) {
		t.Helper()
		res, err := k.Command(ctx, &kind.CommandRequest{Tenant: tenant, Call: reasonr.CommandCall{
			Entity: typ.Ref, ID: id, Command: typ.Method(cmd).Ref, Args: a.Record(0, args...), Arena: a, Caller: clerk}})
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("%s: %v %v", cmd, err, res)
		}
		res.Release()
	}
	do(tariff, day, "Set", reasonr.Int(10))
	do(order, o1, "Place", day, reasonr.Int(10))
	do(tariff, day, "Set", reasonr.Int(25))

	clock.Set(tenant, start.Add(2*time.Minute))
	ts, err := store.Lease(ctx, port.LeaseRequest{Tenant: tenant, Now: start.Add(2 * time.Minute), Limit: 1, TTL: kind.TimerLease})
	if err != nil || len(ts) != 1 {
		t.Fatalf("the timer: %v %v", ts, err)
	}
	timer := &ts[0]
	if !k.Prepares(timer) {
		t.Fatal("reprice has a prepare")
	}
	if res, err := k.PrepareTimer(ctx, timer); res != nil || err != nil || !timer.Prepared {
		t.Fatalf("prepare: %v %v", res, err)
	}
	do(tariff, day, "Set", reasonr.Int(99)) // after the prepare, before the unit of work
	if res, err := k.Fire(ctx, timer); err != nil || res == nil || len(res.Errors) > 0 {
		t.Fatalf("fire: %v %v", res, err)
	}
	st, _, _, err := store.Load(ctx, tenant, a, order.Ref, o1)
	if err != nil {
		t.Fatal(err)
	}
	if f := a.Fields(st); f[0].Int() != 25 || !f[1].Bool() {
		t.Fatalf("the order ran on another prepare: %s", a.Format(st.Value()))
	}
}
