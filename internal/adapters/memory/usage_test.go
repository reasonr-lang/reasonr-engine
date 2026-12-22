package memory_test

import (
	"bytes"
	"context"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// usageOf is a type's accounted usage, or zero.
func usageOf(us []kind.MemoryUsage, typ string) kind.MemoryUsage {
	for _, u := range us {
		if u.Type == typ {
			return u
		}
	}
	return kind.MemoryUsage{}
}

// TestUsage (compiler plan 0048, O7): the rows' bytes by type kept on
// every write and eviction, and the same after a snapshot's recount.
func TestUsage(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("taxi"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	programs := kernel.NewPrograms()
	programs.Set(port.DefaultTenant, m)
	store := memory.NewStore(programs)
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Clock: memory.NewClock(memory.DefaultNow)})
	if err != nil {
		t.Fatal(err)
	}
	s := m.Schema()
	driver := s.Lookup("Dispatch.Driver")
	register := driver.Method("Register")
	ctx := context.Background()
	js := codecs.JSONOf(s, codecs.Options{})
	for i, plate := range []string{"A001AA77", "A002AA77"} {
		a := reasonr.NewArena()
		id, err := js.DecodeIDText(a, driver.Ref, "00000000-0000-4000-8000-00000000000"+string(rune('1'+i)))
		if err != nil {
			t.Fatal(err)
		}
		args, err := js.DecodeArgs(a, register.Params, []byte(`{"driverName":"John","driverCar":{"plate":"`+plate+`","model":"Kia Rio","carClass":"economy"}}`))
		if err != nil {
			t.Fatal(err)
		}
		res, err := k.Command(ctx, &kind.CommandRequest{Tenant: port.DefaultTenant, Call: reasonr.CommandCall{Entity: driver.Ref, ID: id,
			Command: register.Ref, Args: args, Arena: a, Caller: reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"admin"}}}})
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("Register: %v %v", err, res)
		}
		res.Release()
	}
	u := usageOf(store.Usage(), "Dispatch.Driver")
	if u.Rows != 2 || u.Bytes <= 0 || u.IndexBytes <= 0 || u.Tenant != port.DefaultTenant {
		t.Fatalf("after two registrations: %+v", u)
	}
	var b bytes.Buffer
	if err := store.Snapshot(&b); err != nil {
		t.Fatal(err)
	}
	if again := usageOf(store.Usage(), "Dispatch.Driver"); again != u {
		t.Fatalf("the snapshot's recount: %+v, kept %+v", again, u)
	}
	all := func(reasonr.TypeRef, string, port.Position) bool { return true }
	if removed, more := store.EvictBatch(ctx, port.DefaultTenant, 1, all); !more || len(removed[driver.Ref]) != 1 {
		t.Fatalf("a batch of one: %v %v", removed, more)
	}
	if u := usageOf(store.Usage(), "Dispatch.Driver"); u.Rows != 1 {
		t.Fatalf("after a batch of one: %+v", u)
	}
	store.Evict(ctx, port.DefaultTenant, all)
	if u := usageOf(store.Usage(), "Dispatch.Driver"); u.Rows != 0 || u.Bytes != 0 || u.IndexBytes != 0 {
		t.Fatalf("after the eviction: %+v", u)
	}
}
