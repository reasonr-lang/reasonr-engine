package host

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/rows"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// contextMain is the main store of bounded contexts with stores of their
// own (contexts.<C>.main, compiler plan 0050): a context's records, timers,
// outbox, sequences and responses by key are in its store, the others' in
// the default one (state:'s, or the tenants' router). A call goes to the
// store of its type's context; a unit of work, to the store of the context
// it changes — the kernel keeps a unit within one store (Unit.Context); the
// timers are leased from every store. A context moved (reasonrd context
// move, C5) is refused by the store it left with the store it went to: a
// commit goes there at once, and the fences every store keeps are read
// again each second, so the reads follow.
type contextMain struct {
	def     kind.UnitStore
	defName string
	byName  map[string]kind.UnitStore // the stores contexts are in or move to, the default one too
	config  map[string]string         // by context, its store's name (contexts.<C>.main)
	catalog kind.Catalog
	// index numbers the stores from 1 (the default one is 0), by name: a
	// position a store gives carries its number in its high bits
	// (StoreBits), so a client's read-your-writes position names the
	// stream it waits on. Every process names the same stores.
	index map[kind.UnitStore]int
	order []kind.UnitStore // by number - 1
	names []string         // the stores' names, by number - 1

	mu     sync.RWMutex
	fences map[string]map[string]string // by store, the contexts it refuses and where they went
	stop   context.CancelFunc
}

var (
	_ kind.UnitStore       = (*contextMain)(nil)
	_ kind.TimerSource     = (*contextMain)(nil)
	_ kind.History         = (*contextMain)(nil)
	_ kind.HistoryImporter = (*contextMain)(nil)
	_ kind.StateTransfer   = (*contextMain)(nil)
	_ kind.ContextTransfer = (*contextMain)(nil)
	_ kind.EntitySink      = (*contextMain)(nil)
)

// newContextMain is the router of the contexts' stores: def is the default
// store (named defName), stores the others by name, config each context's.
func newContextMain(def kind.UnitStore, defName string, stores map[string]kind.UnitStore, config map[string]string, catalog kind.Catalog, log *slog.Logger) *contextMain {
	m := &contextMain{def: def, defName: defName, byName: map[string]kind.UnitStore{defName: def}, config: map[string]string{},
		catalog: catalog, index: map[kind.UnitStore]int{}, fences: map[string]map[string]string{}}
	for name, st := range stores {
		if name != defName {
			m.byName[name] = st
			m.names = append(m.names, name)
		}
	}
	sort.Strings(m.names)
	for _, name := range m.names {
		st := m.byName[name]
		m.order = append(m.order, st)
		m.index[st] = len(m.order)
	}
	for cx, name := range config {
		if name != "" && m.byName[name] != nil {
			m.config[cx] = name
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.stop = cancel
	_ = m.refresh(ctx)
	go func() {
		t := time.NewTicker(FenceRefresh)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := m.refresh(ctx); err != nil && ctx.Err() == nil && log != nil {
					log.Warn("the contexts' stores' fences are not read", "error", err)
				}
			}
		}
	}()
	return m
}

// Close stops reading the fences.
func (m *contextMain) Close() error {
	m.stop()
	return nil
}

// refresh reads the contexts' fences of every store.
func (m *contextMain) refresh(ctx context.Context) error {
	fences := map[string]map[string]string{}
	var errs []error
	for name, st := range m.byName {
		tp, ok := rows.As[port.TenantPlacement](st)
		if !ok {
			continue
		}
		f, err := tp.Fenced(ctx)
		if err != nil {
			errs = append(errs, err)
			m.mu.RLock()
			fences[name] = m.fences[name] // kept until the store answers
			m.mu.RUnlock()
			continue
		}
		for t, to := range f {
			if cx, ok := port.FencedContext(t); ok {
				if fences[name] == nil {
					fences[name] = map[string]string{}
				}
				fences[name][cx] = to
			}
		}
	}
	m.mu.Lock()
	m.fences = fences
	m.mu.Unlock()
	return errors.Join(errs...)
}

// Place is the name of a context's store: the configured one, then the
// stores it moved to.
func (m *contextMain) Place(cx string) string {
	name := m.defName
	if n, ok := m.config[cx]; ok {
		name = n
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for range len(m.byName) {
		to, ok := m.fences[name][cx]
		if !ok || to == "" || m.byName[to] == nil {
			break
		}
		name = to
	}
	return name
}

// configured is the name of a context's store by the configuration.
func (m *contextMain) configured(cx string) string {
	if n, ok := m.config[cx]; ok {
		return n
	}
	return m.defName
}

// moved records that the store from refused a context gone to the store to.
func (m *contextMain) moved(from, cx, to string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := map[string]string{}
	for k, v := range m.fences[from] {
		f[k] = v
	}
	f[cx] = to
	m.fences[from] = f
}

// contextWrite runs a write of context cx on its store; refused by a store
// the context left, it runs on the store it went to. Refused for another
// context it changes, gone elsewhere, the write is unavailable for now: the
// call is made again, its reactions grouped by the stores as they are now.
func contextWrite[T any](m *contextMain, cx string, only bool, f func(kind.UnitStore) (T, error)) (T, error) {
	name := m.Place(cx)
	for range len(m.byName) + 1 {
		v, err := f(m.byName[name])
		var mv *port.TenantMoved
		if err == nil || !errors.As(err, &mv) || mv.To == "" || m.byName[mv.To] == nil || mv.To == name {
			return v, err
		}
		other, ok := port.FencedContext(mv.Tenant)
		if !ok {
			return v, err
		}
		m.moved(name, other, mv.To)
		if other != cx || !only {
			return v, fmt.Errorf("%w: %v", port.ErrUnavailable, err)
		}
		name = mv.To
	}
	var zero T
	return zero, errors.New("contexts' stores: the moves of " + cx + " go round")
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
	if cx == "" {
		return m.def
	}
	return m.byName[m.Place(cx)]
}

// of is the store of a type's records.
func (m *contextMain) of(t port.Tenant, typ reasonr.TypeRef) kind.UnitStore {
	return m.byContext(m.contextOf(t, typ))
}

// all are the stores, the default one first.
func (m *contextMain) all() []kind.UnitStore {
	return append([]kind.UnitStore{m.def}, m.order...)
}

func (m *contextMain) Load(ctx context.Context, t port.Tenant, a *reasonr.Arena, typ reasonr.TypeRef, id reasonr.Value) (reasonr.Record, uint64, bool, error) {
	return m.of(t, typ).Load(ctx, t, a, typ, id)
}

// LoadMany loads records through each bounded context's store
// (kind.BatchReader): a batch per store, the answer in the keys' order.
func (m *contextMain) LoadMany(ctx context.Context, t port.Tenant, a *reasonr.Arena, keys []kind.EntityState) ([]kind.EntityState, error) {
	var stores []kind.UnitStore
	byStore := map[kind.UnitStore][]int{}
	for i, k := range keys {
		s := m.of(t, k.Type)
		if _, ok := byStore[s]; !ok {
			stores = append(stores, s)
		}
		byStore[s] = append(byStore[s], i)
	}
	if len(stores) == 1 {
		return kind.LoadMany(ctx, stores[0], t, a, keys)
	}
	found := make([]*kind.EntityState, len(keys))
	for _, s := range stores {
		idx := byStore[s]
		part := make([]kind.EntityState, len(idx))
		for j, i := range idx {
			part[j] = keys[i]
		}
		got, err := kind.LoadMany(ctx, s, t, a, part)
		if err != nil {
			return nil, err
		}
		r := 0
		for j, i := range idx {
			if r < len(got) && got[r].Type == part[j].Type && reasonr.Equal(a, got[r].ID, a, part[j].ID) {
				found[i] = &got[r]
				r++
			}
		}
	}
	out := make([]kind.EntityState, 0, len(keys))
	for _, f := range found {
		if f != nil {
			out = append(out, *f)
		}
	}
	return out, nil
}

func (m *contextMain) Find(ctx context.Context, t port.Tenant, a *reasonr.Arena, q *reasonr.FindSpec) (reasonr.Rows, error) {
	return m.of(t, q.Type).Find(ctx, t, a, q)
}

func (m *contextMain) NextSequence(ctx context.Context, t port.Tenant, typ reasonr.TypeRef, n int) (int64, error) {
	return contextWrite(m, m.contextOf(t, typ), true, func(s kind.UnitStore) (int64, error) { return s.NextSequence(ctx, t, typ, n) })
}

// unitContext is the bounded context a unit of work commits in: the one it
// changes, else the one the kernel named.
func (m *contextMain) unitContext(t port.Tenant, u *kind.Unit) (string, []string, error) {
	cx, seen := u.Context, false
	var touched []string
	note := func(typ reasonr.TypeRef) error {
		c := m.contextOf(t, typ)
		if c != "" && !slices.Contains(touched, c) {
			touched = append(touched, c)
		}
		if !seen {
			cx, seen = c, true
			return nil
		}
		if m.byContext(c) != m.byContext(cx) {
			if m.configured(c) == m.configured(cx) {
				// One of them moved since the kernel grouped the unit: the
				// call is made again, grouped as the stores are now.
				return fmt.Errorf("%w: a unit of work changes %s and %s, and one moved to another main store meanwhile", port.ErrUnavailable, cx, c)
			}
			return fmt.Errorf("a unit of work changes %s and %s, whose main stores differ (compiler plan 0050)", cx, c)
		}
		return nil
	}
	if w := u.Work; w != nil {
		for i := range w.Entities {
			if err := note(w.Entities[i].Type); err != nil {
				return "", nil, err
			}
		}
		for i := range w.Timers {
			if w.Timers[i].Entity != 0 {
				if err := note(w.Timers[i].Entity); err != nil {
					return "", nil, err
				}
			}
		}
	}
	for i := range u.Projections {
		if err := note(u.Projections[i].Projection); err != nil {
			return "", nil, err
		}
	}
	return cx, touched, nil
}

func (m *contextMain) Commit(ctx context.Context, t port.Tenant, u *kind.Unit) (port.Position, error) {
	cx, touched, err := m.unitContext(t, u)
	if err != nil {
		return 0, err
	}
	u.Fences = touched // the store refuses a unit of a context it holds
	var at kind.UnitStore
	pos, err := contextWrite(m, cx, len(touched) <= 1, func(s kind.UnitStore) (port.Position, error) {
		at = s
		return s.Commit(ctx, t, u)
	})
	if err != nil || pos == 0 {
		return pos, err
	}
	return kind.StorePosition(m.index[at], pos), nil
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

// ImportHistory archives each event of an imported history in the store of
// its type's context.
func (m *contextMain) ImportHistory(ctx context.Context, t port.Tenant, a *reasonr.Arena, events []kind.ImportedEvent) error {
	var stores []kind.UnitStore
	by := map[kind.UnitStore][]kind.ImportedEvent{}
	for _, ev := range events {
		s := m.of(t, ev.Type)
		if by[s] == nil {
			stores = append(stores, s)
		}
		by[s] = append(by[s], ev)
	}
	for _, s := range stores {
		h, ok := s.(kind.HistoryImporter)
		if !ok {
			return errors.New("a context's main store keeps no imported history")
		}
		if err := h.ImportHistory(ctx, t, a, by[s]); err != nil {
			return err
		}
	}
	return nil
}

// ExportHistory passes the tenant's events of every store: each store's
// archive, then its own events by position.
func (m *contextMain) ExportHistory(ctx context.Context, t port.Tenant, fn func(port.EventRecord) error) error {
	for _, s := range m.all() {
		h, ok := s.(kind.HistoryImporter)
		if !ok {
			return errors.New("a context's main store keeps no history to export")
		}
		if err := h.ExportHistory(ctx, t, fn); err != nil {
			return err
		}
	}
	return nil
}

// Lease leases the fired timers of every store: a timer of a context that
// left the store it is in is not run there — its copy runs in the store
// the context went to.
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
		for _, l := range leased {
			if l.Entity == 0 || m.of(l.Tenant, l.Entity) == s {
				out = append(out, l)
			}
		}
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
