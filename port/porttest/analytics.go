package porttest

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// RunAnalytics checks an analytics store (compiler plan 0047): the rows
// appended once whatever the batches repeat, and every aggregate search
// giving what the memory reference gives — its groups, their order, the
// pages, the totals of no row. open returns a store; each check uses a
// tenant of its own.
func RunAnalytics(t *testing.T, open func(t *testing.T) port.AnalyticsStore) {
	t.Run("aggregates", func(t *testing.T) { analyticsAggregates(t, open(t)) })
	t.Run("repeats", func(t *testing.T) { analyticsRepeats(t, open(t)) })
	t.Run("replace", func(t *testing.T) { analyticsReplace(t, open(t)) })
	t.Run("new column", func(t *testing.T) { analyticsNewColumn(t, open(t)) })
	t.Run("scopes", func(t *testing.T) { analyticsScopes(t, open(t)) })
	t.Run("rollups", func(t *testing.T) { analyticsRollups(t, open(t)) })
}

var orderTable = port.AnalyticsTable{Type: "Shop.Order", ID: port.AUUID, Scope: []port.AnalyticsColumn{{Name: "base", Kind: port.AString}}, Columns: []port.AnalyticsColumn{
	{Name: "classCode", Kind: port.AEnum},
	{Name: "amount", Kind: port.ADecimal},
	{Name: "late", Kind: port.AInt},
	{Name: "price.currency", Kind: port.AString},
	{Name: "tags", Kind: port.AString, List: true},
	{Name: "reason", Kind: port.AString},
}}

func analyticsLayout() *port.AnalyticsLayout {
	t := orderTable
	t.Columns = append([]port.AnalyticsColumn(nil), orderTable.Columns...)
	t.Scope = append([]port.AnalyticsColumn(nil), orderTable.Scope...)
	return &port.AnalyticsLayout{Model: "base", Tables: []port.AnalyticsTable{t}}
}

func anTenant() port.Tenant { return port.Tenant(fmt.Sprintf("an-%d", rand.Uint64()%1e12)) }

func uuidOf(n byte) [16]byte { return [16]byte{15: n} }

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// orders are six rows: five placed, one cancelled; Berlin's day of
// 23:30Z on the 1st is the 2nd.
func orders(t *port.AnalyticsTable) []port.AnalyticsRow {
	placed := func(pos int, at, class, amount string, late any, currency string) port.AnalyticsRow {
		by := "Shop.Clerk:k1"
		if pos%2 == 0 {
			by = "Shop.Customer:c" + string(rune('0'+pos))
		}
		return port.AnalyticsRow{Position: port.Position(pos), Seq: 1, Event: "placed", ID: uuidOf(byte(pos)), At: ts(at), By: by,
			Values: []port.Scalar{class, amount, late, currency, []port.Scalar{"a"}, nil}}
	}
	return []port.AnalyticsRow{
		placed(1, "2026-10-01T10:00:00Z", "economy", "10.00", int64(0), "EUR"),
		placed(2, "2026-10-01T23:30:00Z", "economy", "20.00", int64(7), "USD"),
		placed(3, "2026-10-02T08:00:00Z", "economy", "5.50", int64(6), "EUR"),
		placed(4, "2026-10-02T09:00:00Z", "comfort", "30.00", int64(0), "EUR"),
		{Position: 5, Seq: 1, Event: "cancelled", ID: uuidOf(4), At: ts("2026-10-02T10:00:00Z"), By: "Shop.Clerk:k5", Values: []port.Scalar{nil, nil, nil, nil, nil, "late"}},
		placed(6, "2026-10-03T09:00:00Z", "comfort", "1.00", nil, "EUR"),
	}
}

func setup(t *testing.T, s port.AnalyticsStore) (port.Tenant, *port.AnalyticsLayout) {
	t.Helper()
	ctx := context.Background()
	tenant, l := anTenant(), analyticsLayout()
	if err := s.EnsureAnalytics(ctx, l, []port.Tenant{tenant}); err != nil {
		t.Fatal(err)
	}
	tab := &l.Tables[0]
	if err := s.AppendAnalytics(ctx, &port.AnalyticsBatch{Rows: []port.AnalyticsRows{{Tenant: tenant, Table: tab, Rows: orders(tab)}},
		Applied: map[port.Tenant]port.Position{tenant: 6}}); err != nil {
		t.Fatal(err)
	}
	return tenant, l
}

func col(name string) *port.AggExpr { return &port.AggExpr{Op: port.AggColumn, Column: name} }

func val(k port.AnalyticsKind, v port.Scalar) *port.AggExpr {
	return &port.AggExpr{Op: port.AggValue, Kind: k, Value: v}
}

func op(o port.AggOp, args ...*port.AggExpr) *port.AggExpr { return &port.AggExpr{Op: o, Args: args} }

func agg(f port.AggFunc, k port.AnalyticsKind, arg, cond *port.AggExpr) port.AggFn {
	return port.AggFn{Func: f, Kind: k, Arg: arg, If: cond}
}

// norm prints groups so that equal values print equally whatever the
// store's scalar: decimals by their value, times in UTC.
func norm(groups [][]port.Scalar) string {
	var b strings.Builder
	for _, g := range groups {
		b.WriteString("[")
		for i, x := range g {
			if i > 0 {
				b.WriteString(" ")
			}
			switch v := x.(type) {
			case string:
				if strings.Contains(v, ".") && strings.Trim(v, "0123456789.-") == "" {
					v = strings.TrimRight(strings.TrimRight(v, "0"), ".")
				}
				b.WriteString(v)
			case time.Time:
				b.WriteString(v.UTC().Format(time.DateOnly))
			case nil:
				b.WriteString("none")
			default:
				fmt.Fprint(&b, v)
			}
		}
		b.WriteString("]")
	}
	return b.String()
}

func run(t *testing.T, s port.AnalyticsStore, tenant port.Tenant, q *port.AggQuery, want string) *port.AggResult {
	t.Helper()
	r, err := s.Aggregate(context.Background(), tenant, q)
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if got := norm(r.Groups); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	return r
}

func analyticsAggregates(t *testing.T, s port.AnalyticsStore) {
	tenant, l := setup(t, s)
	tab := &l.Tables[0]
	late5 := op(port.AggGt, col("late"), val(port.AInt, int64(5)))
	// The totals of the placed rows.
	run(t, s, tenant, &port.AggQuery{Table: tab, Event: "placed", Totals: true, Aggs: []port.AggFn{
		agg(port.AggCount, port.AInt, nil, nil),
		agg(port.AggSum, port.ADecimal, col("amount"), nil),
		agg(port.AggCountDistinct, port.AEnum, col("classCode"), nil),
		agg(port.AggCount, port.AInt, nil, late5),
		agg(port.AggMax, port.AInt, col("late"), nil),
		agg(port.AggMin, port.ADecimal, col("amount"), nil),
		agg(port.AggAvg, port.AInt, col("late"), nil),
		{Func: port.AggQuantile, Kind: port.AInt, Arg: col("late"), Q: 0.5},
	}}, "[5 66.5 2 2 7 1 3.25 0]")
	// The totals of no row: one group, the sum 0, the maximum none.
	run(t, s, tenant, &port.AggQuery{Table: tab, Event: "placed", Totals: true,
		Where: op(port.AggGt, col("amount"), val(port.ADecimal, "1000")),
		Aggs:  []port.AggFn{agg(port.AggCount, port.AInt, nil, nil), agg(port.AggSum, port.ADecimal, col("amount"), nil), agg(port.AggMax, port.AInt, col("late"), nil)},
	}, "[0 0 none]")
	// By Berlin's day, in pages of two.
	day := &port.AggQuery{Table: tab, Event: "placed", Page: true, Size: 2,
		Keys:     []*port.AggExpr{op(port.AggDateIn, col("committedAt"), val(port.AString, "Europe/Berlin"))},
		KeyKinds: []port.AnalyticsKind{port.ADate},
		Aggs:     []port.AggFn{agg(port.AggCount, port.AInt, nil, nil), agg(port.AggSum, port.ADecimal, col("amount"), nil)},
		Sort:     []port.AggSortKey{{Index: 0}},
	}
	r := run(t, s, tenant, day, "[2026-10-01 1 10][2026-10-02 3 55.5]")
	if r.Next == "" {
		t.Fatal("no next page")
	}
	day.Cursor = r.Next
	if r = run(t, s, tenant, day, "[2026-10-03 1 1]"); r.Next != "" {
		t.Errorf("a page after the last: %q", r.Next)
	}
	// The same as a stream: every group, in order.
	stream := *day
	stream.Page, stream.Size, stream.Cursor, stream.Stream = false, 0, "", true
	var got [][]port.Scalar
	if err := s.AggregateStream(context.Background(), tenant, &stream, func(g []port.Scalar) error {
		got = append(got, append([]port.Scalar(nil), g...))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := norm(got); n != "[2026-10-01 1 10][2026-10-02 3 55.5][2026-10-03 1 1]" {
		t.Errorf("stream: %s", n)
	}
	// By class, the groups of more than one row, the biggest sum first, the top one.
	run(t, s, tenant, &port.AggQuery{Table: tab, Event: "placed", Limit: 1,
		Keys: []*port.AggExpr{col("classCode")}, KeyKinds: []port.AnalyticsKind{port.AEnum},
		Aggs:   []port.AggFn{agg(port.AggCount, port.AInt, nil, nil), agg(port.AggSum, port.ADecimal, col("amount"), nil)},
		Having: op(port.AggGt, &port.AggExpr{Op: port.AggAgg, Index: 0}, val(port.AInt, int64(1))),
		Sort:   []port.AggSortKey{{Agg: true, Index: 1, Desc: true}},
	}, "[economy 3 35.5]")
	// By who made the units of work (the audit): the column committedBy.
	run(t, s, tenant, &port.AggQuery{Table: tab, Limit: 10,
		Keys: []*port.AggExpr{col("committedBy")}, KeyKinds: []port.AnalyticsKind{port.AString},
		Aggs: []port.AggFn{agg(port.AggCount, port.AInt, nil, nil)},
		Sort: []port.AggSortKey{{Index: 0}},
	}, "[Shop.Clerk:k1 2][Shop.Clerk:k5 1][Shop.Customer:c2 1][Shop.Customer:c4 1][Shop.Customer:c6 1]")
	run(t, s, tenant, &port.AggQuery{Table: tab, Event: "placed", Totals: true,
		Where: op(port.AggEq, col("committedBy"), val(port.AString, "Shop.Clerk:k1")),
		Aggs:  []port.AggFn{agg(port.AggCount, port.AInt, nil, nil)},
	}, "[2]")
	// Every event by its name.
	run(t, s, tenant, &port.AggQuery{Table: tab, Limit: 10,
		Keys: []*port.AggExpr{col("event")}, KeyKinds: []port.AnalyticsKind{port.AString},
		Aggs: []port.AggFn{agg(port.AggCount, port.AInt, nil, nil), agg(port.AggCountDistinct, port.AUUID, col("id"), nil)},
		Sort: []port.AggSortKey{{Index: 0}},
	}, "[cancelled 1 1][placed 5 5]")
	// in, a value object's field, ?? and is none.
	run(t, s, tenant, &port.AggQuery{Table: tab, Event: "placed", Totals: true,
		Where: op(port.AggAnd, op(port.AggIn, col("price.currency"), &port.AggExpr{Op: port.AggValue, Kind: port.AString, Values: []port.Scalar{"EUR"}}),
			op(port.AggGe, col("amount"), val(port.ADecimal, "5.00"))),
		Aggs: []port.AggFn{agg(port.AggCount, port.AInt, nil, nil), agg(port.AggSum, port.ADecimal, col("amount"), nil),
			agg(port.AggCount, port.AInt, nil, op(port.AggGt, op(port.AggCoalesce, col("late"), val(port.AInt, int64(0))), val(port.AInt, int64(5)))),
			agg(port.AggCount, port.AInt, nil, op(port.AggIsNone, col("late")))},
	}, "[3 45.5 1 0]")
	// None in && and ||: as SQL's null, not true — none && true counts no
	// row, none || true counts it.
	lateZero := op(port.AggEq, col("late"), val(port.AInt, int64(0)))
	run(t, s, tenant, &port.AggQuery{Table: tab, Event: "placed", Totals: true, Aggs: []port.AggFn{
		agg(port.AggCount, port.AInt, nil, op(port.AggAnd, lateZero, op(port.AggGe, col("amount"), val(port.ADecimal, "1.00")))),
		agg(port.AggCount, port.AInt, nil, op(port.AggOr, lateZero, op(port.AggGt, col("amount"), val(port.ADecimal, "100")))),
		agg(port.AggCount, port.AInt, nil, op(port.AggOr, lateZero, op(port.AggGe, col("amount"), val(port.ADecimal, "1.00")))),
	}}, "[2 2 5]")
	// The week's Monday and the month's first day.
	run(t, s, tenant, &port.AggQuery{Table: tab, Event: "placed", Limit: 10,
		Keys:     []*port.AggExpr{op(port.AggWeekIn, col("committedAt"), val(port.AString, "UTC")), op(port.AggMonthIn, col("committedAt"), val(port.AString, "UTC"))},
		KeyKinds: []port.AnalyticsKind{port.ADate, port.ADate},
		Aggs:     []port.AggFn{agg(port.AggCount, port.AInt, nil, nil)},
	}, "[2026-09-28 2026-10-01 5]")
}

// analyticsRepeats: a batch the stream delivers again adds nothing, and
// the position stays the greatest.
func analyticsRepeats(t *testing.T, s port.AnalyticsStore) {
	tenant, l := setup(t, s)
	ctx := context.Background()
	tab := &l.Tables[0]
	if err := s.AppendAnalytics(ctx, &port.AnalyticsBatch{Rows: []port.AnalyticsRows{{Tenant: tenant, Table: tab, Rows: orders(tab)[:3]}},
		Applied: map[port.Tenant]port.Position{tenant: 3}}); err != nil {
		t.Fatal(err)
	}
	run(t, s, tenant, &port.AggQuery{Table: tab, Totals: true, Aggs: []port.AggFn{agg(port.AggCount, port.AInt, nil, nil)}}, "[6]")
	pos, err := s.AnalyticsApplied(ctx, tenant)
	if err != nil || pos != 6 {
		t.Errorf("applied %d %v, want 6", pos, err)
	}
}

// analyticsReplace: a rebuild drops the rows and writes them anew.
func analyticsReplace(t *testing.T, s port.AnalyticsStore) {
	tenant, l := setup(t, s)
	ctx := context.Background()
	tab := &l.Tables[0]
	archived := orders(tab)[:2]
	for i := range archived {
		archived[i].Position, archived[i].Seq = 0, i+1 // the archived history of an import
	}
	if err := s.ReplaceAnalytics(ctx, tenant, l, []port.AnalyticsRows{{Tenant: tenant, Table: tab, Rows: archived}}, nil, nil, 9); err != nil {
		t.Fatal(err)
	}
	run(t, s, tenant, &port.AggQuery{Table: tab, Totals: true, Aggs: []port.AggFn{agg(port.AggCount, port.AInt, nil, nil),
		agg(port.AggSum, port.ADecimal, col("amount"), nil)}}, "[2 30]")
	if pos, err := s.AnalyticsApplied(ctx, tenant); err != nil || pos != 9 {
		t.Errorf("applied %d %v, want 9", pos, err)
	}
}

// analyticsNewColumn: a model's release adds a field; the older rows have
// none in it.
func analyticsNewColumn(t *testing.T, s port.AnalyticsStore) {
	tenant, l := setup(t, s)
	ctx := context.Background()
	l.Tables[0].Columns = append(l.Tables[0].Columns, port.AnalyticsColumn{Name: "tip", Kind: port.ADecimal})
	if err := s.EnsureAnalytics(ctx, l, []port.Tenant{tenant}); err != nil {
		t.Fatal(err)
	}
	tab := &l.Tables[0]
	row := orders(tab)[0]
	row.Position, row.Values = 7, append(append([]port.Scalar(nil), row.Values...), "2.00")
	if err := s.AppendAnalytics(ctx, &port.AnalyticsBatch{Rows: []port.AnalyticsRows{{Tenant: tenant, Table: tab, Rows: []port.AnalyticsRow{row}}},
		Applied: map[port.Tenant]port.Position{tenant: 7}}); err != nil {
		t.Fatal(err)
	}
	run(t, s, tenant, &port.AggQuery{Table: tab, Event: "placed", Totals: true, Aggs: []port.AggFn{agg(port.AggCount, port.AInt, nil, nil),
		agg(port.AggSum, port.ADecimal, col("tip"), nil), agg(port.AggCount, port.AInt, nil, op(port.AggIsNone, col("tip")))}}, "[6 2 5]")
}

// analyticsScopes: a scoped search counts the rows of the entities whose
// current scope fields pass — a later version replaces an earlier one, an
// earlier one does not replace a later; an entity without its fields is
// not counted.
func analyticsScopes(t *testing.T, s port.AnalyticsStore) {
	tenant, l := setup(t, s)
	ctx := context.Background()
	tab := &l.Tables[0]
	scope := func(n byte, base string, version port.Position) port.ScopeRow {
		return port.ScopeRow{ID: uuidOf(n), Version: version, Values: []port.Scalar{base}}
	}
	batch := func(rows ...port.ScopeRow) {
		t.Helper()
		if err := s.AppendAnalytics(ctx, &port.AnalyticsBatch{Applied: map[port.Tenant]port.Position{tenant: 6},
			Scopes: []port.ScopeRows{{Tenant: tenant, Table: tab, Rows: rows}}}); err != nil {
			t.Fatal(err)
		}
	}
	batch(scope(1, "north", 1), scope(2, "south", 2), scope(3, "north", 3), scope(4, "north", 4))
	batch(scope(4, "south", 5), scope(1, "south", 0)) // 4 moved; an old version of 1 changes nothing
	north := op(port.AggEq, col("@base"), val(port.AString, "north"))
	run(t, s, tenant, &port.AggQuery{Table: tab, Event: "placed", Totals: true, Scope: north,
		Aggs: []port.AggFn{agg(port.AggCount, port.AInt, nil, nil), agg(port.AggSum, port.ADecimal, col("amount"), nil)}}, "[2 15.5]")
	// Granted scopes join with ||; denied — no row.
	either := op(port.AggOr, north, op(port.AggIn, col("@base"), &port.AggExpr{Op: port.AggValue, Kind: port.AString, Values: []port.Scalar{"east", "south"}}))
	run(t, s, tenant, &port.AggQuery{Table: tab, Event: "placed", Totals: true, Scope: either,
		Aggs: []port.AggFn{agg(port.AggCount, port.AInt, nil, nil)}}, "[4]")
	run(t, s, tenant, &port.AggQuery{Table: tab, Event: "placed", Totals: true, Scope: val(port.ABool, false),
		Aggs: []port.AggFn{agg(port.AggCount, port.AInt, nil, nil)}}, "[0]")
}

var ordersByDay = port.RollupTable{Name: "OrdersByDay",
	Keys: []port.AnalyticsColumn{{Name: "day", Kind: port.ADate}, {Name: "classCode", Kind: port.AEnum}},
	Measures: []port.RollupMeasureColumn{{Name: "orders", Func: port.AggCount, Kind: port.AInt}, {Name: "amount", Func: port.AggSum, Kind: port.ADecimal},
		{Name: "late", Func: port.AggMax, Kind: port.AInt}, {Name: "buyers", Func: port.AggCountDistinct, Kind: port.AUUID}}}

// analyticsRollups: deltas add up per group — counts and sums added, the
// greatest maximum, distinct values merged, a none key a group of its own
// — and a read re-groups them, filtered by the keys.
func analyticsRollups(t *testing.T, s port.AnalyticsStore) {
	ctx := context.Background()
	tenant, l := anTenant(), analyticsLayout()
	l.Rollups = []port.RollupTable{ordersByDay}
	r := &l.Rollups[0]
	if err := s.EnsureAnalytics(ctx, l, []port.Tenant{tenant}); err != nil {
		t.Fatal(err)
	}
	day := func(s string) time.Time { return ts(s + "T00:00:00Z") }
	buyers := func(ns ...byte) []port.Scalar {
		var out []port.Scalar
		for _, n := range ns {
			out = append(out, uuidOf(n))
		}
		return out
	}
	add := func(pos port.Position, groups ...[]port.Scalar) {
		t.Helper()
		if err := s.AppendAnalytics(ctx, &port.AnalyticsBatch{Applied: map[port.Tenant]port.Position{tenant: pos},
			Rollups: []port.RollupDeltas{{Tenant: tenant, Rollup: r, Groups: groups}}}); err != nil {
			t.Fatal(err)
		}
	}
	add(1, []port.Scalar{day("2026-10-01"), "economy", int64(1), "10.00", int64(0), buyers(1)},
		[]port.Scalar{day("2026-10-02"), "economy", int64(2), "25.50", int64(7), buyers(2, 3)})
	add(2, []port.Scalar{day("2026-10-02"), "economy", int64(1), "4.50", int64(9), buyers(2, 5)},
		[]port.Scalar{day("2026-10-02"), "comfort", int64(1), "30.00", nil, buyers(4)},
		[]port.Scalar{nil, "comfort", int64(1), "1.00", int64(0), buyers(6)})
	read := func(where *port.AggExpr, want string) {
		t.Helper()
		run(t, s, tenant, &port.AggQuery{Table: &l.Tables[0], Rollup: r, Limit: 10, Where: where,
			Keys: []*port.AggExpr{col("classCode")}, KeyKinds: []port.AnalyticsKind{port.AEnum},
			Aggs: []port.AggFn{agg(port.AggSum, port.AInt, col("orders"), nil), agg(port.AggSum, port.ADecimal, col("amount"), nil),
				agg(port.AggMax, port.AInt, col("late"), nil), agg(port.AggCountDistinct, port.AUUID, col("buyers"), nil)},
			Sort: []port.AggSortKey{{Index: 0}},
		}, want)
	}
	read(nil, "[comfort 2 31 0 2][economy 4 40 9 4]")
	read(op(port.AggEq, col("day"), val(port.ADate, day("2026-10-02"))), "[comfort 1 30 none 1][economy 3 30 9 3]")
	run(t, s, tenant, &port.AggQuery{Table: &l.Tables[0], Rollup: r, Totals: true,
		Aggs: []port.AggFn{agg(port.AggSum, port.AInt, col("orders"), nil), agg(port.AggCountDistinct, port.AUUID, col("buyers"), nil),
			agg(port.AggCount, port.AInt, nil, nil)}}, "[6 6 4]")
}
