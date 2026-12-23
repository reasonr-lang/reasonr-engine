package kindcore

import (
	"context"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// AnalyticsConsumer is the effect stream's consumer of the analytics rows
// (compiler plan 0047).
const AnalyticsConsumer = "analytics"

// Analytics is a store of analytics rows (compiler plan 0047): a row per
// event of every entity — its arguments without the sensitive ones, the
// entity's id, the event's name and the unit's time — appended after
// commit by the effect stream, and the aggregate searches over them.
type Analytics interface {
	// AppendRows writes the rows of the units' events. A position already
	// written changes nothing (the stream delivers at least once).
	AppendRows(ctx context.Context, units []CommittedUnit) error
	// Aggregate runs an aggregate search over a tenant's rows.
	Aggregate(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, s *reasonr.AggSpec) (reasonr.AggRows, error)
	// AggregateStream runs a stream's search: fn gets each group in the
	// arena of its chunk, valid until fn returns.
	AggregateStream(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, s *reasonr.AggSpec, fn func(ga *reasonr.Arena, group reasonr.Value) error) error
}

// AnalyticsLog is the analytics a kernel's queries read: the store and
// whether its rows reached a position (a query's after).
type AnalyticsLog interface {
	Aggregate(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, s *reasonr.AggSpec) (reasonr.AggRows, error)
	AggregateStream(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, s *reasonr.AggSpec, fn func(ga *reasonr.Arena, group reasonr.Value) error) error
	Reached(ctx context.Context, tenant port.Tenant, after port.Position) (bool, error)
}

// AnalyticsEvent is an event a rebuild writes as a row: the entity, the
// event, its arguments (sensitive ones none), when, its position (0 for
// the archived history of an import) and its number.
type AnalyticsEvent struct {
	Type     reasonr.TypeRef
	ID       reasonr.Value
	Event    reasonr.MethodRef
	Args     reasonr.Record
	At       time.Time
	Position port.Position
	Seq      int
	By       string // who made its unit of work
}

// AnalyticsRebuilder is an analytics store that takes a tenant's rows anew
// from the event store (reasonrd analytics rebuild): ReplaceRows drops the
// tenant's rows and writes the events, each a row, then the rows stand at
// position upto — the stream's rows up to it are already there.
type AnalyticsRebuilder interface {
	ReplaceRows(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, events []AnalyticsEvent, upto port.Position) error
}
