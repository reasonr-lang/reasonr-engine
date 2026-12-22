package kernel_test

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

const counterModel = `role admin

value Totals
  rides int
  sum int

aggregate CityDay
  id string
  rides int
  sum int = 100

  command(admin) Add(amount int)
    added(amount: amount)

  command(admin) AddChecked(amount int)
    if amount > 0
      added(amount: amount)

  event added(amount int)
    rides = rides + 1
    sum = sum + amount

  query(admin) Of(dayId CityDay.Id) Totals
    let d = [dayId]
    return Totals(rides: d?.rides ?? 0, sum: d?.sum ?? 0)
`

// loads counts the loads of the main store.
type loads struct {
	*memory.Store
	n atomic.Int32
}

func (l *loads) Load(ctx context.Context, t port.Tenant, a *reasonr.Arena, typ reasonr.TypeRef, id reasonr.Value) (reasonr.Record, uint64, bool, error) {
	l.n.Add(1)
	return l.Store.Load(ctx, t, a, typ, id)
}

// TestBlindWrites: 64 workers adding to one counter give the exact sums,
// the counter is not loaded for a blind write, and a command that is not
// one still loads it (compiler plan 0032).
func TestBlindWrites(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(counterModel)}}, "m")
	if err != nil {
		t.Fatal(err)
	}
	mach, err := m.Build(reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	s := mach.Schema()
	ti := s.Lookup("CityDay")
	if !ti.Method("Add").Blind || ti.Method("AddChecked").Blind {
		t.Fatal("Add is a blind write and AddChecked is not")
	}
	programs := kernel.NewPrograms()
	programs.Set(tenant, mach)
	store := &loads{Store: memory.NewStore(programs)}
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store.Store, Clock: memory.NewClock(memory.DefaultNow)})
	if err != nil {
		t.Fatal(err)
	}
	admin := reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"admin"}}
	add := func(cmd string, amount int64) {
		a := reasonr.NewArena()
		res, err := k.Command(context.Background(), &kind.CommandRequest{Tenant: tenant, Call: reasonr.CommandCall{
			Entity: ti.Ref, ID: a.ID(ti.Ref, a.String("austin-2026-12-01")), Command: ti.Method(cmd).Ref,
			Args: a.Record(0, reasonr.Int(amount)), Arena: a, Caller: admin}})
		if err != nil || len(res.Errors) > 0 {
			t.Errorf("%s: %v %v", cmd, err, res)
		}
	}
	var wg sync.WaitGroup
	for w := range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				add("Add", int64(w%3+1))
			}
		}()
	}
	wg.Wait()
	if n := store.n.Load(); n != 0 {
		t.Errorf("blind writes loaded the counter %d times", n)
	}
	add("AddChecked", 5)
	if store.n.Load() == 0 {
		t.Error("a command that is not a blind write did not load the counter")
	}
	a := reasonr.NewArena()
	out, err := k.Query(context.Background(), &kind.QueryRequest{Tenant: tenant, Call: reasonr.QueryCall{
		Type: ti.Ref, Query: ti.Method("Of").Ref, Args: a.Record(0, a.ID(ti.Ref, a.String("austin-2026-12-01"))), Arena: a, Caller: admin}})
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	vals := out.Arena.Elems(out.Result)
	want := int64(0)
	for w := range 64 {
		want += int64(w%3+1) * 10
	}
	if vals[0].Int() != 641 || vals[1].Int() != 100+want+5 {
		t.Errorf("rides %d sum %d, want 641 %d (the default 100 once)", vals[0].Int(), vals[1].Int(), 100+want+5)
	}
}

// TestBlindOverflow: a blind write whose sum does not fit the field fails
// with the overflow the command's own addition would raise, and the counter
// keeps its value.
func TestBlindOverflow(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(counterModel)}}, "m")
	if err != nil {
		t.Fatal(err)
	}
	mach, err := m.Build(reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	ti := mach.Schema().Lookup("CityDay")
	programs := kernel.NewPrograms()
	programs.Set(tenant, mach)
	store := memory.NewStore(programs)
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Clock: memory.NewClock(memory.DefaultNow)})
	if err != nil {
		t.Fatal(err)
	}
	admin := reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"admin"}}
	add := func(amount int64) error {
		a := reasonr.NewArena()
		res, err := k.Command(context.Background(), &kind.CommandRequest{Tenant: tenant, Call: reasonr.CommandCall{
			Entity: ti.Ref, ID: a.ID(ti.Ref, a.String("austin-2026-12-02")), Command: ti.Method("Add").Ref,
			Args: a.Record(0, reasonr.Int(amount)), Arena: a, Caller: admin}})
		if err == nil && len(res.Errors) > 0 {
			t.Fatalf("Add(%d): %v", amount, res.Errors)
		}
		return err
	}
	if err := add(7); err != nil {
		t.Fatal(err)
	}
	if err := add(math.MaxInt32); !errors.Is(err, reasonr.ErrOverflow) {
		t.Fatalf("an overflowing blind write: %v, want the overflow", err)
	}
	a := reasonr.NewArena()
	out, err := k.Query(context.Background(), &kind.QueryRequest{Tenant: tenant, Call: reasonr.QueryCall{
		Type: ti.Ref, Query: ti.Method("Of").Ref, Args: a.Record(0, a.ID(ti.Ref, a.String("austin-2026-12-02"))), Arena: a, Caller: admin}})
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if vals := out.Arena.Elems(out.Result); vals[0].Int() != 1 || vals[1].Int() != 107 {
		t.Errorf("rides %d sum %d after the refused write, want 1 107", vals[0].Int(), vals[1].Int())
	}
}
