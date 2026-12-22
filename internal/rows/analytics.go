package rows

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The analytics of a store of another repository (compiler plan 0047):
// the rows of the units' events become scalars of the layout's columns,
// an aggregate search becomes a port.AggQuery, and the groups come back
// as the model's values by the template's types.

// analyticsLayout is a model's analytics layout: a table per entity type
// with events, a column per non-sensitive field of its events (a value
// object's fields each a column of their own).
type analyticsLayout struct {
	layout port.AnalyticsLayout
	byType map[reasonr.TypeRef]*port.AnalyticsTable
	// cols are, by type and event, the column of each parameter's path.
	cols map[reasonr.TypeRef][][]paramColumn
	// scope are, by type, the field paths of its Scope columns.
	scope map[reasonr.TypeRef][]reasonr.FieldPath
	// rollups are the layout's rollups by name.
	rollups map[string]*port.RollupTable
}

// paramColumn is the column a parameter's path fills.
type paramColumn struct {
	path   []int // the parameter's number, then a value object's fields
	column int
}

func newAnalyticsLayout(name string, s *reasonr.Schema) *analyticsLayout {
	l := &analyticsLayout{layout: port.AnalyticsLayout{Model: name}, byType: map[reasonr.TypeRef]*port.AnalyticsTable{},
		cols: map[reasonr.TypeRef][][]paramColumn{}, scope: map[reasonr.TypeRef][]reasonr.FieldPath{}}
	for i := range s.Types {
		ti := &s.Types[i]
		if ti.Kind != reasonr.TypeEntity && ti.Kind != reasonr.TypeActor || ti.Virtual {
			continue
		}
		idKind, ok := idAnalyticsKind(s, ti)
		if !ok {
			continue
		}
		t := port.AnalyticsTable{Type: ti.Name, ID: idKind}
		index := map[string]int{}
		events := make([][]paramColumn, len(ti.Methods))
		has := false
		for m := range ti.Methods {
			mi := &ti.Methods[m]
			if mi.Kind != reasonr.MethodEvent {
				continue
			}
			has = true
			for p := range mi.Params {
				pi := &mi.Params[p]
				if pi.Personal != nil {
					continue // sensitive data never enters the rows
				}
				flatten(s, pi.Name, pi.Type, []int{p}, func(name string, path []int, k port.AnalyticsKind, list bool) {
					c, ok := index[name]
					if !ok {
						c = len(t.Columns)
						index[name] = c
						t.Columns = append(t.Columns, port.AnalyticsColumn{Name: name, Kind: k, List: list})
					} else if t.Columns[c].Kind != k || t.Columns[c].List != list {
						return // two events give the name two kinds: the compiler refuses to read it
					}
					events[m] = append(events[m], paramColumn{path: append([]int(nil), path...), column: c})
				})
			}
		}
		if !has {
			continue
		}
		// The current fields the type's scopes read (a sensitive one is not
		// kept: a scoped search over it is refused).
		seen := map[string]bool{}
		for i := range s.Scopes {
			sc := &s.Scopes[i]
			if sc.Type != ti.Ref {
				continue
			}
			for _, c := range sc.Conds {
				name, ft, ok := fieldPathOf(s, ti, c.Field)
				if !ok || seen[name] {
					continue
				}
				k, ok := scalarKind(s, ft)
				if !ok {
					continue
				}
				seen[name] = true
				t.Scope = append(t.Scope, port.AnalyticsColumn{Name: name, Kind: k})
				l.scope[ti.Ref] = append(l.scope[ti.Ref], c.Field)
			}
		}
		l.layout.Tables = append(l.layout.Tables, t)
		l.cols[ti.Ref] = events
	}
	for i := range l.layout.Tables {
		t := &l.layout.Tables[i]
		l.byType[s.Lookup(t.Type).Ref] = t
	}
	for _, r := range s.Rollups {
		rt := port.RollupTable{Name: r.Name}
		for i, k := range r.Keys {
			kk, _ := scalarKind(s, r.KeyTypes[i])
			rt.Keys = append(rt.Keys, port.AnalyticsColumn{Name: k, Kind: kk})
		}
		for _, m := range r.Measures {
			fn, _ := reasonr.AggFuncByName(m.Func)
			mc := port.RollupMeasureColumn{Name: m.Name, Func: port.AggFunc(fn)}
			switch m.Func {
			case "count":
				mc.Kind = port.AInt
			case "countDistinct":
				mc.Kind, _ = scalarKind(s, reasonr.Type{Kind: m.Kind})
			default:
				mc.Kind, _ = scalarKind(s, m.Result)
			}
			rt.Measures = append(rt.Measures, mc)
		}
		l.layout.Rollups = append(l.layout.Rollups, rt)
	}
	l.rollups = map[string]*port.RollupTable{}
	for i := range l.layout.Rollups {
		l.rollups[l.layout.Rollups[i].Name] = &l.layout.Rollups[i]
	}
	return l
}

// fieldPathOf is a field path's name (route.from) and type; not ok for a
// sensitive field.
func fieldPathOf(s *reasonr.Schema, ti *reasonr.TypeInfo, path reasonr.FieldPath) (string, reasonr.Type, bool) {
	var names []string
	var t reasonr.Type
	owner := ti
	for _, f := range path {
		if owner == nil || int(f) >= len(owner.Fields) {
			return "", t, false
		}
		fi := &owner.Fields[f]
		if fi.Personal != nil {
			return "", t, false
		}
		names, t = append(names, fi.Name), fi.Type
		owner = s.Type(fi.Type.Ref)
	}
	return strings.Join(names, "."), t, len(names) > 0
}

// flatten calls fn for each column of a field: a scalar's own, a value
// object's fields' (price.amount), a list or set of scalars as an array.
// Maps, files, bytes and lists of value objects have no column.
func flatten(s *reasonr.Schema, name string, t reasonr.Type, path []int, fn func(name string, path []int, k port.AnalyticsKind, list bool)) {
	switch t.Kind {
	case reasonr.KindRecord:
		vt := s.Type(t.Ref)
		if vt == nil || vt.Kind != reasonr.TypeValue {
			return
		}
		for i := range vt.Fields {
			f := &vt.Fields[i]
			if f.Personal != nil {
				continue
			}
			flatten(s, name+"."+f.Name, f.Type, append(path, i), fn)
		}
		return
	case reasonr.KindList, reasonr.KindSet:
		if t.Elem == nil {
			return
		}
		if k, ok := scalarKind(s, *t.Elem); ok {
			fn(name, path, k, true)
		}
		return
	}
	if k, ok := scalarKind(s, t); ok {
		fn(name, path, k, false)
	}
}

// scalarKind is the analytics kind of a scalar type.
func scalarKind(s *reasonr.Schema, t reasonr.Type) (port.AnalyticsKind, bool) {
	switch t.Kind {
	case reasonr.KindInt, reasonr.KindBigint:
		return port.AInt, true
	case reasonr.KindFloat:
		return port.AFloat, true
	case reasonr.KindDecimal:
		return port.ADecimal, true
	case reasonr.KindString:
		return port.AString, true
	case reasonr.KindBool:
		return port.ABool, true
	case reasonr.KindUUID:
		return port.AUUID, true
	case reasonr.KindDate:
		return port.ADate, true
	case reasonr.KindTimestamp:
		return port.ATimestamp, true
	case reasonr.KindDuration:
		return port.ADuration, true
	case reasonr.KindTime:
		return port.ATime, true
	case reasonr.KindEnum:
		return port.AEnum, true
	case reasonr.KindID:
		if ti := s.Type(t.Ref); ti != nil {
			return idAnalyticsKind(s, ti)
		}
	}
	return 0, false
}

// idAnalyticsKind is the kind of a type's identifiers: a uuid, a sequence
// number or a given string.
func idAnalyticsKind(s *reasonr.Schema, ti *reasonr.TypeInfo) (port.AnalyticsKind, bool) {
	switch ti.ID {
	case reasonr.IDUUID:
		return port.AUUID, true
	case reasonr.IDSequence:
		return port.AInt, true
	case reasonr.IDGiven:
		// A given key: a string, or a composite key (a value) kept as its
		// JSON text, the form it has in an API's path.
		return port.AString, true
	case reasonr.IDDerived:
		if base := s.Type(ti.IDType); base != nil && base.Ref != ti.Ref {
			return idAnalyticsKind(s, base)
		}
	}
	return 0, false
}

// analyticsState is the store's analytics: the layouts of the models,
// ensured once per tenant and model.
type analyticsState struct {
	mu      sync.Mutex
	layouts map[*reasonr.Schema]*analyticsLayout
	ensured map[ensureKey]bool
	// specs are the rollups' templates by schema, their values in arenas
	// of their own (arenas).
	specs  map[*reasonr.Schema][]reasonr.RollupSpec
	arenas map[*reasonr.Schema]*reasonr.Arena
}

// static is the arena a schema's rollups' templates live in.
func (s *analyticsState) static(sc *reasonr.Schema) *reasonr.Arena {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.arenas == nil {
		s.arenas = map[*reasonr.Schema]*reasonr.Arena{}
	}
	a := s.arenas[sc]
	if a == nil {
		a = reasonr.NewArena()
		s.arenas[sc] = a
	}
	return a
}

type ensureKey struct {
	tenant port.Tenant
	schema *reasonr.Schema
	table  string // a type's table, "rollups", or "" — the tenant's own
}

// Analytics is the analytics of a store of another repository: the
// conversions between the model's values and the store's scalars over a
// port.AnalyticsStore — a store of rows that keeps them too, or one that
// keeps only them (ClickHouse).
type Analytics struct {
	db      port.AnalyticsStore
	catalog kind.Catalog
	an      analyticsState
	// reader gives the entities' current fields their scopes read (the
	// main store); nil — none kept, and a scoped search sees no row.
	reader kind.Reader
}

// UseReader sets the store of the entities whose current fields the
// scopes read.
func (x *Analytics) UseReader(r kind.Reader) { x.reader = r }

// NewAnalytics returns the analytics over an analytics store.
func NewAnalytics(db port.AnalyticsStore, catalog kind.Catalog) *Analytics {
	return &Analytics{db: db, catalog: catalog}
}

// Unwrap returns the analytics store.
func (x *Analytics) Unwrap() any { return x.db }

// Close closes the analytics store.
func (x *Analytics) Close() error {
	if c, ok := x.db.(interface{ Close() error }); ok {
		return c.Close()
	}
	return nil
}

func (x *Analytics) analyticsDB() (port.AnalyticsStore, error) { return x.db, nil }

// DropTenant drops a tenant's analytics (an ephemeral test tenant).
func (x *Analytics) DropTenant(ctx context.Context, tenant port.Tenant) error {
	if d, ok := x.db.(interface {
		DropTenant(ctx context.Context, tenant port.Tenant) error
	}); ok {
		return d.DropTenant(ctx, tenant)
	}
	return nil
}

// analytics is a row store's own analytics, when its store keeps them.
func (s *Store) analytics() (*Analytics, error) {
	db, ok := s.db.(port.AnalyticsStore)
	if !ok {
		return nil, errNoPort("analytics")
	}
	s.anOnce.Do(func() {
		s.anX = NewAnalytics(db, s.catalog)
		s.anX.UseReader(s)
	})
	return s.anX, nil
}

// OwnAnalytics is the store's analytics when its store keeps them; nil —
// it does not (memory.OwnAnalytics: the acceptance tests read them).
func (s *Store) OwnAnalytics() kind.Analytics {
	if x, err := s.analytics(); err == nil {
		return x
	}
	return nil
}

// UseReader sets the store of the entities whose scope fields the
// analytics keep: the main store, when this one is not.
func (s *Store) UseReader(r kind.Reader) {
	if x, err := s.analytics(); err == nil {
		x.UseReader(r)
	}
}

// AppendRows writes the rows of the units' events (kind.Analytics).
func (s *Store) AppendRows(ctx context.Context, units []kind.CommittedUnit) error {
	x, err := s.analytics()
	if err != nil {
		return err
	}
	return x.AppendRows(ctx, units)
}

// Aggregate runs an aggregate search on the store (kind.Analytics).
func (s *Store) Aggregate(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, spec *reasonr.AggSpec) (reasonr.AggRows, error) {
	x, err := s.analytics()
	if err != nil {
		return reasonr.AggRows{}, err
	}
	return x.Aggregate(ctx, tenant, a, spec)
}

// ReplaceRows takes a tenant's rows anew (kind.AnalyticsRebuilder).
func (s *Store) ReplaceRows(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, events []kind.AnalyticsEvent, upto port.Position) error {
	x, err := s.analytics()
	if err != nil {
		return err
	}
	return x.ReplaceRows(ctx, tenant, a, events, upto)
}

// analyticsOf is a tenant's analytics layout, all its tables ensured: a
// rebuild's and a check's.
func (x *Analytics) analyticsOf(ctx context.Context, db port.AnalyticsStore, tenant port.Tenant) (*reasonr.Schema, *analyticsLayout, error) {
	sc, l, err := x.layoutOf(tenant)
	if err != nil {
		return nil, nil, err
	}
	names := make([]string, len(l.layout.Tables))
	for i, t := range l.layout.Tables {
		names[i] = t.Type
	}
	return sc, l, x.ensure(ctx, db, tenant, sc, l, names, true)
}

// layoutOf is a tenant's analytics layout; no table is ensured.
func (x *Analytics) layoutOf(tenant port.Tenant) (*reasonr.Schema, *analyticsLayout, error) {
	sc, err := x.catalog.Schema(tenant)
	if err != nil {
		return nil, nil, err
	}
	x.an.mu.Lock()
	defer x.an.mu.Unlock()
	if x.an.layouts == nil {
		x.an.layouts, x.an.ensured = map[*reasonr.Schema]*analyticsLayout{}, map[ensureKey]bool{}
	}
	l := x.an.layouts[sc]
	if l == nil {
		l = newAnalyticsLayout(schemaName(nil, sc), sc)
		x.an.layouts[sc] = l
	}
	return sc, l, nil
}

// ensure creates a tenant's tables of the types named and, with rollups,
// the rollups' tables, once per process: a new tenant's first rows create
// the tables of the types they are of, not of every type of the model.
func (x *Analytics) ensure(ctx context.Context, db port.AnalyticsStore, tenant port.Tenant, sc *reasonr.Schema, l *analyticsLayout, types []string, rollups bool) error {
	// A store of one wide table takes a tenant's every column at once: a
	// change of its table per type would cost more than the columns.
	if w, ok := db.(interface{ EnsureWhole() bool }); ok && w.EnsureWhole() {
		types = make([]string, len(l.layout.Tables))
		for i, t := range l.layout.Tables {
			types[i] = t.Type
		}
		rollups = true
	}
	sub := port.AnalyticsLayout{Model: l.layout.Model}
	var keys []ensureKey
	x.an.mu.Lock()
	base := ensureKey{tenant: tenant, schema: sc}
	if !x.an.ensured[base] {
		keys = append(keys, base) // the tenant's schema and its applied position
	}
	for _, name := range types {
		k := ensureKey{tenant: tenant, schema: sc, table: name}
		if x.an.ensured[k] {
			continue
		}
		for i := range l.layout.Tables {
			if l.layout.Tables[i].Type == name {
				sub.Tables = append(sub.Tables, l.layout.Tables[i])
				keys = append(keys, k)
			}
		}
	}
	if rollups {
		k := ensureKey{tenant: tenant, schema: sc, table: "rollups"}
		if !x.an.ensured[k] && len(l.layout.Rollups) > 0 {
			sub.Rollups = l.layout.Rollups
			keys = append(keys, k)
		}
	}
	x.an.mu.Unlock()
	if len(keys) == 0 {
		return nil
	}
	if err := db.EnsureAnalytics(ctx, &sub, []port.Tenant{tenant}); err != nil {
		return err
	}
	x.an.mu.Lock()
	for _, k := range keys {
		x.an.ensured[k] = true
	}
	x.an.mu.Unlock()
	return nil
}

// schemaName is a model's name for its layout: base or its extension.
func schemaName(_ any, sc *reasonr.Schema) string {
	if sc.Extension != "" {
		return sc.Extension
	}
	return "base"
}

// AppendRows writes the rows of the units' events (kind.Analytics).
func (x *Analytics) AppendRows(ctx context.Context, units []kind.CommittedUnit) error {
	db, err := x.analyticsDB()
	if err != nil {
		return err
	}
	b := &port.AnalyticsBatch{Applied: map[port.Tenant]port.Position{}}
	type key struct {
		tenant port.Tenant
		table  *port.AnalyticsTable
	}
	groups := map[key]*port.AnalyticsRows{}
	var order []key
	scopes := map[key]*port.ScopeRows{}
	var scopeOrder []key
	// dropped are the tenants deleted while the batch is written (a test's
	// tenant): their rows go nowhere.
	dropped := map[port.Tenant]bool{}
	for i := range units {
		u := &units[i]
		sc, l, err := x.layoutOf(u.Tenant)
		if errors.Is(err, port.ErrDeletedTenant) {
			continue
		}
		if err != nil {
			return err
		}
		b.Applied[u.Tenant] = max(b.Applied[u.Tenant], u.Position)
		for _, ee := range u.Entities {
			t := l.byType[ee.Type]
			if t == nil {
				continue
			}
			id, err := idScalar(sc, u.Arena, ee.ID)
			if err != nil {
				return err
			}
			k := key{u.Tenant, t}
			rows := groups[k]
			if rows == nil {
				rows = &port.AnalyticsRows{Tenant: u.Tenant, Table: t}
				groups[k] = rows
				order = append(order, k)
			}
			for _, ev := range ee.Events {
				row, err := analyticsRow(sc, l, ee.Type, t, u.Arena, ev.Name, ev.Args, id, u.At, u.Position, int(ev.Seq), u.By)
				if err != nil {
					return err
				}
				rows.Rows = append(rows.Rows, row)
			}
			if len(t.Scope) == 0 || x.reader == nil {
				continue
			}
			sr, err := x.scopeRow(ctx, sc, l, u.Tenant, ee.Type, u.Arena, ee.ID, id, u.Position)
			if errors.Is(err, port.ErrDeletedTenant) {
				dropped[u.Tenant] = true
				continue
			}
			if err != nil {
				return err
			}
			srs := scopes[k]
			if srs == nil {
				srs = &port.ScopeRows{Tenant: u.Tenant, Table: t}
				scopes[k] = srs
				scopeOrder = append(scopeOrder, k)
			}
			srs.Rows = append(srs.Rows, sr)
		}
	}
	for _, k := range order {
		b.Rows = append(b.Rows, *groups[k])
	}
	for _, k := range scopeOrder {
		b.Scopes = append(b.Scopes, *scopes[k])
	}
	// The rollups' deltas of the units the store has not applied.
	byTenant := map[port.Tenant][]*kind.CommittedUnit{}
	var tenants []port.Tenant
	for i := range units {
		u := &units[i]
		if _, ok := b.Applied[u.Tenant]; !ok {
			continue
		}
		if _, seen := byTenant[u.Tenant]; !seen {
			tenants = append(tenants, u.Tenant)
		}
		byTenant[u.Tenant] = append(byTenant[u.Tenant], u)
	}
	// The tables the batch writes, ensured: a tenant's schema, its types'
	// tables and its rollups'.
	need := map[port.Tenant][]string{}
	for _, k := range order {
		need[k.tenant] = append(need[k.tenant], k.table.Type)
	}
	for _, k := range scopeOrder {
		need[k.tenant] = append(need[k.tenant], k.table.Type)
	}
	for _, tenant := range tenants {
		sc, l, err := x.layoutOf(tenant)
		if err == nil {
			err = x.ensure(ctx, db, tenant, sc, l, need[tenant], true)
		}
		// A tenant deleted while its tables were made took them along:
		// its rows go nowhere, the batch goes on without it.
		if errors.Is(err, port.ErrDeletedTenant) || err != nil && x.deleted(tenant) {
			dropped[tenant] = true
			continue
		}
		if err != nil {
			return err
		}
	}
	for _, tenant := range tenants {
		if dropped[tenant] {
			continue
		}
		sc, l, err := x.layoutOf(tenant)
		if errors.Is(err, port.ErrDeletedTenant) {
			dropped[tenant] = true
			continue
		}
		if err != nil {
			return err
		}
		if len(l.layout.Rollups) == 0 {
			continue
		}
		applied, err := db.AnalyticsApplied(ctx, tenant)
		if errors.Is(err, port.ErrDeletedTenant) || err != nil && x.deleted(tenant) {
			dropped[tenant] = true
			continue
		}
		if err != nil {
			return err
		}
		ra := reasonr.NewArena()
		var rows []reasonr.AggRow
		for _, u := range byTenant[tenant] {
			if u.Position <= applied {
				continue
			}
			rows = appendAggRows(rows, sc, ra, u.Arena, u.Entities, u.At, u.Position, u.By)
		}
		ds, err := x.rollupDeltas(ctx, tenant, sc, l, ra, rows)
		if errors.Is(err, port.ErrDeletedTenant) || err != nil && x.deleted(tenant) {
			dropped[tenant] = true
			continue
		}
		if err != nil {
			return err
		}
		b.Rollups = append(b.Rollups, ds...)
	}
	if len(dropped) > 0 {
		b = withoutTenants(b, dropped)
	}
	if len(b.Applied) == 0 {
		return nil
	}
	err = db.AppendAnalytics(ctx, b)
	if err == nil {
		return nil
	}
	// A tenant deleted while the batch was written took its tables along:
	// the batch goes again without it, the others not held up.
	gone := map[port.Tenant]bool{}
	for t := range b.Applied {
		if x.deleted(t) {
			gone[t] = true
		}
	}
	if len(gone) == 0 {
		return err
	}
	if b = withoutTenants(b, gone); len(b.Applied) == 0 {
		return nil
	}
	return db.AppendAnalytics(ctx, b)
}

// deleted reports whether a tenant is deleted now (a test's tenant).
func (x *Analytics) deleted(t port.Tenant) bool {
	_, err := x.catalog.Schema(t)
	return errors.Is(err, port.ErrDeletedTenant)
}

// withoutTenants is a batch without the tenants dropped.
func withoutTenants(b *port.AnalyticsBatch, dropped map[port.Tenant]bool) *port.AnalyticsBatch {
	out := &port.AnalyticsBatch{Applied: map[port.Tenant]port.Position{}}
	for t, p := range b.Applied {
		if !dropped[t] {
			out.Applied[t] = p
		}
	}
	for _, r := range b.Rows {
		if !dropped[r.Tenant] {
			out.Rows = append(out.Rows, r)
		}
	}
	for _, r := range b.Scopes {
		if !dropped[r.Tenant] {
			out.Scopes = append(out.Scopes, r)
		}
	}
	for _, r := range b.Rollups {
		if !dropped[r.Tenant] {
			out.Rollups = append(out.Rollups, r)
		}
	}
	return out
}

// appendAggRows adds the rows of entities' events, copied into arena ra:
// the reference computes the rollups' deltas over them.
func appendAggRows(rows []reasonr.AggRow, sc *reasonr.Schema, ra, a *reasonr.Arena, entities []kind.EntityEvents, at time.Time, pos port.Position, by string) []reasonr.AggRow {
	for _, ee := range entities {
		ti := sc.Type(ee.Type)
		if ti == nil {
			continue
		}
		id := ra.Copy(a, ee.ID)
		for _, ev := range ee.Events {
			if int(ev.Name) >= len(ti.Methods) {
				continue
			}
			params := ti.Methods[ev.Name].Params
			src := a.Fields(ev.Args)
			args := make([]reasonr.Value, len(params))
			for j := range params {
				if j < len(src) && params[j].Personal == nil {
					args[j] = ra.Copy(a, src[j])
				}
			}
			rows = append(rows, reasonr.AggRow{Type: ee.Type, Event: ev.Name, ID: id, At: at, Position: int64(pos), Seq: int(ev.Seq), Args: args, By: by})
		}
	}
	return rows
}

// rollupDeltas are the rollups' groups over rows, as the store adds them.
func (x *Analytics) rollupDeltas(ctx context.Context, tenant port.Tenant, sc *reasonr.Schema, l *analyticsLayout, ra *reasonr.Arena, rows []reasonr.AggRow) ([]port.RollupDeltas, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	specs, err := x.rollupSpecs(ctx, tenant, sc)
	if err != nil {
		return nil, err
	}
	var out []port.RollupDeltas
	for i := range specs {
		r := &specs[i]
		rt := l.rollups[r.Name]
		if rt == nil {
			continue
		}
		ga := reasonr.NewArena()
		ga.SetStatic(x.an.static(sc).Static())
		groups, err := reasonr.AggregateRollupGroups(ga, sc, r, ra, func(yield func(*reasonr.AggRow) bool) {
			for j := range rows {
				if !yield(&rows[j]) {
					return
				}
			}
		})
		if err != nil {
			return nil, fmt.Errorf("rollup %s: %w", r.Name, err)
		}
		d := port.RollupDeltas{Tenant: tenant, Rollup: rt}
		for _, g := range ga.Elems(groups.Groups) {
			vals := ga.Elems(g)
			row := make([]port.Scalar, len(vals))
			for k, v := range vals {
				if v.Kind == reasonr.KindNone {
					continue
				}
				x, err := valueScalar(sc, ga, v)
				if err != nil {
					return nil, fmt.Errorf("rollup %s: %w", r.Name, err)
				}
				row[k] = x
			}
			d.Groups = append(d.Groups, row)
		}
		out = append(out, d)
	}
	return out, nil
}

// rollupSpecs are a tenant's program's rollups, made once per schema.
func (x *Analytics) rollupSpecs(ctx context.Context, tenant port.Tenant, sc *reasonr.Schema) ([]reasonr.RollupSpec, error) {
	x.an.mu.Lock()
	if rs, ok := x.an.specs[sc]; ok {
		x.an.mu.Unlock()
		return rs, nil
	}
	x.an.mu.Unlock()
	ip, ok := x.catalog.(interface {
		Interpreter(t port.Tenant) (reasonr.Interpreter, error)
	})
	if !ok {
		return nil, errors.New("analytics: no program to read the rollups from")
	}
	interp, err := ip.Interpreter(tenant)
	if err != nil {
		return nil, err
	}
	rr, ok := interp.(reasonr.Rolluper)
	if !ok {
		return nil, nil
	}
	rs, err := rr.Rollups(ctx, x.an.static(sc))
	if err != nil {
		return nil, err
	}
	x.an.mu.Lock()
	if x.an.specs == nil {
		x.an.specs = map[*reasonr.Schema][]reasonr.RollupSpec{}
	}
	x.an.specs[sc] = rs
	x.an.mu.Unlock()
	return rs, nil
}

// scopeRow is an entity's current scope fields, read from the main store.
func (x *Analytics) scopeRow(ctx context.Context, sc *reasonr.Schema, l *analyticsLayout, tenant port.Tenant, typ reasonr.TypeRef,
	a *reasonr.Arena, idv reasonr.Value, id port.Scalar, pos port.Position) (port.ScopeRow, error) {
	la := reasonr.NewArena()
	lid := la.Copy(a, idv)
	state, _, exists, err := x.reader.Load(ctx, tenant, la, typ, lid)
	if err != nil {
		return port.ScopeRow{}, err
	}
	row := port.ScopeRow{ID: id, Version: pos, Values: make([]port.Scalar, len(l.scope[typ]))}
	if !exists {
		return row, nil
	}
	for i, path := range l.scope[typ] {
		v := storekit.At(la, state.Value(), lid, path)
		if v.Kind == reasonr.KindNone {
			continue
		}
		x, err := valueScalar(sc, la, v)
		if err != nil {
			return row, err
		}
		row.Values[i] = x
	}
	return row, nil
}

// analyticsRow is an event's row: the columns its parameters' paths fill.
func analyticsRow(sc *reasonr.Schema, l *analyticsLayout, typ reasonr.TypeRef, t *port.AnalyticsTable, a *reasonr.Arena, ev reasonr.MethodRef,
	args reasonr.Record, id port.Scalar, at time.Time, pos port.Position, seq int, by string) (port.AnalyticsRow, error) {
	ti := sc.Type(typ)
	row := port.AnalyticsRow{Position: pos, Seq: seq, Event: ti.Methods[ev].Name, ID: id, At: at.UTC(), By: by, Values: make([]port.Scalar, len(t.Columns))}
	events := l.cols[typ]
	if int(ev) >= len(events) {
		return row, nil
	}
	fields := a.Fields(args)
	for _, pc := range events[ev] {
		if pc.path[0] >= len(fields) {
			continue
		}
		v := fields[pc.path[0]]
		for _, f := range pc.path[1:] {
			if v.Kind != reasonr.KindRecord || f >= a.Len(v) {
				v = reasonr.None
				break
			}
			v = a.Elems(v)[f]
		}
		if v.Kind == reasonr.KindNone {
			continue
		}
		col := t.Columns[pc.column]
		x, err := toScalar(sc, a, v, col)
		if err != nil {
			return row, fmt.Errorf("%s.%s %s: %w", ti.Name, row.Event, col.Name, err)
		}
		row.Values[pc.column] = x
	}
	return row, nil
}

// toScalar is a column's value as a scalar of its kind; a list's or a
// set's as a []port.Scalar.
func toScalar(sc *reasonr.Schema, a *reasonr.Arena, v reasonr.Value, col port.AnalyticsColumn) (port.Scalar, error) {
	if col.List {
		var out []port.Scalar
		for _, e := range a.Elems(v) {
			x, err := valueScalar(sc, a, e)
			if err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, nil
	}
	return valueScalar(sc, a, v)
}

// valueScalar is a scalar value as the analytics keep it.
func valueScalar(sc *reasonr.Schema, a *reasonr.Arena, v reasonr.Value) (port.Scalar, error) {
	switch v.Kind {
	case reasonr.KindNone:
		return nil, nil
	case reasonr.KindInt, reasonr.KindBigint, reasonr.KindDuration, reasonr.KindTime:
		return v.Int(), nil
	case reasonr.KindFloat:
		return v.Float(), nil
	case reasonr.KindDecimal:
		return v.Decimal().String(), nil
	case reasonr.KindString:
		return a.Text(v), nil
	case reasonr.KindBool:
		return v.Bool(), nil
	case reasonr.KindUUID:
		return v.UUID(), nil
	case reasonr.KindDate:
		return v.Date(), nil
	case reasonr.KindTimestamp:
		return v.Timestamp().UTC(), nil
	case reasonr.KindEnum:
		ti := sc.Type(v.Type)
		if ti == nil || v.Index() >= len(ti.Enum) {
			return nil, fmt.Errorf("an enumeration value %d", v.Index())
		}
		return ti.Enum[v.Index()], nil
	case reasonr.KindID:
		return idScalar(sc, a, v)
	case reasonr.KindList, reasonr.KindSet:
		var out []port.Scalar
		for _, e := range a.Elems(v) {
			x, err := valueScalar(sc, a, e)
			if err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, nil
	}
	return nil, fmt.Errorf("a %s value has no analytics column", v.Kind)
}

// idScalar is an identifier's scalar: its uuid, number or string.
func idScalar(sc *reasonr.Schema, a *reasonr.Arena, id reasonr.Value) (port.Scalar, error) {
	if id.Kind != reasonr.KindID {
		return valueScalar(sc, a, id)
	}
	if composite(sc, id.Type) {
		b, err := codecOf(sc).Append(nil, a, reasonr.Type{Kind: reasonr.KindID, Ref: id.Type}, id)
		if err != nil {
			return nil, err
		}
		return string(b), nil
	}
	inner := a.Unbox(id, idStrategy(sc, id.Type))
	switch inner.Kind {
	case reasonr.KindUUID:
		return inner.UUID(), nil
	case reasonr.KindBigint, reasonr.KindInt:
		return inner.Int(), nil
	case reasonr.KindString:
		return a.Text(inner), nil
	}
	return nil, fmt.Errorf("an identifier of a %s", inner.Kind)
}

// composite reports whether a type's identifiers are a value's key
// (id ShiftKey): the analytics keep its JSON text.
func composite(sc *reasonr.Schema, t reasonr.TypeRef) bool {
	if sc == nil {
		return false
	}
	for range 8 {
		ti := sc.Type(t)
		if ti == nil {
			return false
		}
		switch ti.ID {
		case reasonr.IDGiven:
			return ti.IDType != 0
		case reasonr.IDDerived:
			if ti.IDType == 0 || ti.IDType == ti.Ref {
				return false
			}
			t = ti.IDType
		default:
			return false
		}
	}
	return false
}

// jsonCodecs are the JSON codecs of the schemas: a composite key's text.
var jsonCodecs sync.Map // *reasonr.Schema → *reasonr.JSONCodec

func codecOf(sc *reasonr.Schema) *reasonr.JSONCodec {
	if c, ok := jsonCodecs.Load(sc); ok {
		return c.(*reasonr.JSONCodec)
	}
	c, _ := jsonCodecs.LoadOrStore(sc, reasonr.NewJSONCodec(sc))
	return c.(*reasonr.JSONCodec)
}

// idStrategy is how a type's identifiers are made: a sequence's number
// (an inner entity's, Job.Offer) is not a uuid; a derived one is its base's.
func idStrategy(sc *reasonr.Schema, t reasonr.TypeRef) reasonr.IDStrategy {
	if sc == nil {
		return reasonr.IDUUID
	}
	for range 8 {
		ti := sc.Type(t)
		if ti == nil {
			return reasonr.IDUUID
		}
		if ti.ID != reasonr.IDDerived || ti.IDType == 0 || ti.IDType == ti.Ref {
			return ti.ID
		}
		t = ti.IDType
	}
	return reasonr.IDUUID
}

// query converts an aggregate search into the store's query.
func (x *Analytics) query(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, spec *reasonr.AggSpec) (port.AnalyticsStore, *reasonr.Schema, *port.AggQuery, error) {
	db, err := x.analyticsDB()
	if err != nil {
		return nil, nil, nil, err
	}
	sc, l, err := x.layoutOf(tenant)
	if err != nil {
		return nil, nil, nil, err
	}
	t := l.byType[spec.Type]
	if t == nil {
		return nil, nil, nil, fmt.Errorf("analytics: %s has no rows", sc.Type(spec.Type).Name)
	}
	// A search before the type's first rows reads its empty table.
	if err := x.ensure(ctx, db, tenant, sc, l, []string{t.Type}, spec.Rollup != ""); err != nil {
		return nil, nil, nil, err
	}
	q := &port.AggQuery{Table: t, Totals: spec.Totals, Page: spec.Page, Size: spec.Size, Limit: spec.Limit, Stream: spec.Stream}
	if spec.Rollup != "" {
		if q.Rollup = l.rollups[spec.Rollup]; q.Rollup == nil {
			return nil, nil, nil, fmt.Errorf("analytics: no rollup %s", spec.Rollup)
		}
	}
	if spec.Event != reasonr.AllEvents {
		q.Event = sc.Type(spec.Type).Methods[spec.Event].Name
	}
	if spec.Cursor.Kind == reasonr.KindString {
		q.Cursor = a.Text(spec.Cursor)
	}
	conv := &aggConv{sc: sc, a: a, t: t, nones: map[*port.AggExpr]bool{}}
	if q.Where, err = conv.expr(spec.Where); err != nil {
		return nil, nil, nil, err
	}
	if q.Having, err = conv.expr(spec.Having); err != nil {
		return nil, nil, nil, err
	}
	for i, k := range spec.Keys {
		e, err := conv.expr(k)
		if err != nil {
			return nil, nil, nil, err
		}
		q.Keys = append(q.Keys, e)
		kk, _ := scalarKind(sc, spec.KeyTypes[i])
		q.KeyKinds = append(q.KeyKinds, kk)
	}
	for _, f := range spec.Aggs {
		fn := port.AggFn{Func: port.AggFunc(f.Func), Q: f.Q, Kind: port.AInt}
		if fn.Arg, err = conv.expr(f.Arg); err != nil {
			return nil, nil, nil, err
		}
		if fn.If, err = conv.expr(f.If); err != nil {
			return nil, nil, nil, err
		}
		if f.Arg != nil {
			fn.Kind, _ = scalarKind(sc, reasonr.Type{Kind: f.Kind})
		}
		q.Aggs = append(q.Aggs, fn)
	}
	for _, k := range spec.Sort {
		q.Sort = append(q.Sort, port.AggSortKey{Agg: k.Agg, Index: k.Index, Desc: k.Desc})
	}
	if spec.Scope != nil {
		if q.Scope, err = scopeExpr(sc, a, t, l, spec); err != nil {
			return nil, nil, nil, err
		}
	}
	return db, sc, q, nil
}

var condAggOps = map[reasonr.CondOp]port.AggOp{reasonr.OpEq: port.AggEq, reasonr.OpNe: port.AggNe, reasonr.OpLt: port.AggLt,
	reasonr.OpLe: port.AggLe, reasonr.OpGt: port.AggGt, reasonr.OpGe: port.AggGe}

// scopeExpr is the caller's scopes as a condition over the Scope columns:
// the conditions with &&, then one group of the granted ones with ||.
func scopeExpr(sc *reasonr.Schema, a *reasonr.Arena, t *port.AnalyticsTable, l *analyticsLayout, spec *reasonr.AggSpec) (*port.AggExpr, error) {
	s := spec.Scope
	if s.Deny {
		return &port.AggExpr{Op: port.AggValue, Kind: port.ABool, Value: false}, nil
	}
	ti := sc.Type(spec.Type)
	conds := func(cs []reasonr.Cond) (*port.AggExpr, error) {
		var out *port.AggExpr
		for _, c := range cs {
			name, _, ok := fieldPathOf(sc, ti, c.Field)
			if !ok || t.ScopeColumn(name) == nil {
				return nil, fmt.Errorf("analytics: %s: a scope reads a field the analytics do not keep", ti.Name)
			}
			col := &port.AggExpr{Op: port.AggColumn, Column: "@" + name}
			val := &port.AggExpr{Op: port.AggValue}
			var e *port.AggExpr
			if c.Op == reasonr.OpIn {
				for _, x := range a.Elems(c.Value) {
					v, err := valueScalar(sc, a, x)
					if err != nil {
						return nil, err
					}
					val.Values = append(val.Values, v)
				}
				if val.Values == nil {
					val.Values = []port.Scalar{}
				}
				val.Kind = t.ScopeColumn(name).Kind
				e = &port.AggExpr{Op: port.AggIn, Args: []*port.AggExpr{col, val}}
			} else {
				op, ok := condAggOps[c.Op]
				if !ok {
					return nil, fmt.Errorf("analytics: a scope's condition %v", c.Op)
				}
				v, err := valueScalar(sc, a, c.Value)
				if err != nil {
					return nil, err
				}
				val.Value, val.Kind = v, t.ScopeColumn(name).Kind
				e = &port.AggExpr{Op: op, Args: []*port.AggExpr{col, val}}
			}
			if out == nil {
				out = e
			} else {
				out = &port.AggExpr{Op: port.AggAnd, Args: []*port.AggExpr{out, e}}
			}
		}
		if out == nil {
			out = &port.AggExpr{Op: port.AggValue, Kind: port.ABool, Value: true}
		}
		return out, nil
	}
	out, err := conds(s.Conds)
	if err != nil {
		return nil, err
	}
	if s.Any != nil {
		var any *port.AggExpr
		for _, g := range s.Any {
			e, err := conds(g)
			if err != nil {
				return nil, err
			}
			if any == nil {
				any = e
			} else {
				any = &port.AggExpr{Op: port.AggOr, Args: []*port.AggExpr{any, e}}
			}
		}
		if any == nil {
			any = &port.AggExpr{Op: port.AggValue, Kind: port.ABool, Value: false}
		}
		out = &port.AggExpr{Op: port.AggAnd, Args: []*port.AggExpr{out, any}}
	}
	return out, nil
}

// group is a store's group as a record of the keys, then the aggregates.
func group(sc *reasonr.Schema, a *reasonr.Arena, spec *reasonr.AggSpec, g []port.Scalar) (reasonr.Value, error) {
	if len(g) != len(spec.Keys)+len(spec.Aggs) {
		return reasonr.None, fmt.Errorf("analytics: a group of %d values, %d expected", len(g), len(spec.Keys)+len(spec.Aggs))
	}
	gm := a.Mark()
	for i := range spec.Keys {
		v, err := fromScalar(sc, a, spec.KeyTypes[i], g[i])
		if err != nil {
			a.Drop(gm)
			return reasonr.None, fmt.Errorf("analytics: key %d: %w", i, err)
		}
		a.Push(v)
	}
	for i, f := range spec.Aggs {
		v, err := fromScalar(sc, a, f.Result, g[len(spec.Keys)+i])
		if err != nil {
			a.Drop(gm)
			return reasonr.None, fmt.Errorf("analytics: %s: %w", f.Func, err)
		}
		a.Push(v)
	}
	return a.End(reasonr.KindRecord, spec.Type, gm), nil
}

// Aggregate runs an aggregate search on the store (kind.Analytics).
func (x *Analytics) Aggregate(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, spec *reasonr.AggSpec) (reasonr.AggRows, error) {
	db, sc, q, err := x.query(ctx, tenant, a, spec)
	if err != nil {
		return reasonr.AggRows{}, err
	}
	res, err := db.Aggregate(ctx, tenant, q)
	if err != nil {
		return reasonr.AggRows{}, err
	}
	m := a.Mark()
	for _, g := range res.Groups {
		v, err := group(sc, a, spec, g)
		if err != nil {
			a.Drop(m)
			return reasonr.AggRows{}, err
		}
		a.Push(v)
	}
	out := reasonr.AggRows{Groups: a.End(reasonr.KindList, 0, m), Next: reasonr.None}
	if res.Next != "" {
		out.Next = a.String(res.Next)
	}
	return out, nil
}

// streamChunk is how many groups share an arena: it is reset after them,
// so a stream's memory stays the same however long it is.
const streamChunk = 1024

// AggregateStream runs a stream's search: the store's groups as they come,
// each in the arena of its chunk.
func (x *Analytics) AggregateStream(ctx context.Context, tenant port.Tenant, sa *reasonr.Arena, spec *reasonr.AggSpec, fn func(a *reasonr.Arena, group reasonr.Value) error) error {
	db, sc, q, err := x.query(ctx, tenant, sa, spec)
	if err != nil {
		return err
	}
	a := reasonr.NewArena()
	a.SetStatic(sa.Static())
	n := 0
	return db.AggregateStream(ctx, tenant, q, func(g []port.Scalar) error {
		if n++; n%streamChunk == 0 {
			a.Reset()
		}
		v, err := group(sc, a, spec, g)
		if err != nil {
			return err
		}
		return fn(a, v)
	})
}

// AggregateStream runs a stream's search on the store (kind.Analytics).
func (s *Store) AggregateStream(ctx context.Context, tenant port.Tenant, sa *reasonr.Arena, spec *reasonr.AggSpec, fn func(a *reasonr.Arena, group reasonr.Value) error) error {
	x, err := s.analytics()
	if err != nil {
		return err
	}
	return x.AggregateStream(ctx, tenant, sa, spec, fn)
}

// aggConv converts a search's expressions into the port's.
type aggConv struct {
	sc *reasonr.Schema
	a  *reasonr.Arena
	t  *port.AnalyticsTable
	// nones are the query's values that are none: a none has no type of
	// its own, so it takes the kind of what it is compared with.
	nones map[*port.AggExpr]bool
}

// kindOf is the kind of an expression as far as it is known: a column's,
// a value's, an operation's first known argument's.
func (c *aggConv) kindOf(e *port.AggExpr) (port.AnalyticsKind, bool) {
	switch e.Op {
	case port.AggColumn:
		switch e.Column {
		case "id":
			if c.t != nil {
				return c.t.ID, true
			}
			return 0, false
		case "event":
			return port.AString, true
		case "committedAt":
			return port.ATimestamp, true
		case "committedBy":
			return port.AString, true
		}
		if c.t == nil {
			return 0, false
		}
		if col := c.t.Column(e.Column); col != nil {
			return col.Kind, true
		}
		if strings.HasPrefix(e.Column, "@") {
			for _, col := range c.t.Scope {
				if col.Name == e.Column[1:] {
					return col.Kind, true
				}
			}
		}
		return 0, false
	case port.AggValue:
		if c.nones[e] {
			return 0, false
		}
		return e.Kind, true
	case port.AggEq, port.AggNe, port.AggLt, port.AggLe, port.AggGt, port.AggGe, port.AggAnd, port.AggOr, port.AggNot, port.AggIn, port.AggIsNone:
		return port.ABool, true
	case port.AggString:
		return port.AString, true
	case port.AggDateIn, port.AggWeekIn, port.AggMonthIn:
		return port.ADate, true
	case port.AggHourIn:
		return port.AInt, true
	}
	for _, x := range e.Args {
		if k, ok := c.kindOf(x); ok {
			return k, true
		}
	}
	return 0, false
}

func (c *aggConv) expr(e *reasonr.AggExpr) (*port.AggExpr, error) {
	if e == nil {
		return nil, nil
	}
	out := &port.AggExpr{Op: port.AggOp(e.Op), Column: e.Column, Index: e.Index}
	if e.Op == reasonr.AggValue {
		v := e.Value
		switch v.Kind {
		case reasonr.KindList, reasonr.KindSet:
			for _, x := range c.a.Elems(v) {
				s, err := valueScalar(c.sc, c.a, x)
				if err != nil {
					return nil, err
				}
				out.Values = append(out.Values, s)
				out.Kind, _ = scalarKind(c.sc, reasonr.Type{Kind: x.Kind, Ref: x.Type})
			}
		default:
			s, err := valueScalar(c.sc, c.a, v)
			if err != nil {
				return nil, err
			}
			out.Value = s
			out.Kind, _ = scalarKind(c.sc, reasonr.Type{Kind: v.Kind, Ref: v.Type})
			if v.Kind == reasonr.KindNone && c.nones != nil {
				c.nones[out] = true
			}
		}
	}
	for _, x := range e.Args {
		y, err := c.expr(x)
		if err != nil {
			return nil, err
		}
		out.Args = append(out.Args, y)
	}
	// A none compared with a column, or the fallback of ??, is of the
	// other side's kind: ofRole == none || roleName == ofRole (a store
	// types its parameters).
	if len(out.Args) == 2 {
		for i, x := range out.Args {
			if c.nones[x] {
				if k, ok := c.kindOf(out.Args[1-i]); ok {
					x.Kind = k
					delete(c.nones, x)
				}
			}
		}
	}
	return out, nil
}

// fromScalar is a store's scalar as a value of type t.
func fromScalar(sc *reasonr.Schema, a *reasonr.Arena, t reasonr.Type, x port.Scalar) (reasonr.Value, error) {
	if x == nil {
		return reasonr.None, nil
	}
	bad := func() (reasonr.Value, error) { return reasonr.None, fmt.Errorf("a %T for a %s", x, t.Kind) }
	switch t.Kind {
	case reasonr.KindInt, reasonr.KindBigint, reasonr.KindDuration, reasonr.KindTime:
		n, ok := toInt64(x)
		if !ok {
			return bad()
		}
		return reasonr.Value{Kind: t.Kind, Lo: uint64(n)}, nil
	case reasonr.KindFloat:
		switch f := x.(type) {
		case float64:
			return reasonr.Float(f), nil
		case int64:
			return reasonr.Float(float64(f)), nil
		}
		return bad()
	case reasonr.KindDecimal:
		switch d := x.(type) {
		case string:
			v, err := reasonr.ParseDec(d)
			if err != nil {
				return reasonr.None, err
			}
			return reasonr.Decimal(v), nil
		case int64:
			return reasonr.Decimal(reasonr.DecFromInt(d)), nil
		}
		return bad()
	case reasonr.KindString:
		if s, ok := x.(string); ok {
			return a.String(s), nil
		}
		return bad()
	case reasonr.KindBool:
		if b, ok := x.(bool); ok {
			return reasonr.Bool(b), nil
		}
		return bad()
	case reasonr.KindUUID:
		if u, ok := x.([16]byte); ok {
			return reasonr.UUID(u), nil
		}
		return bad()
	case reasonr.KindDate:
		if d, ok := x.(time.Time); ok {
			return reasonr.Date(d.Year(), d.Month(), d.Day()), nil
		}
		return bad()
	case reasonr.KindTimestamp:
		if d, ok := x.(time.Time); ok {
			return reasonr.Timestamp(d.UTC()), nil
		}
		return bad()
	case reasonr.KindEnum:
		name, ok := x.(string)
		ti := sc.Type(t.Ref)
		if !ok || ti == nil {
			return bad()
		}
		for i, n := range ti.Enum {
			if n == name {
				return reasonr.Enum(t.Ref, i), nil
			}
		}
		return reasonr.None, fmt.Errorf("no value %s of %s", name, ti.Name)
	case reasonr.KindID:
		ti := sc.Type(t.Ref)
		if ti == nil {
			return bad()
		}
		switch v := x.(type) {
		case [16]byte:
			return reasonr.ID(t.Ref, reasonr.UUID(v)), nil
		case int64:
			return reasonr.ID(t.Ref, reasonr.Bigint(v)), nil
		case string:
			if composite(sc, t.Ref) {
				return codecOf(sc).Decode(a, reasonr.Type{Kind: reasonr.KindID, Ref: t.Ref}, []byte(v))
			}
			return a.ID(t.Ref, a.String(v)), nil
		}
		return bad()
	}
	return bad()
}

func toInt64(x port.Scalar) (int64, bool) {
	switch n := x.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	}
	return 0, false
}

// ReplaceRows takes a tenant's rows anew (kind.AnalyticsRebuilder).
func (x *Analytics) ReplaceRows(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, events []kind.AnalyticsEvent, upto port.Position) error {
	db, err := x.analyticsDB()
	if err != nil {
		return err
	}
	sc, l, err := x.analyticsOf(ctx, db, tenant)
	if err != nil {
		return err
	}
	byTable := map[*port.AnalyticsTable]*port.AnalyticsRows{}
	for _, ev := range events {
		t := l.byType[ev.Type]
		if t == nil {
			continue
		}
		id, err := idScalar(sc, a, ev.ID)
		if err != nil {
			return err
		}
		row, err := analyticsRow(sc, l, ev.Type, t, a, ev.Event, ev.Args, id, ev.At, ev.Position, ev.Seq, ev.By)
		if err != nil {
			return err
		}
		rows := byTable[t]
		if rows == nil {
			rows = &port.AnalyticsRows{Tenant: tenant, Table: t}
			byTable[t] = rows
		}
		rows.Rows = append(rows.Rows, row)
	}
	var out []port.AnalyticsRows
	for _, r := range byTable {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return strings.Compare(out[i].Table.Type, out[j].Table.Type) < 0 })
	scopes, err := x.allScopes(ctx, sc, l, tenant)
	if err != nil {
		return err
	}
	ra := reasonr.NewArena()
	var all []reasonr.AggRow
	for _, ev := range events {
		all = appendAggRows(all, sc, ra, a, []kind.EntityEvents{{Type: ev.Type, ID: ev.ID, Events: []reasonr.Event{{Name: ev.Event, Args: ev.Args, Seq: uint32(ev.Seq)}}}}, ev.At, ev.Position, ev.By)
	}
	rollups, err := x.rollupDeltas(ctx, tenant, sc, l, ra, all)
	if err != nil {
		return err
	}
	return db.ReplaceAnalytics(ctx, tenant, &l.layout, out, scopes, rollups, upto)
}

// allScopes are the current scope fields of every entity of the types with
// scopes, read from the main store.
func (x *Analytics) allScopes(ctx context.Context, sc *reasonr.Schema, l *analyticsLayout, tenant port.Tenant) ([]port.ScopeRows, error) {
	if x.reader == nil {
		return nil, nil
	}
	var out []port.ScopeRows
	for typ, paths := range l.scope {
		if len(paths) == 0 {
			continue
		}
		t := l.byType[typ]
		la := reasonr.NewArena()
		rows, err := x.reader.Find(ctx, tenant, la, &reasonr.FindSpec{Type: typ, Index: reasonr.NoIndex, Limit: -1, Cursor: reasonr.None})
		if err != nil {
			return nil, err
		}
		srs := port.ScopeRows{Tenant: tenant, Table: t}
		for _, rec := range la.Elems(rows.Records) {
			fields := la.Elems(rec)
			if len(fields) == 0 {
				continue
			}
			idv := fields[len(fields)-1]
			m := la.Mark()
			for _, f := range fields[:len(fields)-1] {
				la.Push(f)
			}
			state := la.End(reasonr.KindRecord, typ, m)
			id, err := idScalar(sc, la, idv)
			if err != nil {
				return nil, err
			}
			row := port.ScopeRow{ID: id, Values: make([]port.Scalar, len(paths))}
			for i, path := range paths {
				v := storekit.At(la, state, idv, path)
				if v.Kind == reasonr.KindNone {
					continue
				}
				if row.Values[i], err = valueScalar(sc, la, v); err != nil {
					return nil, err
				}
			}
			srs.Rows = append(srs.Rows, row)
		}
		out = append(out, srs)
	}
	return out, nil
}

var (
	_ kind.Analytics          = (*Store)(nil)
	_ kind.AnalyticsRebuilder = (*Store)(nil)
	_ kind.Analytics          = (*Analytics)(nil)
	_ kind.AnalyticsRebuilder = (*Analytics)(nil)
)

// CheckRollups compares each rollup a tenant's store keeps with the same
// search over the rows (reasonrd analytics check): it returns the groups
// that differ, a line each.
func (x *Analytics) CheckRollups(ctx context.Context, tenant port.Tenant) ([]string, error) {
	db, err := x.analyticsDB()
	if err != nil {
		return nil, err
	}
	sc, l, err := x.analyticsOf(ctx, db, tenant)
	if err != nil {
		return nil, err
	}
	specs, err := x.rollupSpecs(ctx, tenant, sc)
	if err != nil {
		return nil, err
	}
	var diffs []string
	for i := range specs {
		r := &specs[i]
		rt := l.rollups[r.Name]
		if rt == nil {
			continue
		}
		// The rows: the rollup's own search.
		rowsSpec := *r.Spec
		rowsSpec.Stream = true
		a := reasonr.NewArena()
		a.SetStatic(x.an.static(sc).Static())
		_, _, rq, err := x.query(ctx, tenant, a, &rowsSpec)
		if err != nil {
			return nil, err
		}
		want := map[string]string{}
		if err := db.AggregateStream(ctx, tenant, rq, func(g []port.Scalar) error {
			want[fmt.Sprint(g[:len(r.Spec.Keys)])] = fmt.Sprint(g[len(r.Spec.Keys):])
			return nil
		}); err != nil {
			return nil, err
		}
		// The rollup: its groups as they are.
		q := &port.AggQuery{Table: rq.Table, Rollup: rt, Stream: true}
		for _, k := range rt.Keys {
			q.Keys = append(q.Keys, &port.AggExpr{Op: port.AggColumn, Column: k.Name})
			q.KeyKinds = append(q.KeyKinds, k.Kind)
		}
		for _, m := range rt.Measures {
			fn := port.AggFn{Func: m.Func, Kind: m.Kind, Arg: &port.AggExpr{Op: port.AggColumn, Column: m.Name}}
			switch m.Func {
			case port.AggCount:
				fn.Func = port.AggSum
			case port.AggCountDistinct:
			}
			q.Aggs = append(q.Aggs, fn)
		}
		got := map[string]string{}
		if err := db.AggregateStream(ctx, tenant, q, func(g []port.Scalar) error {
			got[fmt.Sprint(g[:len(rt.Keys)])] = fmt.Sprint(g[len(rt.Keys):])
			return nil
		}); err != nil {
			return nil, err
		}
		for k, w := range want {
			if g, ok := got[k]; !ok {
				diffs = append(diffs, fmt.Sprintf("%s %s: the rows have %s, the rollup has no group", r.Name, k, w))
			} else if g != w {
				diffs = append(diffs, fmt.Sprintf("%s %s: the rows have %s, the rollup %s", r.Name, k, w, g))
			}
		}
		for k, g := range got {
			if _, ok := want[k]; !ok {
				diffs = append(diffs, fmt.Sprintf("%s %s: the rollup has %s, the rows no group", r.Name, k, g))
			}
		}
	}
	sort.Strings(diffs)
	return diffs, nil
}

// CheckRollups compares the store's rollups with its rows.
func (s *Store) CheckRollups(ctx context.Context, tenant port.Tenant) ([]string, error) {
	x, err := s.analytics()
	if err != nil {
		return nil, err
	}
	return x.CheckRollups(ctx, tenant)
}
