package memory

import (
	"context"
	"errors"
	"fmt"
	"sync"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Analytics keeps the analytics rows in memory (compiler plan 0047): a row
// per event, its sensitive arguments none, in a tenant's own arena; an
// aggregate search is the compiler's reference computation over them. It
// is the reference the other analytics stores are compared with.
type Analytics struct {
	catalog kind.Catalog
	mu      sync.Mutex
	tenants map[port.Tenant]*analytics
	// reader gives the entities' current fields a caller's scopes read
	// (compiler plan 0047, A6); nil — a scoped search is refused.
	reader kind.Reader
}

// UseReader sets the store of the entities whose current fields the
// callers' scopes read.
func (x *Analytics) UseReader(r kind.Reader) { x.reader = r }

// analytics are a tenant's rows.
type analytics struct {
	mu      sync.RWMutex
	a       *reasonr.Arena
	rows    []reasonr.AggRow
	applied port.Position
}

// NewAnalytics returns an empty analytics store of the catalog's models.
func NewAnalytics(c kind.Catalog) *Analytics {
	return &Analytics{catalog: c, tenants: map[port.Tenant]*analytics{}}
}

func (x *Analytics) tenant(t port.Tenant) *analytics {
	x.mu.Lock()
	defer x.mu.Unlock()
	an := x.tenants[t]
	if an == nil {
		an = &analytics{a: reasonr.NewArena()}
		x.tenants[t] = an
	}
	return an
}

// AppendRows writes the rows of the units' events; a position already
// written changes nothing.
func (x *Analytics) AppendRows(ctx context.Context, units []kind.CommittedUnit) error {
	for i := range units {
		u := &units[i]
		sc, err := x.catalog.Schema(u.Tenant)
		if errors.Is(err, port.ErrDeletedTenant) {
			continue
		}
		if err != nil {
			return err
		}
		an := x.tenant(u.Tenant)
		an.mu.Lock()
		if u.Position <= an.applied {
			an.mu.Unlock()
			continue
		}
		for _, ee := range u.Entities {
			ti := sc.Type(ee.Type)
			if ti == nil {
				continue
			}
			id := an.a.Copy(u.Arena, ee.ID)
			for _, ev := range ee.Events {
				if int(ev.Name) >= len(ti.Methods) {
					continue
				}
				params := ti.Methods[ev.Name].Params
				src := u.Arena.Fields(ev.Args)
				args := make([]reasonr.Value, len(params))
				for j := range params {
					if j < len(src) && params[j].Personal == nil {
						args[j] = an.a.Copy(u.Arena, src[j])
					}
				}
				an.rows = append(an.rows, reasonr.AggRow{Type: ee.Type, Event: ev.Name, ID: id, At: u.At, Position: int64(u.Position), Seq: int(ev.Seq), Args: args, By: u.By})
			}
		}
		an.applied = u.Position
		an.mu.Unlock()
	}
	return nil
}

// Aggregate runs an aggregate search over a tenant's rows.
func (x *Analytics) Aggregate(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, spec *reasonr.AggSpec) (reasonr.AggRows, error) {
	sc, err := x.catalog.Schema(tenant)
	if err != nil {
		return reasonr.AggRows{}, err
	}
	an := x.tenant(tenant)
	an.mu.RLock()
	defer an.mu.RUnlock()
	visible, err := x.visible(ctx, tenant, a, an.a, spec)
	if err != nil {
		return reasonr.AggRows{}, err
	}
	var failed error
	each := func(yield func(*reasonr.AggRow) bool) {
		for i := range an.rows {
			ok, err := visible(&an.rows[i])
			if err != nil {
				failed = err
				return
			}
			if ok && !yield(&an.rows[i]) {
				return
			}
		}
	}
	var rows reasonr.AggRows
	if spec.Rollup != "" {
		r, rerr := x.rollup(ctx, tenant, spec.Rollup)
		if rerr != nil {
			return reasonr.AggRows{}, rerr
		}
		rows, err = reasonr.AggregateRollup(a, sc, r, spec, an.a, each)
	} else {
		rows, err = reasonr.AggregateRows(a, sc, spec, an.a, each)
	}
	if failed != nil {
		return reasonr.AggRows{}, failed
	}
	return rows, err
}

// visible tells the rows of the entities a caller's scopes let it see, by
// their current fields (decision D8): each entity read once.
func (x *Analytics) visible(ctx context.Context, tenant port.Tenant, a, ra *reasonr.Arena, spec *reasonr.AggSpec) (func(*reasonr.AggRow) (bool, error), error) {
	sc := spec.Scope
	if sc == nil {
		return func(*reasonr.AggRow) (bool, error) { return true, nil }, nil
	}
	if sc.Deny {
		return func(*reasonr.AggRow) (bool, error) { return false, nil }, nil
	}
	if x.reader == nil {
		return nil, errors.New("analytics: no store of the entities to apply the caller's scopes")
	}
	seen := map[string]bool{}
	la := reasonr.NewArena()
	return func(r *reasonr.AggRow) (bool, error) {
		if r.Type != spec.Type {
			return false, nil // another type's row: the search reads none of them
		}
		key := idKey(ra, r.ID)
		if ok, done := seen[key]; done {
			return ok, nil
		}
		la.Reset()
		id := la.Copy(ra, r.ID)
		state, _, exists, err := x.reader.Load(ctx, tenant, la, spec.Type, id)
		if err != nil {
			return false, err
		}
		ok := exists && storekit.Matches(la, state.Value(), id, a, sc.Conds)
		if ok && sc.Any != nil {
			any := false
			for _, g := range sc.Any {
				if storekit.Matches(la, state.Value(), id, a, g) {
					any = true
					break
				}
			}
			ok = any
		}
		seen[key] = ok
		return ok, nil
	}, nil
}

// rollup is a tenant's program's rollup: the reference makes its groups
// anew from the rows at each read.
func (x *Analytics) rollup(ctx context.Context, tenant port.Tenant, name string) (*reasonr.RollupSpec, error) {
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
		return nil, errors.New("analytics: the program has no rollups")
	}
	rs, err := rr.Rollups(ctx, reasonr.NewArena())
	if err != nil {
		return nil, err
	}
	for i := range rs {
		if rs[i].Name == name {
			return &rs[i], nil
		}
	}
	return nil, fmt.Errorf("analytics: no rollup %s", name)
}

// idKey is an identifier's key in a map.
func idKey(a *reasonr.Arena, id reasonr.Value) string {
	v := a.Unbox(id, 0)
	if v.Kind == reasonr.KindString {
		return "s" + a.Text(v)
	}
	return fmt.Sprintf("%d:%d:%d", v.Kind, v.Lo, v.Hi)
}

// AggregateStream runs a stream's search: the reference computes every
// group, then passes them one by one. The groups go into the spec's arena:
// its values — the query's arguments — are read while they are computed.
func (x *Analytics) AggregateStream(ctx context.Context, tenant port.Tenant, sa *reasonr.Arena, spec *reasonr.AggSpec, fn func(a *reasonr.Arena, group reasonr.Value) error) error {
	rows, err := x.Aggregate(ctx, tenant, sa, spec)
	if err != nil {
		return err
	}
	for _, g := range sa.Elems(rows.Groups) {
		if err := fn(sa, g); err != nil {
			return err
		}
	}
	return nil
}

var _ kind.Analytics = (*Analytics)(nil)

// AppendRows keeps the analytics rows of the store's own units (a main
// store in memory keeps them too).
func (s *Store) AppendRows(ctx context.Context, units []kind.CommittedUnit) error {
	return s.analyticsStore().AppendRows(ctx, units)
}

// UseReader sets the store of the entities the callers' scopes read.
func (s *Store) UseReader(r kind.Reader) { s.analyticsStore().UseReader(r) }

// AggregateStream runs a stream's search over the store's analytics rows.
func (s *Store) AggregateStream(ctx context.Context, tenant port.Tenant, sa *reasonr.Arena, spec *reasonr.AggSpec, fn func(a *reasonr.Arena, group reasonr.Value) error) error {
	return s.analyticsStore().AggregateStream(ctx, tenant, sa, spec, fn)
}

// Aggregate runs an aggregate search over the store's analytics rows.
func (s *Store) Aggregate(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, spec *reasonr.AggSpec) (reasonr.AggRows, error) {
	return s.analyticsStore().Aggregate(ctx, tenant, a, spec)
}

func (s *Store) analyticsStore() *Analytics {
	s.analyticsOnce.Do(func() {
		s.analytics = NewAnalytics(s.catalog)
		s.analytics.UseReader(s)
	})
	return s.analytics
}

// streamAnalytics is the analytics of an engine without an effect stream
// (the memory engine of tests): an aggregate search first appends the
// rows of the outbox entries it has not read.
type streamAnalytics struct {
	an     kind.Analytics
	source kind.EffectSource
	mu     sync.Mutex
	read   port.Position
}

func (l *streamAnalytics) Aggregate(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, spec *reasonr.AggSpec) (reasonr.AggRows, error) {
	if err := l.catchUp(ctx); err != nil {
		return reasonr.AggRows{}, err
	}
	return l.an.Aggregate(ctx, tenant, a, spec)
}

func (l *streamAnalytics) AggregateStream(ctx context.Context, tenant port.Tenant, sa *reasonr.Arena, spec *reasonr.AggSpec, fn func(a *reasonr.Arena, group reasonr.Value) error) error {
	if err := l.catchUp(ctx); err != nil {
		return err
	}
	return l.an.AggregateStream(ctx, tenant, sa, spec, fn)
}

func (l *streamAnalytics) Reached(context.Context, port.Tenant, port.Position) (bool, error) {
	return true, nil // Aggregate reads the outbox up to its end first
}

func (l *streamAnalytics) catchUp(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for {
		units, err := l.source.Read(ctx, l.read, 512)
		if err != nil || len(units) == 0 {
			return err
		}
		if err := l.an.AppendRows(ctx, units); err != nil {
			return err
		}
		l.read = units[len(units)-1].Position
	}
}

// ReplaceRows takes a tenant's rows anew (reasonrd analytics rebuild).
func (x *Analytics) ReplaceRows(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, events []kind.AnalyticsEvent, upto port.Position) error {
	sc, err := x.catalog.Schema(tenant)
	if err != nil {
		return err
	}
	an := &analytics{a: reasonr.NewArena(), applied: upto}
	for _, ev := range events {
		ti := sc.Type(ev.Type)
		if ti == nil || int(ev.Event) >= len(ti.Methods) {
			continue
		}
		params := ti.Methods[ev.Event].Params
		src := a.Fields(ev.Args)
		args := make([]reasonr.Value, len(params))
		for j := range params {
			if j < len(src) && params[j].Personal == nil {
				args[j] = an.a.Copy(a, src[j])
			}
		}
		an.rows = append(an.rows, reasonr.AggRow{Type: ev.Type, Event: ev.Event, ID: an.a.Copy(a, ev.ID), At: ev.At, Position: int64(ev.Position), Seq: ev.Seq, Args: args, By: ev.By})
	}
	x.mu.Lock()
	x.tenants[tenant] = an
	x.mu.Unlock()
	return nil
}

// ReplaceRows takes the store's analytics rows of a tenant anew.
func (s *Store) ReplaceRows(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, events []kind.AnalyticsEvent, upto port.Position) error {
	return s.analyticsStore().ReplaceRows(ctx, tenant, a, events, upto)
}

// OwnAnalytics is a backend that keeps its analytics itself (a row store
// over an analytics store): the tests' searches read them there.
type OwnAnalytics interface {
	OwnAnalytics() kind.Analytics
}

func newStreamAnalytics(c kind.Catalog, store Backend) *streamAnalytics {
	if o, ok := store.(OwnAnalytics); ok {
		if an := o.OwnAnalytics(); an != nil {
			return &streamAnalytics{an: an, source: store}
		}
	}
	an := NewAnalytics(c)
	an.UseReader(store)
	return &streamAnalytics{an: an, source: store}
}
