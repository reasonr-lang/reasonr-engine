package host

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	reasonr "github.com/tycheg/reasonr-compiler"

	"github.com/tycheg/reasonr-engine/kind"
	"github.com/tycheg/reasonr-engine/port"
)

// contextMain is the main store of bounded contexts with stores of their
// own (contexts.<C>.main, compiler plan 0050): a context's records, timers,
// outbox, sequences and responses by key are in its store, the others' in
// the default one (state:'s, or the tenants' router). A call goes to the
// store of its type's context; a unit of work, to the store of the context
// it changes — the kernel keeps a unit within one store (Unit.Context); the
// timers are leased from every store.
type contextMain struct {
	def     kind.UnitStore
	stores  map[string]kind.UnitStore // by context
	names   []string                  // the contexts with stores, sorted
	catalog kind.Catalog
	// index numbers the stores from 1 (the default one is 0): a position
	// a store gives carries its number in its high bits (StoreBits), so a
	// client's read-your-writes position names the stream it waits on.
	index map[kind.UnitStore]int
	order []kind.UnitStore // by number - 1
}

var (
	_ kind.UnitStore       = (*contextMain)(nil)
	_ kind.TimerSource     = (*contextMain)(nil)
	_ kind.History         = (*contextMain)(nil)
	_ kind.StateTransfer   = (*contextMain)(nil)
	_ kind.ContextTransfer = (*contextMain)(nil)
	_ kind.EntitySink      = (*contextMain)(nil)
)

func newContextMain(def kind.UnitStore, stores map[string]kind.UnitStore, catalog kind.Catalog) *contextMain {
	m := &contextMain{def: def, stores: stores, catalog: catalog, index: map[kind.UnitStore]int{}}
	for c := range stores {
		m.names = append(m.names, c)
	}
	sort.Strings(m.names)
	for _, c := range m.names {
		if s := stores[c]; m.index[s] == 0 {
			m.order = append(m.order, s)
			m.index[s] = len(m.order)
		}
	}
	return m
}

// contextOf is the bounded context of a type of the tenant's schema: the
// first part of its name; "" — outside any.
func (m *contextMain) contextOf(t port.Tenant, typ reasonr.TypeRef) string {
	s, err := m.catalog.Schema(t)
	if err != nil {
		return ""
	}
	ti := s.Type(typ)
	if ti == nil {
		return ""
	}
	cx, _, ok := strings.Cut(ti.Name, ".")
	if !ok {
		return ""
	}
	return cx
}

// byContext is the store of a bounded context.
func (m *contextMain) byContext(cx string) kind.UnitStore {
	if s, ok := m.stores[cx]; ok {
		return s
	}
	return m.def
}

// of is the store of a type's records.
func (m *contextMain) of(t port.Tenant, typ reasonr.TypeRef) kind.UnitStore {
	return m.byContext(m.contextOf(t, typ))
}

// all are the stores, the default one first.
func (m *contextMain) all() []kind.UnitStore {
	out := []kind.UnitStore{m.def}
	for _, c := range m.names {
		out = append(out, m.stores[c])
	}
	return out
}

func (m *contextMain) Load(ctx context.Context, t port.Tenant, a *reasonr.Arena, typ reasonr.TypeRef, id reasonr.Value) (reasonr.Record, uint64, bool, error) {
	return m.of(t, typ).Load(ctx, t, a, typ, id)
}

func (m *contextMain) Find(ctx context.Context, t port.Tenant, a *reasonr.Arena, q *reasonr.FindSpec) (reasonr.Rows, error) {
	return m.of(t, q.Type).Find(ctx, t, a, q)
}

func (m *contextMain) NextSequence(ctx context.Context, t port.Tenant, typ reasonr.TypeRef, n int) (int64, error) {
	return m.of(t, typ).NextSequence(ctx, t, typ, n)
}

// unitContext is the bounded context a unit of work commits in: the one it
// changes, else the one the kernel named.
func (m *contextMain) unitContext(t port.Tenant, u *kind.Unit) (string, error) {
	cx, seen := u.Context, false
	note := func(typ reasonr.TypeRef) error {
		c := m.contextOf(t, typ)
		if !seen {
			cx, seen = c, true
			return nil
		}
		if m.byContext(c) != m.byContext(cx) {
			return fmt.Errorf("a unit of work changes %s and %s, whose main stores differ (compiler plan 0050)", cx, c)
		}
		return nil
	}
	if w := u.Work; w != nil {
		for i := range w.Entities {
			if err := note(w.Entities[i].Type); err != nil {
				return "", err
			}
		}
		for i := range w.Timers {
			if w.Timers[i].Entity != 0 {
				if err := note(w.Timers[i].Entity); err != nil {
					return "", err
				}
			}
		}
	}
	for i := range u.Projections {
		if err := note(u.Projections[i].Projection); err != nil {
			return "", err
		}
	}
	return cx, nil
}

func (m *contextMain) Commit(ctx context.Context, t port.Tenant, u *kind.Unit) (port.Position, error) {
	cx, err := m.unitContext(t, u)
	if err != nil {
		return 0, err
	}
	s := m.byContext(cx)
	pos, err := s.Commit(ctx, t, u)
	if err != nil || pos == 0 {
		return pos, err
	}
	return kind.StorePosition(m.index[s], pos), nil
}

var _ kind.StoreStreams = (*contextMain)(nil)

// StoreStreams are the effect streams by store number: the default
// store's (nil when it has none), then the contexts' own.
func (m *contextMain) StoreStreams() []kind.EffectSource {
	src, _ := m.def.(kind.EffectSource)
	out := []kind.EffectSource{src}
	for _, s := range m.order {
		src, _ := s.(kind.EffectSource)
		out = append(out, src)
	}
	return out
}

// Read reads the default store's effect stream (kind.EffectSource); the
// contexts' own are StoreStreams.
func (m *contextMain) Read(ctx context.Context, from port.Position, limit int) ([]kind.CommittedUnit, error) {
	src, ok := m.def.(kind.EffectSource)
	if !ok {
		return nil, errors.New("the main store has no effect stream")
	}
	return src.Read(ctx, from, limit)
}

// Wait waits on the default store's effect stream.
func (m *contextMain) Wait(ctx context.Context, after port.Position) error {
	src, ok := m.def.(kind.EffectSource)
	if !ok {
		return errors.New("the main store has no effect stream")
	}
	return src.Wait(ctx, after)
}

// storeAt is the store of a position's number: 0 — the default one.
func (m *contextMain) storeAt(i int) kind.UnitStore {
	if i <= 0 || i > len(m.order) {
		return m.def
	}
	return m.order[i-1]
}

// Remembered reads a response by key in the store of the context the
// kernel names (kind.WithContext); a key of the default store otherwise.
func (m *contextMain) Remembered(ctx context.Context, t port.Tenant, key string, now time.Time, a *reasonr.Arena) (*kind.CommandResult, error) {
	return m.byContext(kind.ContextOf(ctx)).Remembered(ctx, t, key, now, a)
}

// Capabilities are the default store's: a context's own store is of its kind.
func (m *contextMain) Capabilities() port.Capabilities { return m.def.Capabilities() }

func (m *contextMain) History(ctx context.Context, t port.Tenant, a *reasonr.Arena, typ reasonr.TypeRef, id reasonr.Value, size int, cursor string) ([]reasonr.HistoryEntry, string, error) {
	h, ok := m.of(t, typ).(kind.History)
	if !ok {
		return nil, "", errors.New("the main store keeps no histories")
	}
	return h.History(ctx, t, a, typ, id, size, cursor)
}

// Lease leases the fired timers of every store.
func (m *contextMain) Lease(ctx context.Context, req port.LeaseRequest) ([]kind.LeasedTimer, error) {
	var out []kind.LeasedTimer
	for _, s := range m.all() {
		ts, ok := s.(kind.TimerSource)
		if !ok {
			continue
		}
		leased, err := ts.Lease(ctx, req)
		if err != nil {
			return out, err
		}
		out = append(out, leased...)
	}
	return out, nil
}

func (m *contextMain) Retry(ctx context.Context, t *kind.LeasedTimer, at time.Time) error {
	if ts, ok := m.of(t.Tenant, t.Entity).(kind.TimerSource); ok {
		return ts.Retry(ctx, t, at)
	}
	return nil
}

func (m *contextMain) Dead(ctx context.Context, t *kind.LeasedTimer, reason string) error {
	if ts, ok := m.of(t.Tenant, t.Entity).(kind.TimerSource); ok {
		return ts.Dead(ctx, t, reason)
	}
	return nil
}

// ExportState is every store's timers and sequences.
func (m *contextMain) ExportState(ctx context.Context, t port.Tenant, a *reasonr.Arena) (kind.EngineState, error) {
	out := kind.EngineState{Sequences: map[reasonr.TypeRef]int64{}}
	for _, s := range m.all() {
		tr, ok := s.(kind.StateTransfer)
		if !ok {
			continue
		}
		st, err := tr.ExportState(ctx, t, a)
		if err != nil {
			return out, err
		}
		out.Timers = append(out.Timers, st.Timers...)
		for typ, n := range st.Sequences {
			if m.of(t, typ) == s {
				out.Sequences[typ] = n
			}
		}
	}
	return out, nil
}

// ImportSequences raises each type's counter in its context's store.
func (m *contextMain) ImportSequences(ctx context.Context, t port.Tenant, seqs map[reasonr.TypeRef]int64) error {
	by := map[kind.UnitStore]map[reasonr.TypeRef]int64{}
	for typ, n := range seqs {
		s := m.of(t, typ)
		if by[s] == nil {
			by[s] = map[reasonr.TypeRef]int64{}
		}
		by[s][typ] = n
	}
	for s, part := range by {
		tr, ok := s.(kind.StateTransfer)
		if !ok {
			return errors.New("the main store takes no sequence counters")
		}
		if err := tr.ImportSequences(ctx, t, part); err != nil {
			return err
		}
	}
	return nil
}

func (m *contextMain) ClearTimers(ctx context.Context, t port.Tenant) error {
	for _, s := range m.all() {
		if tr, ok := s.(kind.StateTransfer); ok {
			if err := tr.ClearTimers(ctx, t); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *contextMain) ExportKeys(ctx context.Context, t port.Tenant, now time.Time) ([]kind.KeyedResponse, error) {
	var out []kind.KeyedResponse
	for _, s := range m.all() {
		if ct, ok := s.(kind.ContextTransfer); ok {
			keys, err := ct.ExportKeys(ctx, t, now)
			if err != nil {
				return out, err
			}
			out = append(out, keys...)
		}
	}
	return out, nil
}

func (m *contextMain) ImportKeys(ctx context.Context, t port.Tenant, keys []kind.KeyedResponse) error {
	ct, ok := m.def.(kind.ContextTransfer)
	if !ok {
		return errors.New("the main store takes no responses by key")
	}
	return ct.ImportKeys(ctx, t, keys)
}

func (m *contextMain) DropTypes(ctx context.Context, t port.Tenant, types []reasonr.TypeRef) error {
	by := map[kind.UnitStore][]reasonr.TypeRef{}
	for _, typ := range types {
		s := m.of(t, typ)
		by[s] = append(by[s], typ)
	}
	for s, part := range by {
		ct, ok := s.(kind.ContextTransfer)
		if !ok {
			return errors.New("the main store drops no types")
		}
		if err := ct.DropTypes(ctx, t, part); err != nil {
			return err
		}
	}
	return nil
}

// PutEntities writes each record in its context's store.
func (m *contextMain) PutEntities(ctx context.Context, t port.Tenant, a *reasonr.Arena, rs []kind.EntityState) error {
	by := map[kind.UnitStore][]kind.EntityState{}
	for _, r := range rs {
		s := m.of(t, r.Type)
		by[s] = append(by[s], r)
	}
	for s, part := range by {
		sink, ok := s.(kind.EntitySink)
		if !ok {
			return errors.New("the main store writes no entities")
		}
		if err := sink.PutEntities(ctx, t, a, part); err != nil {
			return err
		}
	}
	return nil
}

// DropTenant drops a tenant's data from every store (an ephemeral tenant).
func (m *contextMain) DropTenant(ctx context.Context, t port.Tenant) error {
	for _, s := range m.all() {
		if d, ok := s.(interface {
			DropTenant(ctx context.Context, tenant port.Tenant) error
		}); ok {
			if err := d.DropTenant(ctx, t); err != nil {
				return err
			}
		}
	}
	return nil
}
