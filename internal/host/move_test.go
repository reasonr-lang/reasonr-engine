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
	"github.com/reasonr-lang/reasonr-engine/internal/config"
	"github.com/reasonr-lang/reasonr-engine/internal/conformance"
	"github.com/reasonr-lang/reasonr-engine/internal/host"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestMoveTenant: a tenant moved to its own main store under load
// (compiler plan 0047, A8) — no command fails but for the seconds it is
// held, which the apps repeat; its entities, synchronous projections,
// timers, counters, keys and history are in the new store, and its
// commits go there.
func TestMoveTenant(t *testing.T) {
	p := programs(t)
	host.MoveWait = 5 * time.Second
	// Test mode: the stores share one KMS, as an engine's crypto.kms.
	cfg, err := config.Decode([]byte("stores:\n  main: { type: memory }\n  big: { type: memory }\nstate: main\nmain_stores: [big]\nevents: main\n"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := host.Build(cfg, p, host.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		if err := e.Run(ctx, []string{"dispatch"}); err != nil && ctx.Err() == nil {
			t.Errorf("dispatch: %v", err)
		}
	}()

	s := conformance.Machine(t).Schema()
	box, keeper, ticket := s.Lookup("Box"), s.Lookup("Keeper"), s.Lookup("Ticket")
	view := s.Lookup("BoxView")
	small := reasonr.Enum(s.Lookup("Kind").Ref, 0)
	admin := reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"admin"}}
	k := e.Executor.(kind.Kernel)
	tenant := port.DefaultTenant
	run := func(c reasonr.Caller, typ *reasonr.TypeInfo, id reasonr.Value, cmd string, args ...reasonr.Value) error {
		a := reasonr.NewArena()
		res, err := k.Command(ctx, &kind.CommandRequest{Tenant: tenant, Call: reasonr.CommandCall{
			Entity: typ.Ref, ID: id, Command: typ.Method(cmd).Ref, Arena: a, Args: a.Record(0, args...), Caller: c}})
		if err != nil {
			return err
		}
		defer res.Release()
		if len(res.Errors) > 0 {
			return fmt.Errorf("%s: %v", cmd, res.Errors)
		}
		return nil
	}
	boxID := func(i int) reasonr.Value {
		return reasonr.ID(box.Ref, reasonr.UUID([16]byte{0xb0, byte(i >> 8), byte(i)}))
	}
	for i := range 50 {
		if err := run(admin, box, boxID(i), "Put", small, reasonr.Int(int64(i)), reasonr.None); err != nil {
			t.Fatal(err)
		}
	}
	if err := run(admin, box, boxID(0), "Arm", reasonr.Duration(time.Hour)); err != nil {
		t.Fatal(err)
	}
	k1 := reasonr.ID(keeper.Ref, reasonr.UUID([16]byte{0x4b, 1}))
	{
		a := reasonr.NewArena()
		res, err := k.Command(ctx, &kind.CommandRequest{Tenant: tenant, Call: reasonr.CommandCall{
			Entity: keeper.Ref, ID: k1, Command: keeper.Method("Join").Ref, Arena: a, Args: a.Record(0, a.String("Anna"), a.String("A")),
			Caller: reasonr.Caller{Kind: reasonr.CallerUser, Subject: k1, Actor: keeper.Ref}}})
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("Join: %v", err)
		}
		res.Release()
	}
	first, err := k.NewID(ctx, tenant, ticket.Ref)
	if err != nil {
		t.Fatal(err)
	}

	// The load: new boxes and changes of the old ones, repeated while the
	// tenant is held, as the apps repeat.
	var wg sync.WaitGroup
	var done atomic.Bool
	var failed, held, written atomic.Int64
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; !done.Load(); i++ {
				// A new box, or one of the first fifty again.
				n := 1000 + w*10000 + i
				if i%3 == 2 {
					n = i % 50
				}
				time.Sleep(time.Millisecond)
				for {
					err := run(admin, box, boxID(n), "Put", small, reasonr.Int(int64(n)), reasonr.None)
					if err != nil && port.Unavailable(err) {
						held.Add(1)
						time.Sleep(10 * time.Millisecond)
						continue
					}
					if err != nil {
						t.Logf("a failed command: %v", err)
						failed.Add(1)
					}
					written.Add(1)
					break
				}
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	if err := e.MoveTenant(ctx, tenant, "big", t.Logf); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	done.Store(true)
	wg.Wait()
	if failed.Load() > 0 {
		t.Errorf("%d commands failed under the move", failed.Load())
	}
	t.Logf("%d commands, %d repeated while held", written.Load(), held.Load())

	r := e.Router()
	if got := r.Place(tenant); got != "big" {
		t.Fatalf("placed in %s", got)
	}
	big, main := e.Stores["big"].(kind.UnitStore), e.Stores["main"].(kind.UnitStore)
	if r.For(tenant) != big {
		t.Fatal("the router's store is not big")
	}
	// Every box as the last command left it, and its projection row.
	a := reasonr.NewArena()
	var boxes []int
	for i := range 50 {
		boxes = append(boxes, i)
	}
	for w := range 4 {
		for i := 0; i < 10000; i++ {
			if i%3 == 2 {
				continue
			}
			if _, _, ok, _ := e.Store.Load(ctx, tenant, a, box.Ref, boxID(1000+w*10000+i)); !ok {
				break
			}
			boxes = append(boxes, 1000+w*10000+i)
		}
	}
	t.Logf("%d boxes checked", len(boxes))
	for _, i := range boxes {
		st, _, ok, err := big.Load(ctx, tenant, a, box.Ref, boxID(i))
		if err != nil || !ok {
			t.Fatalf("box %d: %v %v", i, ok, err)
		}
		if size := a.Elems(st.Value())[1]; size.Int() != int64(i) {
			t.Errorf("box %d's size: %d", i, size.Int())
		}
		v, _, ok, err := big.Load(ctx, tenant, a, view.Ref, reasonr.ID(view.Ref, boxID(i)))
		if err != nil || !ok {
			t.Fatalf("box %d's view: %v %v", i, ok, err)
		}
		if a.Elems(v.Value())[1] != a.Elems(st.Value())[1] {
			t.Errorf("box %d's view size differs", i)
		}
	}
	// The personal field opens with the keys moved.
	kst, _, ok, err := big.Load(ctx, tenant, a, keeper.Ref, k1)
	if err != nil || !ok || a.Elems(kst.Value())[0].Kind == reasonr.KindNone {
		t.Errorf("the keeper's name: %v %v", ok, err)
	}
	// The timer and the counter.
	es, err := big.(kind.StateTransfer).ExportState(ctx, tenant, a)
	if err != nil || len(es.Timers) != 1 {
		t.Errorf("timers in big: %d %v", len(es.Timers), err)
	}
	next, err := k.NewID(ctx, tenant, ticket.Ref)
	if err != nil || next.Int() <= first.Int() { // a sequence id is its number
		t.Errorf("the counter after the move: %d after %d (%v)", next.Int(), first.Int(), err)
	}
	// The history: the box's events before the move read from the archive.
	hist, _, err := e.History.(kind.History).History(ctx, tenant, a, box.Ref, boxID(1), 100, "")
	if err != nil || len(hist) == 0 {
		t.Errorf("box 1's history: %d %v", len(hist), err)
	}
	// A commit now goes to big, numbered above the last of main.
	before := big.(kind.EffectSource)
	pm, _ := e.Stores["main"].(interface {
		LastPosition(context.Context) (port.Position, error)
	}).LastPosition(ctx)
	if err := run(admin, box, boxID(7), "Put", small, reasonr.Int(7), reasonr.None); err != nil {
		t.Fatal(err)
	}
	units, err := before.Read(ctx, pm, 0)
	if err != nil || len(units) == 0 {
		t.Fatalf("no unit in big above %d: %v", pm, err)
	}
	// The store left refuses the tenant, naming big.
	if _, err := main.NextSequence(ctx, tenant, ticket.Ref, 1); err == nil {
		t.Error("main still numbers the tenant's tickets")
	} else if to, _ := port.MovedTo(err); to != "big" {
		t.Errorf("main's refusal: %v", err)
	}
	// Dropped from main, the tenant stays refused there.
	if err := e.DropMoved(ctx, tenant, "main"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := main.Load(ctx, tenant, a, box.Ref, boxID(1)); ok {
		t.Error("main keeps box 1 after --drop-old")
	}
	if err := e.MoveTenant(ctx, tenant, "big", t.Logf); err == nil {
		t.Error("moved to the store it is in")
	}
	var moved *port.TenantMoved
	if _, err := main.Commit(ctx, tenant, &kind.Unit{Arena: a, Work: &reasonr.UnitOfWork{}, FiredTimer: reasonr.None}); !errors.As(err, &moved) {
		t.Errorf("main's commit after the drop: %v", err)
	}
	_ = host.MoveWait
}
