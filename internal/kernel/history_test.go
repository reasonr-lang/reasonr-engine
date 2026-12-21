package kernel_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// noHistory is a main store that keeps no event history, as a row store
// whose events go to another store.
type noHistory struct{ kind.UnitStore }

// lagging is an event store written after commit, as by the effect stream.
type lagging struct {
	*memory.Store
	written atomic.Uint64
}

func (l *lagging) Reached(_ context.Context, _ port.Tenant, after port.Position) (bool, error) {
	return port.Position(l.written.Load()) >= after, nil
}

// TestHistoryFromEventLog: with an event store (Config.Events) a history
// comes from it, and a query with after waits until it has the events of
// that position — the caller sees the events of its own command.
func TestHistoryFromEventLog(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("history"), reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	programs := kernel.NewPrograms()
	programs.Set(tenant, m)
	main := memory.NewStore(programs)
	events := &lagging{Store: memory.NewStore(programs)}
	k, err := kernel.New(kernel.Config{Programs: programs, Store: noHistory{main}, Clock: memory.NewClock(start), Events: events})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := m.Schema()
	account := s.Lookup("Account").Ref
	clerk := reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"clerk"}}
	a := reasonr.NewArena()
	id, err := k.NewID(ctx, tenant, account)
	if err != nil {
		t.Fatal(err)
	}
	res, err := k.Command(ctx, &kind.CommandRequest{Tenant: tenant, Call: reasonr.CommandCall{
		Entity: account, ID: id, Command: s.Type(account).Method("Open").Ref, Args: a.Record(0, a.String("Ann")), Arena: a, Caller: clerk}})
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("Open: %v %v", err, res)
	}
	pos := res.Position
	res.Release()
	// The effect stream writes the unit 30 ms after its commit.
	go func() {
		time.Sleep(30 * time.Millisecond)
		units, _ := main.Read(ctx, 0, 0)
		_ = events.Append(ctx, units)
		events.written.Store(uint64(pos))
	}()
	recent := func(after port.Position) int {
		out, err := k.Query(ctx, &kind.QueryRequest{Tenant: tenant, After: after, Call: reasonr.QueryCall{
			Type: account, Query: s.Type(account).Method("Recent").Ref, Args: a.Record(0, id, reasonr.Int(10)), Arena: a, Caller: clerk}})
		if err != nil {
			t.Fatalf("Recent: %v", err)
		}
		defer out.Release()
		return len(out.Arena.Elems(out.Result))
	}
	if n := recent(0); n != 0 {
		t.Fatalf("without after, before the event store has the unit: %d events", n)
	}
	if n := recent(pos); n != 1 {
		t.Fatalf("with after: %d events, want the one of Open", n)
	}
}
