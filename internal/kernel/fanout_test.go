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

// TestFanoutRate: at 50 rows a second a tenant's fan-out reads a page of
// 100 rows every 2 seconds — its next page's timer is set then, and the
// arms of a page run at once (compiler plan 0049, T4).
func TestFanoutRate(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("fanout"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	programs := kernel.NewPrograms()
	programs.Set(tenant, m)
	store := memory.NewStore(programs)
	clock := memory.NewClock(start)
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: memory.NewHub(false), Clock: clock, FanoutRate: 50})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := m.Schema()
	unit, ann := s.Lookup("Unit"), s.Lookup("Announcement")
	admin := reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"admin"}}
	a := reasonr.NewArena()
	do := func(typ *reasonr.TypeInfo, id reasonr.Value, cmd string, args ...reasonr.Value) {
		t.Helper()
		res, err := k.Command(ctx, &kind.CommandRequest{Tenant: tenant, Call: reasonr.CommandCall{
			Entity: typ.Ref, ID: id, Command: typ.Method(cmd).Ref, Args: a.Record(0, args...), Arena: a, Caller: admin}})
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("%s: %v %v", cmd, err, res)
		}
		res.Release()
	}
	for i := range 250 {
		do(unit, reasonr.ID(unit.Ref, reasonr.UUID([16]byte{byte(i), byte(i >> 8), 7})), "Join", a.String("north"))
	}
	do(ann, reasonr.ID(ann.Ref, reasonr.UUID([16]byte{9})), "Publish", a.String("hi"), a.String("north"))
	// steps fires every timer due by now.
	steps := func(now time.Time) {
		t.Helper()
		clock.Set(tenant, now)
		for {
			ts, err := store.Lease(ctx, port.LeaseRequest{Tenant: tenant, Now: now, Limit: 500, TTL: kind.TimerLease})
			if err != nil {
				t.Fatal(err)
			}
			if len(ts) == 0 {
				return
			}
			for i := range ts {
				if res, err := k.Fire(ctx, &ts[i]); err == nil && res != nil {
					res.Release()
				}
			}
		}
	}
	notified := func() int {
		n := 0
		rows, err := store.Find(ctx, tenant, a, &reasonr.FindSpec{Type: unit.Ref, Index: reasonr.NoIndex, Limit: -1, Cursor: reasonr.None})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range a.Elems(rows.Records) {
			n += int(a.Elems(r)[unit.Field("notices").Ref].Int())
		}
		return n
	}
	steps(start)
	if n := notified(); n != 100 {
		t.Fatalf("the first page at once: %d notified, want 100", n)
	}
	steps(start.Add(1500 * time.Millisecond))
	if n := notified(); n != 100 {
		t.Fatalf("the next page within its 2 seconds: %d notified", n)
	}
	steps(start.Add(2 * time.Second))
	if n := notified(); n != 200 {
		t.Fatalf("the second page after 2 seconds: %d notified, want 200", n)
	}
	steps(start.Add(4 * time.Second))
	if n := notified(); n != 250 {
		t.Fatalf("the last page: %d notified, want 250", n)
	}
}
