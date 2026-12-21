package dispatch

import (
	"context"
	"errors"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Projections are the asynchronous projections of one store: operations on
// its projections are applied by position; a unit without them only
// records the position, so that Applied catches up with the stream (after).
type Projections struct {
	ConsumerName string
	Store        kind.ProjectionStore
	Catalog      kind.Catalog
	Names        map[string]bool // the names of this store's projections
}

func (p *Projections) Name() string { return p.ConsumerName }

func (p *Projections) Deliver(ctx context.Context, u *kind.CommittedUnit, _ int, _ func(int, string) error) error {
	s, err := p.Catalog.Schema(u.Tenant)
	if deleted(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var ops []reasonr.ProjectionOp
	for _, op := range u.Projections {
		if ti := s.Type(op.Projection); ti != nil && p.Names[ti.Name] {
			ops = append(ops, op)
		}
	}
	var forget kind.Forget
	if len(u.Forget) > 0 {
		forget.Subjects = u.Forget
		for name := range p.Names {
			if ti := s.Lookup(name); ti != nil {
				forget.Types = append(forget.Types, ti.Ref)
			}
		}
	}
	return p.Store.Apply(ctx, u.Tenant, u.Position, u.Arena, ops, u.Keys, forget)
}

var _ BatchConsumer = (*Projections)(nil)

// errBatchForget: a unit of the batch forgets subjects — the units go one
// by one, so the erasure keeps its place among the writes.
var errBatchForget = errors.New("dispatch: a unit of the batch forgets subjects")

// DeliverBatch applies the units' operations at once when the store can
// (kind.ProjectionBatcher): a hot row is written once per batch, not per
// unit.
func (p *Projections) DeliverBatch(ctx context.Context, units []kind.CommittedUnit) error {
	pb, ok := p.Store.(kind.ProjectionBatcher)
	if !ok {
		return errors.ErrUnsupported
	}
	batch := make([]kind.ProjectionUnit, 0, len(units))
	for i := range units {
		u := &units[i]
		if len(u.Forget) > 0 {
			return errBatchForget
		}
		s, err := p.Catalog.Schema(u.Tenant)
		if deleted(err) {
			continue
		}
		if err != nil {
			return err
		}
		var ops []reasonr.ProjectionOp
		for _, op := range u.Projections {
			if ti := s.Type(op.Projection); ti != nil && p.Names[ti.Name] {
				ops = append(ops, op)
			}
		}
		batch = append(batch, kind.ProjectionUnit{Tenant: u.Tenant, Position: u.Position, Arena: u.Arena, Ops: ops, Keys: u.Keys})
	}
	return pb.ApplyBatch(ctx, batch)
}

// deleted reports that the tenant of a unit of work is deleted (an
// ephemeral test tenant whose units the stream had not reached): there is
// nothing to deliver, and the stream goes on for the other tenants.
//
// A tenant this process does not know but did not delete belongs to a
// process that knows it: another release during a rollout, which added
// the tenant (compiler plan 0046). The unit is not passed by: the
// delivery fails and is repeated, the cursor waiting, until a process
// that knows the tenant takes the stream or UnknownTenantWait passes —
// then the unit is passed by, so that a tenant removed from the
// configuration does not stop the stream for good.
func deleted(err error) bool {
	if errors.Is(err, port.ErrDeletedTenant) {
		return true
	}
	if !errors.Is(err, port.ErrUnknownTenant) {
		return false
	}
	key := err.Error()
	now := time.Now()
	first, _ := unknownSince.LoadOrStore(key, now)
	return now.Sub(first.(time.Time)) >= UnknownTenantWait
}

// UnknownTenantWait is how long the effect stream waits at a unit of a
// tenant this process does not know before passing it by.
var UnknownTenantWait = 15 * time.Minute

// unknownSince: when the stream first met each unknown tenant's unit.
var unknownSince sync.Map

// Events is the event store.
type Events struct {
	Sink ports.EventStore
	// OnAppend is called after the cursor moves past written events: it
	// wakes this process's bus (Bus.Wake), which reads up to that cursor;
	// nil — not called.
	OnAppend func()
}

func (e *Events) Name() string { return EventsConsumer }

func (e *Events) Deliver(ctx context.Context, u *kind.CommittedUnit, _ int, _ func(int, string) error) error {
	if len(u.Entities) == 0 {
		return nil
	}
	return e.Sink.Append(ctx, []kind.CommittedUnit{*u})
}

// DeliverBatch writes the events of a batch in one operation.
func (e *Events) DeliverBatch(ctx context.Context, units []kind.CommittedUnit) error {
	return e.Sink.Append(ctx, units)
}

// Moved wakes the bus: the events up to the new cursor are written.
func (e *Events) Moved() {
	if e.OnAppend != nil {
		e.OnAppend()
	}
}

// Analytics appends the analytics rows of the units' events (compiler plan
// 0047).
type Analytics struct {
	Store kind.Analytics
}

func (an *Analytics) Name() string { return kind.AnalyticsConsumer }

func (an *Analytics) Deliver(ctx context.Context, u *kind.CommittedUnit, _ int, _ func(int, string) error) error {
	if len(u.Entities) == 0 {
		return nil
	}
	return an.Store.AppendRows(ctx, []kind.CommittedUnit{*u})
}

// DeliverBatch appends the rows of a batch in one operation.
func (an *Analytics) DeliverBatch(ctx context.Context, units []kind.CommittedUnit) error {
	return an.Store.AppendRows(ctx, units)
}

// Forgets is the forget journal (RFC §20.3): the subjects forgotten by
// units of work, in the crypto.forget_log store.
type Forgets struct {
	Log     port.ForgetLog
	Catalog kind.Catalog
}

func (f *Forgets) Name() string { return "forget_log" }

var _ BatchConsumer = (*Forgets)(nil)

func (f *Forgets) Deliver(ctx context.Context, u *kind.CommittedUnit, _ int, _ func(int, string) error) error {
	entries, err := f.entries(u)
	if err != nil || len(entries) == 0 {
		return err
	}
	return f.Log.Record(ctx, entries)
}

// DeliverBatch records a batch's forgets in one operation; a batch of
// units that forget nothing — almost every batch — costs no write but the
// cursor's, so the journal keeps up with the stream.
func (f *Forgets) DeliverBatch(ctx context.Context, units []kind.CommittedUnit) error {
	var all []port.Forgotten
	for i := range units {
		entries, err := f.entries(&units[i])
		if err != nil {
			return err
		}
		all = append(all, entries...)
	}
	if len(all) == 0 {
		return nil
	}
	return f.Log.Record(ctx, all)
}

// entries are the journal's entries of a unit: the subjects it forgot.
func (f *Forgets) entries(u *kind.CommittedUnit) ([]port.Forgotten, error) {
	if len(u.Forget) == 0 {
		return nil, nil
	}
	s, err := f.Catalog.Schema(u.Tenant)
	if deleted(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	refs, err := storekit.Refs(s, u.Arena, u.Forget)
	if err != nil {
		return nil, err
	}
	entries := make([]port.Forgotten, len(refs))
	for i, ref := range refs {
		entries[i] = port.Forgotten{Tenant: u.Tenant, Position: u.Position, At: u.At, Subject: ref}
	}
	return entries, nil
}
