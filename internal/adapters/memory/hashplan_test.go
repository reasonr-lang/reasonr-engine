package memory_test

import (
	"context"
	"slices"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/kind/kindtest"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestHashPlan (compiler plan 0049): an index planned using hash finds by
// == and in through its buckets, with the same rows as without the plan,
// and follows the rows' changes.
func TestHashPlan(t *testing.T) {
	m := kindtest.Machine(t)
	s := m.Schema()
	box, view := s.Lookup("Box"), s.Lookup("BoxView")
	var bySize reasonr.IndexRef
	for _, ix := range view.Indexes {
		if ix.Name == "bySize" {
			bySize = ix.Ref
		}
	}
	size := view.Field("size")
	for _, plans := range []port.Plans{nil, {"BoxView.bySize": {Using: "hash"}}} {
		programs := kernel.NewPrograms()
		programs.Set(port.DefaultTenant, m)
		store := memory.NewStore(programs)
		store.SetPlans(plans)
		k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Clock: memory.NewClock(memory.DefaultNow)})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		admin := reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"admin"}}
		put := func(i int, cmd string, args ...reasonr.Value) {
			a := reasonr.NewArena()
			id := reasonr.ID(box.Ref, reasonr.UUID([16]byte{0x4a, byte(i)}))
			res, err := k.Command(ctx, &kind.CommandRequest{Tenant: port.DefaultTenant, Call: reasonr.CommandCall{Entity: box.Ref, ID: id,
				Command: box.Method(cmd).Ref, Args: a.Record(0, args...), Arena: a, Caller: admin}})
			if err != nil || len(res.Errors) > 0 {
				t.Fatalf("%s: %v %v", cmd, err, res)
			}
			res.Release()
		}
		small := reasonr.Enum(s.Lookup("Kind").Ref, 0)
		for i := range 30 {
			put(i, "Put", small, reasonr.Int(int64(i%5)), reasonr.None)
		}
		find := func(c reasonr.Cond) []int64 {
			a := reasonr.NewArena()
			if c.Op == reasonr.OpIn {
				c.Value = a.List(reasonr.Int(1), reasonr.Int(3))
			}
			rows, err := store.Find(ctx, port.DefaultTenant, a, &reasonr.FindSpec{Type: view.Ref, Index: bySize, Limit: 100, Cursor: reasonr.None, Where: []reasonr.Cond{c}})
			if err != nil {
				t.Fatal(err)
			}
			var out []int64
			for _, r := range a.Elems(rows.Records) {
				out = append(out, a.Elems(r)[size.Ref].Int())
			}
			slices.Sort(out)
			return out
		}
		eq := reasonr.Cond{Field: reasonr.FieldPath{size.Ref}, Op: reasonr.OpEq, Value: reasonr.Int(2)}
		in := reasonr.Cond{Field: reasonr.FieldPath{size.Ref}, Op: reasonr.OpIn}
		if got := find(eq); len(got) != 6 || got[0] != 2 {
			t.Fatalf("plans %v, size == 2: %v", plans, got)
		}
		if got := find(in); len(got) != 12 || got[0] != 1 || got[11] != 3 {
			t.Fatalf("plans %v, size in [1, 3]: %v", plans, got)
		}
		put(2, "Put", small, reasonr.Int(4), reasonr.None) // a row of size 2 moves to 4
		if got := find(eq); len(got) != 5 {
			t.Fatalf("plans %v, after a change: %v", plans, got)
		}
	}
}
