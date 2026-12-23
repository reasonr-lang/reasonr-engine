package memrows

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// The analytics store in memory (port.AnalyticsStore, compiler plan 0047):
// the same answers the SQL stores give, evaluated in Go — SQL's logic of
// none (a comparison with none is none, a condition of none is false), the
// decimals of numeric(38,18), the groups ordered with none last.

var _ port.AnalyticsStore = (*Store)(nil)

type anTenant struct {
	applied port.Position
	tables  map[string]*anTable
	scopes  map[string]map[any]*anScope // by type, by the id's key
	rollups map[string]*anRollup
}

type anTable struct {
	rows map[[2]int64]*anRow // by position and number
}

type anRow struct {
	pos   port.Position
	seq   int
	event string
	id    port.Scalar
	at    time.Time
	by    string
	vals  map[string]port.Scalar
}

type anScope struct {
	version port.Position
	vals    map[string]port.Scalar // "@" + the field
}

type anRollup struct {
	def      *port.RollupTable
	groups   map[string]*anGroup
	distinct map[string]map[string]map[string]port.Scalar // measure → the keys → the value's key → the value
}

type anGroup struct {
	keys     []port.Scalar
	measures map[string]port.Scalar
}

func (s *Store) anOf(tenant port.Tenant) *anTenant {
	if s.analytics == nil {
		s.analytics = map[port.Tenant]*anTenant{}
	}
	a := s.analytics[tenant]
	if a == nil {
		a = &anTenant{tables: map[string]*anTable{}, scopes: map[string]map[any]*anScope{}, rollups: map[string]*anRollup{}}
		s.analytics[tenant] = a
	}
	return a
}

func (a *anTenant) table(typ string) *anTable {
	t := a.tables[typ]
	if t == nil {
		t = &anTable{rows: map[[2]int64]*anRow{}}
		a.tables[typ] = t
	}
	return t
}

func (a *anTenant) rollup(r *port.RollupTable) *anRollup {
	x := a.rollups[r.Name]
	if x == nil {
		x = &anRollup{groups: map[string]*anGroup{}, distinct: map[string]map[string]map[string]port.Scalar{}}
		a.rollups[r.Name] = x
	}
	x.def = r
	return x
}

// EnsureAnalytics makes the tenants' tables: in memory they are made on
// first use, a column added later is none in the rows written before.
func (s *Store) EnsureAnalytics(_ context.Context, l *port.AnalyticsLayout, tenants []port.Tenant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tn := range tenants {
		a := s.anOf(tn)
		for _, t := range l.Tables {
			a.table(t.Type)
		}
		for i := range l.Rollups {
			a.rollup(&l.Rollups[i])
		}
	}
	return nil
}

// AppendAnalytics writes a batch; a row of a position and number written
// before is left as it is.
func (s *Store) AppendAnalytics(_ context.Context, b *port.AnalyticsBatch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rs := range b.Rows {
		s.anRows(rs)
	}
	for _, sr := range b.Scopes {
		s.anScopes(sr)
	}
	for _, d := range b.Rollups {
		s.anRollupDeltas(d)
	}
	for tn, pos := range b.Applied {
		if a := s.anOf(tn); pos > a.applied {
			a.applied = pos
		}
	}
	return nil
}

func (s *Store) anRows(rs port.AnalyticsRows) {
	t := s.anOf(rs.Tenant).table(rs.Table.Type)
	for _, r := range rs.Rows {
		k := [2]int64{int64(r.Position), int64(r.Seq)}
		if _, ok := t.rows[k]; ok {
			continue
		}
		row := &anRow{pos: r.Position, seq: r.Seq, event: r.Event, id: r.ID, at: r.At.UTC(), by: r.By, vals: map[string]port.Scalar{}}
		for i, c := range rs.Table.Columns {
			if i < len(r.Values) {
				row.vals[c.Name] = r.Values[i]
			}
		}
		t.rows[k] = row
	}
}

func (s *Store) anScopes(sr port.ScopeRows) {
	a := s.anOf(sr.Tenant)
	m := a.scopes[sr.Table.Type]
	if m == nil {
		m = map[any]*anScope{}
		a.scopes[sr.Table.Type] = m
	}
	for _, r := range sr.Rows {
		k := port.ScalarKey(r.ID)
		if cur := m[k]; cur != nil && cur.version > r.Version {
			continue
		}
		sc := &anScope{version: r.Version, vals: map[string]port.Scalar{}}
		for i, c := range sr.Table.Scope {
			if i < len(r.Values) {
				sc.vals["@"+c.Name] = r.Values[i]
			}
		}
		m[k] = sc
	}
}

// anRollupDeltas merges a rollup's deltas: counts and sums added, the
// least and the greatest kept, distinct values joined.
func (s *Store) anRollupDeltas(d port.RollupDeltas) {
	r := s.anOf(d.Tenant).rollup(d.Rollup)
	nk := len(d.Rollup.Keys)
	for _, g := range d.Groups {
		key := groupKey(g[:nk])
		cur := r.groups[key]
		if cur == nil {
			cur = &anGroup{keys: append([]port.Scalar(nil), g[:nk]...), measures: map[string]port.Scalar{}}
			r.groups[key] = cur
		}
		for i, m := range d.Rollup.Measures {
			v := g[nk+i]
			switch m.Func {
			case port.AggCountDistinct:
				vals, _ := v.([]port.Scalar)
				dm := r.distinct[m.Name]
				if dm == nil {
					dm = map[string]map[string]port.Scalar{}
					r.distinct[m.Name] = dm
				}
				set := dm[key]
				if set == nil {
					set = map[string]port.Scalar{}
					dm[key] = set
				}
				for _, x := range vals {
					set[groupKey([]port.Scalar{x})] = x
				}
			case port.AggCount, port.AggSum:
				kind := m.Kind
				if m.Func == port.AggCount {
					kind = port.AInt
				}
				cur.measures[m.Name] = addValues(kind, coalesceZero(kind, cur.measures[m.Name]), coalesceZero(kind, v))
			case port.AggMin:
				if v != nil && (cur.measures[m.Name] == nil || compareAn(v, cur.measures[m.Name]) < 0) {
					cur.measures[m.Name] = v
				}
			case port.AggMax:
				if v != nil && (cur.measures[m.Name] == nil || compareAn(v, cur.measures[m.Name]) > 0) {
					cur.measures[m.Name] = v
				}
			}
		}
	}
}

// AnalyticsApplied is the last position a tenant's rows were written up to.
func (s *Store) AnalyticsApplied(_ context.Context, tenant port.Tenant) (port.Position, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.anOf(tenant).applied, nil
}

// ReplaceAnalytics writes a tenant's rows of the layout anew.
func (s *Store) ReplaceAnalytics(_ context.Context, tenant port.Tenant, l *port.AnalyticsLayout, rows []port.AnalyticsRows,
	scopes []port.ScopeRows, rollups []port.RollupDeltas, upto port.Position) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.anOf(tenant)
	for _, t := range l.Tables {
		delete(a.tables, t.Type)
		delete(a.scopes, t.Type)
		a.table(t.Type)
	}
	for i := range l.Rollups {
		delete(a.rollups, l.Rollups[i].Name)
		a.rollup(&l.Rollups[i])
	}
	for _, rs := range rows {
		s.anRows(rs)
	}
	for _, sr := range scopes {
		s.anScopes(sr)
	}
	for _, d := range rollups {
		s.anRollupDeltas(d)
	}
	a.applied = upto
	return nil
}

// Aggregate runs an aggregate search.
func (s *Store) Aggregate(_ context.Context, tenant port.Tenant, q *port.AggQuery) (*port.AggResult, error) {
	s.mu.Lock()
	groups, err := s.aggregate(tenant, q)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if q.Totals {
		return &port.AggResult{Groups: groups}, nil
	}
	offset := 0
	if q.Page && q.Cursor != "" {
		n, err := strconv.Atoi(strings.TrimPrefix(q.Cursor, "o:"))
		if err != nil || n < 0 {
			return nil, errors.New("analytics: an invalid cursor")
		}
		offset = n
	}
	res := &port.AggResult{}
	switch {
	case q.Page:
		groups = groups[min(offset, len(groups)):]
		if len(groups) > q.Size {
			groups = groups[:q.Size]
			res.Next = "o:" + strconv.Itoa(offset+q.Size)
		}
	case q.Limit > 0:
		groups = groups[:min(q.Limit, len(groups))]
	case q.Stream:
	default:
		groups = groups[:min(101, len(groups))] // more than 100 groups is the engine's error
	}
	res.Groups = groups
	return res, nil
}

// AggregateStream gives every group of the search to fn.
func (s *Store) AggregateStream(ctx context.Context, tenant port.Tenant, q *port.AggQuery, fn func(group []port.Scalar) error) error {
	s.mu.Lock()
	groups, err := s.aggregate(tenant, q)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	for _, g := range groups {
		if err := fn(g); err != nil {
			return err
		}
	}
	return nil
}

// row is what an expression reads: an event's row, a rollup's group, or
// a group's keys and aggregates.
type env struct {
	q     *port.AggQuery
	row   *anRow
	scope *anScope
	rg    *anGroup
	keys  []port.Scalar
	aggs  []port.Scalar
}

func (s *Store) aggregate(tenant port.Tenant, q *port.AggQuery) ([][]port.Scalar, error) {
	a := s.anOf(tenant)
	var envs []*env
	if q.Rollup != nil {
		r := a.rollup(q.Rollup)
		for _, k := range sortedKeys(r.groups) {
			envs = append(envs, &env{q: q, rg: r.groups[k]})
		}
	} else {
		t := a.table(q.Table.Type)
		var keys [][2]int64
		for k := range t.rows {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(x, y [2]int64) int { return cmp.Or(cmp.Compare(x[0], y[0]), cmp.Compare(x[1], y[1])) })
		for _, k := range keys {
			r := t.rows[k]
			if q.Event != "" && r.event != q.Event {
				continue
			}
			e := &env{q: q, row: r}
			if q.Scope != nil {
				sc := a.scopes[q.Table.Type][port.ScalarKey(r.id)]
				if sc == nil {
					continue // the join: a row without its entity's scope fields is no one's
				}
				e.scope = sc
				ok, err := truth(e, q.Scope)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
			}
			envs = append(envs, e)
		}
	}
	// The rows the condition keeps, grouped by the keys.
	type group struct {
		keys []port.Scalar
		rows []*env
	}
	var order []string
	byKey := map[string]*group{}
	for _, e := range envs {
		if q.Where != nil {
			ok, err := truth(e, q.Where)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		keys := make([]port.Scalar, len(q.Keys))
		for i, k := range q.Keys {
			v, err := eval(e, k)
			if err != nil {
				return nil, err
			}
			keys[i] = v
		}
		gk := groupKey(keys)
		if q.Totals {
			gk = ""
		}
		g := byKey[gk]
		if g == nil {
			g = &group{keys: keys}
			byKey[gk] = g
			order = append(order, gk)
		}
		g.rows = append(g.rows, e)
	}
	if len(order) == 0 && (q.Totals || len(q.Keys) == 0) {
		byKey[""] = &group{keys: make([]port.Scalar, len(q.Keys))}
		order = append(order, "")
	}
	var out [][]port.Scalar
	for _, gk := range order {
		g := byKey[gk]
		aggs := make([]port.Scalar, len(q.Aggs))
		for i, f := range q.Aggs {
			v, err := s.aggValue(a, q, f, g.keys, g.rows)
			if err != nil {
				return nil, err
			}
			aggs[i] = v
		}
		if q.Having != nil && !q.Totals {
			ok, err := truth(&env{q: q, keys: g.keys, aggs: aggs}, q.Having)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		res := make([]port.Scalar, 0, len(g.keys)+len(aggs))
		for i, k := range g.keys {
			kind := port.AString
			if i < len(q.KeyKinds) {
				kind = q.KeyKinds[i]
			}
			res = append(res, outValue(kind, k))
		}
		for i, v := range aggs {
			res = append(res, outValue(aggKind(q.Aggs[i]), v))
		}
		out = append(out, res)
	}
	if q.Totals {
		return out, nil
	}
	nk := len(q.Keys)
	slices.SortStableFunc(out, func(x, y []port.Scalar) int {
		for _, k := range q.Sort {
			i := k.Index
			if k.Agg {
				i += nk
			}
			if c := orderNones(x[i], y[i], k.Desc); c != 0 {
				return c
			}
		}
		for i := range nk {
			if c := orderNones(x[i], y[i], false); c != 0 {
				return c
			}
		}
		return 0
	})
	return out, nil
}

// orderNones orders two values as SQL's "asc nulls last" and "desc nulls first".
func orderNones(a, b port.Scalar, desc bool) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		if desc {
			return -1
		}
		return 1
	case b == nil:
		if desc {
			return 1
		}
		return -1
	}
	c := compareAn(a, b)
	if desc {
		return -c
	}
	return c
}

// aggValue computes an aggregate over a group's rows.
func (s *Store) aggValue(a *anTenant, q *port.AggQuery, f port.AggFn, keys []port.Scalar, rows []*env) (port.Scalar, error) {
	if q.Rollup != nil && f.Func == port.AggCountDistinct {
		if f.Arg == nil || f.Arg.Op != port.AggColumn {
			return nil, errors.New("analytics: a rollup's distinct count reads its measure")
		}
		r := a.rollup(q.Rollup)
		seen := map[string]bool{}
		for _, e := range rows {
			for vk := range r.distinct[f.Arg.Column][groupKey(e.rg.keys)] {
				seen[vk] = true
			}
		}
		return int64(len(seen)), nil
	}
	var vals []port.Scalar
	count := int64(0)
	for _, e := range rows {
		if f.If != nil {
			ok, err := truth(e, f.If)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		count++
		if f.Arg == nil {
			continue
		}
		v, err := eval(e, f.Arg)
		if err != nil {
			return nil, err
		}
		if v != nil {
			vals = append(vals, v)
		}
	}
	switch f.Func {
	case port.AggCount:
		return count, nil
	case port.AggSum:
		total := coalesceZero(f.Kind, nil)
		for _, v := range vals {
			total = addValues(f.Kind, total, v)
		}
		return total, nil
	case port.AggAvg:
		if len(vals) == 0 {
			return nil, nil
		}
		sum := new(big.Rat)
		for _, v := range vals {
			sum.Add(sum, ratOf(v))
		}
		avg := sum.Quo(sum, new(big.Rat).SetInt64(int64(len(vals))))
		switch f.Kind {
		case port.ADecimal:
			return avg.FloatString(18), nil
		case port.ADuration:
			n := new(big.Int).Quo(avg.Num(), avg.Denom())
			return n.Int64(), nil
		}
		x, _ := avg.Float64()
		return x, nil
	case port.AggMin, port.AggMax:
		var best port.Scalar
		for _, v := range vals {
			c := 0
			if best != nil {
				c = compareAn(v, best)
			}
			if best == nil || f.Func == port.AggMin && c < 0 || f.Func == port.AggMax && c > 0 {
				best = v
			}
		}
		return best, nil
	case port.AggCountDistinct:
		seen := map[string]bool{}
		for _, v := range vals {
			seen[groupKey([]port.Scalar{v})] = true
		}
		return int64(len(seen)), nil
	case port.AggQuantile:
		if len(vals) == 0 {
			return nil, nil
		}
		slices.SortFunc(vals, compareAn)
		i := int(math.Ceil(f.Q*float64(len(vals)))) - 1
		return vals[max(0, min(i, len(vals)-1))], nil
	}
	return nil, fmt.Errorf("analytics: aggregate %d", f.Func)
}

// aggKind is the kind of an aggregate's result.
func aggKind(f port.AggFn) port.AnalyticsKind {
	switch f.Func {
	case port.AggCount, port.AggCountDistinct:
		return port.AInt
	case port.AggAvg:
		if f.Kind == port.ADecimal || f.Kind == port.ADuration {
			return f.Kind
		}
		return port.AFloat
	}
	return f.Kind
}

// truth is a condition's value: none is false.
func truth(e *env, x *port.AggExpr) (bool, error) {
	v, err := eval(e, x)
	b, _ := v.(bool)
	return b, err
}

func eval(e *env, x *port.AggExpr) (port.Scalar, error) {
	switch x.Op {
	case port.AggColumn:
		return e.column(x.Column)
	case port.AggValue:
		if x.Values != nil {
			return x.Values, nil
		}
		return x.Value, nil
	case port.AggKey:
		if x.Index < len(e.keys) {
			return e.keys[x.Index], nil
		}
		return nil, fmt.Errorf("analytics: no key %d", x.Index)
	case port.AggAgg:
		if x.Index < len(e.aggs) {
			return e.aggs[x.Index], nil
		}
		return nil, fmt.Errorf("analytics: no aggregate %d", x.Index)
	}
	args := make([]port.Scalar, len(x.Args))
	for i, a := range x.Args {
		v, err := eval(e, a)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	arg := func(i int) port.Scalar {
		if i < len(args) {
			return args[i]
		}
		return nil
	}
	switch x.Op {
	case port.AggNot:
		if b, ok := arg(0).(bool); ok {
			return !b, nil
		}
		return nil, nil
	case port.AggNeg:
		return negate(arg(0)), nil
	case port.AggIsNone:
		return arg(0) == nil, nil
	case port.AggString:
		return stringOf(arg(0)), nil
	case port.AggCoalesce:
		if arg(0) != nil {
			return arg(0), nil
		}
		return arg(1), nil
	case port.AggIn:
		if arg(0) == nil {
			return nil, nil
		}
		list, _ := arg(1).([]port.Scalar)
		for _, v := range list {
			if v != nil && compareAn(arg(0), v) == 0 {
				return true, nil
			}
		}
		return false, nil
	case port.AggAnd, port.AggOr:
		a, aok := arg(0).(bool)
		b, bok := arg(1).(bool)
		if x.Op == port.AggAnd {
			switch {
			case aok && !a, bok && !b:
				return false, nil
			case aok && bok:
				return true, nil
			}
			return nil, nil
		}
		switch {
		case aok && a, bok && b:
			return true, nil
		case aok && bok:
			return false, nil
		}
		return nil, nil
	case port.AggEq, port.AggNe, port.AggLt, port.AggLe, port.AggGt, port.AggGe:
		if arg(0) == nil || arg(1) == nil {
			return nil, nil
		}
		c := compareAn(arg(0), arg(1))
		switch x.Op {
		case port.AggEq:
			return c == 0, nil
		case port.AggNe:
			return c != 0, nil
		case port.AggLt:
			return c < 0, nil
		case port.AggLe:
			return c <= 0, nil
		case port.AggGt:
			return c > 0, nil
		}
		return c >= 0, nil
	case port.AggAdd, port.AggSub, port.AggMul, port.AggDiv:
		return arith(x.Op, arg(0), arg(1)), nil
	case port.AggDateIn, port.AggHourIn, port.AggWeekIn, port.AggMonthIn:
		t, ok := arg(0).(time.Time)
		zone, _ := arg(1).(string)
		if !ok || zone == "" {
			return nil, nil
		}
		loc, err := time.LoadLocation(zone)
		if err != nil {
			return nil, fmt.Errorf("analytics: zone %q: %w", zone, err)
		}
		l := t.In(loc)
		day := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
		switch x.Op {
		case port.AggHourIn:
			return int64(l.Hour()), nil
		case port.AggWeekIn:
			return day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7)), nil
		case port.AggMonthIn:
			return time.Date(l.Year(), l.Month(), 1, 0, 0, 0, 0, time.UTC), nil
		}
		return day, nil
	}
	return nil, fmt.Errorf("analytics: operation %d", x.Op)
}

func (e *env) column(name string) (port.Scalar, error) {
	q := e.q
	if e.rg != nil {
		r := q.Rollup
		for i, k := range r.Keys {
			if k.Name == name {
				return e.rg.keys[i], nil
			}
		}
		for _, m := range r.Measures {
			if m.Name == name {
				return e.rg.measures[name], nil
			}
		}
		return nil, fmt.Errorf("analytics: rollup %s has no column %s", r.Name, name)
	}
	if e.row == nil {
		return nil, fmt.Errorf("analytics: column %s outside a row", name)
	}
	switch name {
	case "id":
		return e.row.id, nil
	case "event":
		return e.row.event, nil
	case "committedAt":
		return e.row.at, nil
	case "committedBy":
		if e.row.by == "" {
			return nil, nil
		}
		return e.row.by, nil
	}
	if strings.HasPrefix(name, "@") {
		if q.Table.ScopeColumn(name[1:]) == nil {
			return nil, fmt.Errorf("analytics: no scope field %s", name[1:])
		}
		if e.scope == nil {
			return nil, nil
		}
		return e.scope.vals[name], nil
	}
	return e.row.vals[name], nil // none when no event of the type has the field
}

// ---------------------------------------------------------------------------
// Values

// ratOf is a number as an exact fraction: an int, a duration, a float, a
// decimal's digits.
func ratOf(v port.Scalar) *big.Rat {
	switch x := v.(type) {
	case int64:
		return new(big.Rat).SetInt64(x)
	case float64:
		r, _ := new(big.Rat).SetString(strconv.FormatFloat(x, 'g', -1, 64))
		if r == nil {
			return new(big.Rat)
		}
		return r
	case string:
		r, ok := new(big.Rat).SetString(x)
		if ok {
			return r
		}
	}
	return new(big.Rat)
}

func coalesceZero(k port.AnalyticsKind, v port.Scalar) port.Scalar {
	if v != nil {
		return v
	}
	switch k {
	case port.AFloat:
		return float64(0)
	case port.ADecimal:
		return "0"
	}
	return int64(0)
}

// addValues adds two values of kind k.
func addValues(k port.AnalyticsKind, a, b port.Scalar) port.Scalar {
	switch k {
	case port.AFloat:
		x, _ := ratOf(a).Float64()
		y, _ := ratOf(b).Float64()
		return x + y
	case port.ADecimal:
		return new(big.Rat).Add(ratOf(a), ratOf(b)).FloatString(18)
	}
	x, _ := a.(int64)
	y, _ := b.(int64)
	return x + y
}

// arith is an arithmetic operation of SQL: none with none, a division by
// zero none, an int's division whole.
func arith(op port.AggOp, a, b port.Scalar) port.Scalar {
	if a == nil || b == nil {
		return nil
	}
	if t, ok := a.(time.Time); ok {
		if d, ok := b.(int64); ok {
			switch op {
			case port.AggAdd:
				return t.Add(time.Duration(d))
			case port.AggSub:
				return t.Add(-time.Duration(d))
			}
		}
		if u, ok := b.(time.Time); ok && op == port.AggSub {
			return int64(t.Sub(u))
		}
		return nil
	}
	xi, aInt := a.(int64)
	yi, bInt := b.(int64)
	if aInt && bInt {
		switch op {
		case port.AggAdd:
			return xi + yi
		case port.AggSub:
			return xi - yi
		case port.AggMul:
			return xi * yi
		}
		if yi == 0 {
			return nil
		}
		return xi / yi
	}
	_, aFloat := a.(float64)
	_, bFloat := b.(float64)
	x, y := ratOf(a), ratOf(b)
	var r *big.Rat
	switch op {
	case port.AggAdd:
		r = new(big.Rat).Add(x, y)
	case port.AggSub:
		r = new(big.Rat).Sub(x, y)
	case port.AggMul:
		r = new(big.Rat).Mul(x, y)
	default:
		if y.Sign() == 0 {
			return nil
		}
		r = new(big.Rat).Quo(x, y)
	}
	if aFloat || bFloat {
		f, _ := r.Float64()
		return f
	}
	return r.FloatString(18)
}

func negate(v port.Scalar) port.Scalar {
	switch x := v.(type) {
	case int64:
		return -x
	case float64:
		return -x
	case string:
		return new(big.Rat).Neg(ratOf(x)).FloatString(18)
	}
	return nil
}

func stringOf(v port.Scalar) port.Scalar {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case [16]byte:
		return fmt.Sprintf("%x-%x-%x-%x-%x", x[0:4], x[4:6], x[6:8], x[8:10], x[10:16])
	}
	return fmt.Sprint(v)
}

// compareAn orders two values of one kind.
func compareAn(a, b port.Scalar) int {
	switch x := a.(type) {
	case int64:
		if y, ok := b.(int64); ok {
			return cmp.Compare(x, y)
		}
	case float64:
		if y, ok := b.(float64); ok {
			return cmp.Compare(x, y)
		}
	case bool:
		if y, ok := b.(bool); ok {
			return cmp.Compare(boolInt(x), boolInt(y))
		}
	case time.Time:
		if y, ok := b.(time.Time); ok {
			return x.Compare(y)
		}
	case [16]byte:
		if y, ok := b.([16]byte); ok {
			return strings.Compare(string(x[:]), string(y[:]))
		}
	case string:
		y, _ := b.(string)
		p, ok1 := new(big.Rat).SetString(x)
		q, ok2 := new(big.Rat).SetString(y)
		if ok1 && ok2 && looksNumeric(x) && looksNumeric(y) {
			return p.Cmp(q)
		}
		return strings.Compare(x, y)
	}
	return ratOf(a).Cmp(ratOf(b))
}

func looksNumeric(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if !(r >= '0' && r <= '9' || r == '.' || r == '-' && i == 0) {
			return false
		}
	}
	return true
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// outValue is a value as the SQL stores give it back: a decimal with 18
// places, a time in UTC.
func outValue(k port.AnalyticsKind, v port.Scalar) port.Scalar {
	switch x := v.(type) {
	case nil:
		return nil
	case time.Time:
		return x.UTC()
	case string:
		if k == port.ADecimal {
			return ratOf(x).FloatString(18)
		}
	case int64:
		switch k {
		case port.ADecimal:
			return strconv.FormatInt(x, 10)
		case port.AFloat:
			return float64(x)
		}
	case float64:
		switch k {
		case port.AInt, port.ADuration, port.ATime:
			return int64(x)
		}
	}
	return v
}

// groupKey is a tuple of values as a map key.
func groupKey(vals []port.Scalar) string {
	var b strings.Builder
	for _, v := range vals {
		switch x := v.(type) {
		case time.Time:
			fmt.Fprintf(&b, "t:%d\x00", x.UnixNano())
		case string:
			if looksNumeric(x) {
				fmt.Fprintf(&b, "n:%s\x00", ratOf(x).RatString())
			} else {
				fmt.Fprintf(&b, "s:%s\x00", x)
			}
		default:
			fmt.Fprintf(&b, "%T:%v\x00", v, v)
		}
	}
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
