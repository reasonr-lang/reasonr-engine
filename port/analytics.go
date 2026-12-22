package port

import (
	"context"
	"time"
)

// Analytics (compiler plan 0047): the store keeps a row per event of every
// entity — the event's fields flattened into columns (a value object's
// fields: price.amount), the entity's id, the event's name, the unit's time,
// its position and the event's number — and computes aggregate searches
// over them. The engine converts the model's values into the scalars of
// the columns before it calls the store, and the groups back after; the
// store never needs the model. Every tenant's analytics is its own
// database or schema: no table holds two tenants' rows.

// AnalyticsKind is the kind of an analytics column's values; a scalar of
// it is:
type AnalyticsKind uint8

const (
	AInt       AnalyticsKind = iota // int64: int, bigint
	AFloat                          // float64
	ADecimal                        // string: the digits of a decimal (an exact 128-bit decimal)
	AString                         // string
	ABool                           // bool
	AUUID                           // [16]byte
	ADate                           // time.Time: the day at midnight UTC
	ATimestamp                      // time.Time in UTC, microseconds kept
	ADuration                       // int64: nanoseconds
	AEnum                           // string: the value's name
	ATime                           // int64: nanoseconds since midnight
)

// AnalyticsColumn is a column of a type's rows.
type AnalyticsColumn struct {
	Name string // the field's path: amount, price.amount
	Kind AnalyticsKind
	// List: a list or a set of the kind (an array).
	List bool
}

// AnalyticsTable is the layout of an entity type's rows: the id's kind and
// a column per field of each of its events (one column for a name the
// events share with one type).
type AnalyticsTable struct {
	Type    string
	ID      AnalyticsKind
	Columns []AnalyticsColumn
	// Scope are the entity's current fields the scopes of the type read
	// (compiler plan 0029): the store keeps them by id beside the rows, and
	// a scoped search joins them (AggQuery.Scope reads them as @<field>).
	Scope []AnalyticsColumn
}

// Column returns the column of a name, or nil.
func (t *AnalyticsTable) Column(name string) *AnalyticsColumn {
	for i := range t.Columns {
		if t.Columns[i].Name == name {
			return &t.Columns[i]
		}
	}
	return nil
}

// ScopeColumn returns the Scope column of a name, or nil.
func (t *AnalyticsTable) ScopeColumn(name string) *AnalyticsColumn {
	for i := range t.Scope {
		if t.Scope[i].Name == name {
			return &t.Scope[i]
		}
	}
	return nil
}

// AnalyticsLayout is a model's analytics layout: what the store creates.
// A new column comes with a model's release; a column no event has any
// more stays for the history.
type AnalyticsLayout struct {
	Model  string
	Tables []AnalyticsTable
	// Rollups are the model's rollups (A7): the groups the store keeps.
	Rollups []RollupTable
}

// RollupTable is a rollup's groups: its keys and its measures. The store
// adds the engine's deltas to them: counts and sums added, minimums the
// least, maximums the greatest, a distinct count's values kept as a set.
type RollupTable struct {
	Name     string
	Keys     []AnalyticsColumn
	Measures []RollupMeasureColumn
}

// RollupMeasureColumn is a rollup's measure: its aggregate and the kind of
// its values (a distinct count's: of the values counted).
type RollupMeasureColumn struct {
	Name string
	Func AggFunc
	Kind AnalyticsKind
}

// Column returns the key or measure of a name: its kind and whether it is
// a measure, or false.
func (r *RollupTable) Column(name string) (AnalyticsKind, bool, bool) {
	for _, k := range r.Keys {
		if k.Name == name {
			return k.Kind, false, true
		}
	}
	for _, m := range r.Measures {
		if m.Name == name {
			return m.Kind, true, true
		}
	}
	return 0, false, false
}

// RollupDeltas are what a batch adds to a tenant's rollup: per group, its
// keys then its measures' deltas (a distinct count's: its values, a
// []Scalar).
type RollupDeltas struct {
	Tenant Tenant
	Rollup *RollupTable
	Groups [][]Scalar
}

// AnalyticsRow is an event's row.
type AnalyticsRow struct {
	Position Position // 0: the archived history of an import
	Seq      int      // the event's number in its unit (in the archive, its own)
	Event    string
	ID       Scalar
	At       time.Time
	// By is who made the event's unit of work (compiler plan 0049): the
	// column committedBy; "" — not kept.
	By string
	// Values are the columns' values in Table.Columns order: nil — the event
	// has no such field, or its value is none or sensitive.
	Values []Scalar
}

// AnalyticsRows are rows of one type of a tenant.
type AnalyticsRows struct {
	Tenant Tenant
	Table  *AnalyticsTable
	Rows   []AnalyticsRow
}

// AnalyticsBatch is what the effect stream appends at once: the rows of
// its units, then each tenant's position — the store records it as
// applied in the same transaction, so a repeated batch adds nothing.
type AnalyticsBatch struct {
	Rows    []AnalyticsRows
	Applied map[Tenant]Position
	// Scopes are the current fields of the entities the units changed, by
	// the tables' Scope: a row replaces the entity's older one (Version).
	Scopes []ScopeRows
	// Rollups are the batch's deltas of the rollups: a store applies them
	// with the rows and the positions, once (the engine leaves out the
	// units at or below a tenant's applied position).
	Rollups []RollupDeltas
}

// ScopeRows are the entities' current scope fields of one type of a tenant.
type ScopeRows struct {
	Tenant Tenant
	Table  *AnalyticsTable
	Rows   []ScopeRow
}

// ScopeRow is an entity's current scope fields, in Table.Scope order, as of
// position Version.
type ScopeRow struct {
	ID      Scalar
	Version Position
	Values  []Scalar
}

// AggOp is an aggregate search's expression node (compiler: model.AggOp).
type AggOp uint8

const (
	AggColumn AggOp = iota
	AggValue
	AggKey
	AggAgg
	AggAdd
	AggSub
	AggMul
	AggDiv
	AggEq
	AggNe
	AggLt
	AggLe
	AggGt
	AggGe
	AggAnd
	AggOr
	AggNot
	AggNeg
	AggCoalesce
	AggIn
	AggIsNone
	AggDateIn
	AggHourIn
	AggWeekIn
	AggMonthIn
	AggString
)

// AggExpr is an expression over a row or a group.
type AggExpr struct {
	Op     AggOp
	Column string // AggColumn: an event's field path, or id, event, committedAt
	// Value is AggValue's scalar of kind Kind (nil — none); a list's values
	// are Values (in).
	Value  Scalar
	Values []Scalar
	Kind   AnalyticsKind
	Index  int // AggKey, AggAgg
	Args   []*AggExpr
}

// AggFunc is an aggregate (compiler: model.AggFunc).
type AggFunc uint8

const (
	AggCount AggFunc = iota
	AggSum
	AggAvg
	AggMin
	AggMax
	AggCountDistinct
	AggQuantile
)

// AggFn is an aggregate: its argument (nil for count), its condition, q of
// a quantile, and the kind of its values.
type AggFn struct {
	Func AggFunc
	Arg  *AggExpr
	If   *AggExpr
	Q    float64
	Kind AnalyticsKind // the argument's kind; the result's for count (AInt)
}

// AggSortKey orders the groups by a key or an aggregate.
type AggSortKey struct {
	Agg   bool
	Index int
	Desc  bool
}

// AggQuery is an aggregate search of a tenant's rows of one type: the
// rows of one event (Event) or of every one (""), the rows' condition,
// the keys, the aggregates, the groups' condition, the order, and a page
// (by Cursor, the store's own), a limit, or the totals (one group, even
// of no rows). The order is total: after the sort keys, the keys.
type AggQuery struct {
	Table    *AnalyticsTable
	Event    string
	Where    *AggExpr
	Keys     []*AggExpr
	KeyKinds []AnalyticsKind
	Aggs     []AggFn
	Having   *AggExpr
	Sort     []AggSortKey
	Totals   bool
	Page     bool
	Size     int
	Cursor   string
	Limit    int
	// Stream: every group, passed to fn of AggregateStream as the store
	// reads them (no limit of 100).
	Stream bool
	// Scope is the caller's scopes over the entity's current fields
	// (columns @<field> of Table.Scope); nil — every row.
	Scope *AggExpr
	// Rollup is the rollup the search reads (A7): its columns are its keys
	// and measures by name; Table is then its source's.
	Rollup *RollupTable
}

// AggResult is an aggregate search's groups, each its keys then its
// aggregates as scalars of their kinds (an aggregate of no row: nil), and
// the next page's cursor ("" at the end).
type AggResult struct {
	Groups [][]Scalar
	Next   string
}

// AnalyticsStore is a store of analytics rows.
type AnalyticsStore interface {
	// EnsureAnalytics creates a tenant's database or schema, the tables and
	// the columns of the layout that are missing.
	EnsureAnalytics(ctx context.Context, l *AnalyticsLayout, tenants []Tenant) error
	// AppendAnalytics writes a batch: a row whose position and number are
	// written changes nothing.
	AppendAnalytics(ctx context.Context, b *AnalyticsBatch) error
	// AnalyticsApplied is the last position a tenant's rows were written up to.
	AnalyticsApplied(ctx context.Context, tenant Tenant) (Position, error)
	Aggregate(ctx context.Context, tenant Tenant, q *AggQuery) (*AggResult, error)
	// ReplaceAnalytics drops a tenant's rows of the layout and writes rows
	// anew (reasonrd analytics rebuild), applied up to upto, and its
	// entities' scope fields.
	ReplaceAnalytics(ctx context.Context, tenant Tenant, l *AnalyticsLayout, rows []AnalyticsRows, scopes []ScopeRows, rollups []RollupDeltas, upto Position) error
	// AggregateStream runs a stream's search (q.Stream): fn gets each group
	// as the database sends it; a slow fn makes the store read slower, so
	// the database's answer waits in its socket, not in memory.
	AggregateStream(ctx context.Context, tenant Tenant, q *AggQuery, fn func(group []Scalar) error) error
}

// AnalyticsBI is an analytics store that gives a tenant's BI tool a
// read-only user of the tenant's own database or schema (compiler plan
// 0047, D11): the BI sees the tenant's whole analytics and no other
// tenant's. The engine's scopes do not apply to it: it is given to those
// who may see the tenant's whole history. EnsureBIUser creates the user or
// sets its password, and returns its name.
type AnalyticsBI interface {
	EnsureBIUser(ctx context.Context, tenant Tenant, password string) (string, error)
}
