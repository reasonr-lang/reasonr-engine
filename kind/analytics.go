package kind

import (
	"context"

	reasonr "github.com/tycheg/reasonr-compiler"
	"github.com/tycheg/reasonr-engine/port"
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
}

// AnalyticsLog is the analytics a kernel's queries read: the store and
// whether its rows reached a position (a query's after).
type AnalyticsLog interface {
	Aggregate(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, s *reasonr.AggSpec) (reasonr.AggRows, error)
	Reached(ctx context.Context, tenant port.Tenant, after port.Position) (bool, error)
}
