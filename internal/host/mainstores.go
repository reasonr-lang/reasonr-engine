package host

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	reasonr "github.com/tycheg/reasonr-compiler"
	"github.com/tycheg/reasonr-engine/internal/rows"
	"github.com/tycheg/reasonr-engine/kind"
	"github.com/tycheg/reasonr-engine/port"
)

// tenantMain is the main store of tenants placed apart (compiler plan
// 0047, A8): a tenant named in tenants.<t>.main keeps its tables, timers,
// outbox, keys and sequences in a store of its own — a large client's
// cluster — and the others in the store of state:. A call goes to its
// tenant's store; the timers are leased from every store. A tenant moved
// (reasonrd tenant move) is refused by the store it left with the store it
// went to: a commit goes there at once, and the fences every store keeps
// are read again each second, so the reads follow.
type tenantMain struct {
	def    string
	stores map[string]kind.UnitStore
	names  []string // def first, then by name
	config map[port.Tenant]string
	log    *slog.Logger

	mu     sync.RWMutex
	fences map[string]map[port.Tenant]string // by store, the tenants it refuses and where they went
	stop   context.CancelFunc
}

// FenceRefresh is how often the stores' fences are read again.
var FenceRefresh = time.Second

func newTenantMain(def string, stores map[string]kind.UnitStore, config map[string]string, log *slog.Logger) *tenantMain {
	m := &tenantMain{def: def, stores: stores, config: map[port.Tenant]string{}, log: log, fences: map[string]map[port.Tenant]string{}}
	for t, name := range config {
		m.config[port.Tenant(t)] = name
	}
	for name := range stores {
		if name != def {
			m.names = append(m.names, name)
		}
	}
	sort.Strings(m.names)
	m.names = append([]string{def}, m.names...)
	ctx, cancel := context.WithCancel(context.Background())
	m.stop = cancel
	// Before a store's schema is made (the first start) it has no fences.
	_ = m.refresh(ctx)
	go func() {
		t := time.NewTicker(FenceRefresh)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := m.refresh(ctx); err != nil && ctx.Err() == nil {
					log.Warn("the main stores' fences are not read", "error", err)
				}
			}
		}
	}()
	return m
}

// Close stops reading the fences.
func (m *tenantMain) Close() error {
	m.stop()
	return nil
}

// refresh reads every store's fences.
func (m *tenantMain) refresh(ctx context.Context) error {
	fences := map[string]map[port.Tenant]string{}
	var errs []error
	for _, name := range m.names {
		tp, ok := rows.As[port.TenantPlacement](m.stores[name])
		if !ok {
			continue
		}
		f, err := tp.Fenced(ctx)
		if err != nil {
			errs = append(errs, err)
			m.mu.RLock()
			f = m.fences[name] // kept until the store answers
			m.mu.RUnlock()
		}
		fences[name] = f
	}
	m.mu.Lock()
	m.fences = fences
	m.mu.Unlock()
	return errors.Join(errs...)
}

// Place is the name of a tenant's main store: the configured one, then
// the stores it moved to.
func (m *tenantMain) Place(t port.Tenant) string {
	name := m.def
	if n, ok := m.config[t]; ok {
		name = n
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for range m.names {
		to, ok := m.fences[name][t]
		if !ok || to == "" || m.stores[to] == nil {
			break
		}
		name = to
	}
	return name
}

// For is a tenant's main store.
func (m *tenantMain) For(t port.Tenant) kind.UnitStore { return m.stores[m.Place(t)] }

// moved records that the store from refused a tenant gone to the store to.
func (m *tenantMain) moved(from string, t port.Tenant, to string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.fences[from]
	if f == nil {
		f = map[port.Tenant]string{}
	} else {
		f = maps(f)
	}
	f[t] = to
	m.fences[from] = f
}

func maps(f map[port.Tenant]string) map[port.Tenant]string {
	out := make(map[port.Tenant]string, len(f)+1)
	for k, v := range f {
		out[k] = v
	}
	return out
}

// write runs a write on the tenant's store; refused by a store the tenant
// left, it runs on the store it went to.
func write[T any](m *tenantMain, t port.Tenant, f func(kind.UnitStore) (T, error)) (T, error) {
	name := m.Place(t)
	for range len(m.names) + 1 {
		v, err := f(m.stores[name])
		to, held := port.MovedTo(err)
		if err == nil || held || to == "" || m.stores[to] == nil || to == name {
			return v, err
		}
		m.moved(name, t, to)
		name = to
	}
	var zero T
	return zero, errors.New("main stores: the tenant " + string(t) + "'s moves go round")
}

var (
	_ kind.UnitStore       = (*tenantMain)(nil)
	_ kind.History         = (*tenantMain)(nil)
	_ kind.HistoryImporter = (*tenantMain)(nil)
	_ kind.TimerSource     = (*tenantMain)(nil)
	_ kind.StateTransfer   = (*tenantMain)(nil)
	_ kind.ContextTransfer = (*tenantMain)(nil)
	_ kind.EntitySink      = (*tenantMain)(nil)
)

func (m *tenantMain) Load(ctx context.Context, t port.Tenant, a *reasonr.Arena, typ reasonr.TypeRef, id reasonr.Value) (reasonr.Record, uint64, bool, error) {
	return m.For(t).Load(ctx, t, a, typ, id)
}

func (m *tenantMain) Find(ctx context.Context, t port.Tenant, a *reasonr.Arena, q *reasonr.FindSpec) (reasonr.Rows, error) {
	return m.For(t).Find(ctx, t, a, q)
}

func (m *tenantMain) NextSequence(ctx context.Context, t port.Tenant, typ reasonr.TypeRef, n int) (int64, error) {
	return write(m, t, func(s kind.UnitStore) (int64, error) { return s.NextSequence(ctx, t, typ, n) })
}

func (m *tenantMain) Commit(ctx context.Context, t port.Tenant, u *kind.Unit) (port.Position, error) {
	return write(m, t, func(s kind.UnitStore) (port.Position, error) { return s.Commit(ctx, t, u) })
}

func (m *tenantMain) Remembered(ctx context.Context, t port.Tenant, key string, now time.Time, a *reasonr.Arena) (*kind.CommandResult, error) {
	return m.For(t).Remembered(ctx, t, key, now, a)
}

// Capabilities are the state store's: a tenant's own store is of its kind.
func (m *tenantMain) Capabilities() port.Capabilities { return m.stores[m.def].Capabilities() }

func (m *tenantMain) History(ctx context.Context, t port.Tenant, a *reasonr.Arena, typ reasonr.TypeRef, id reasonr.Value, size int, cursor string) ([]reasonr.HistoryEntry, string, error) {
	h, ok := m.For(t).(kind.History)
	if !ok {
		return nil, "", errors.New("the main store keeps no histories")
	}
	return h.History(ctx, t, a, typ, id, size, cursor)
}

func (m *tenantMain) ImportHistory(ctx context.Context, t port.Tenant, a *reasonr.Arena, events []kind.ImportedEvent) error {
	h, ok := m.For(t).(kind.HistoryImporter)
	if !ok {
		return errors.New("the main store keeps no imported history")
	}
	return h.ImportHistory(ctx, t, a, events)
}

func (m *tenantMain) ExportHistory(ctx context.Context, t port.Tenant, fn func(port.EventRecord) error) error {
	h, ok := m.For(t).(kind.HistoryImporter)
	if !ok {
		return errors.New("the main store keeps no history to export")
	}
	return h.ExportHistory(ctx, t, fn)
}

// Lease leases a tenant's fired timers in its store, or every tenant's in
// every store: a timer of a tenant that left the store it is in is not
// run there — its copy runs in the store the tenant went to.
func (m *tenantMain) Lease(ctx context.Context, req port.LeaseRequest) ([]kind.LeasedTimer, error) {
	if req.Tenant != "" {
		ts, ok := m.For(req.Tenant).(kind.TimerSource)
		if !ok {
			return nil, nil
		}
		return ts.Lease(ctx, req)
	}
	var out []kind.LeasedTimer
	for _, name := range m.names {
		ts, ok := m.stores[name].(kind.TimerSource)
		if !ok {
			continue
		}
		leased, err := ts.Lease(ctx, req)
		if err != nil {
			return out, err
		}
		for _, l := range leased {
			if m.Place(l.Tenant) == name {
				out = append(out, l)
			}
		}
	}
	return out, nil
}

func (m *tenantMain) Retry(ctx context.Context, t *kind.LeasedTimer, at time.Time) error {
	if ts, ok := m.For(t.Tenant).(kind.TimerSource); ok {
		return ts.Retry(ctx, t, at)
	}
	return nil
}

func (m *tenantMain) Dead(ctx context.Context, t *kind.LeasedTimer, reason string) error {
	if ts, ok := m.For(t.Tenant).(kind.TimerSource); ok {
		return ts.Dead(ctx, t, reason)
	}
	return nil
}

func (m *tenantMain) ExportState(ctx context.Context, t port.Tenant, a *reasonr.Arena) (kind.EngineState, error) {
	tr, ok := m.For(t).(kind.StateTransfer)
	if !ok {
		return kind.EngineState{}, errors.New("the main store exports no timers")
	}
	return tr.ExportState(ctx, t, a)
}

func (m *tenantMain) ImportSequences(ctx context.Context, t port.Tenant, seqs map[reasonr.TypeRef]int64) error {
	tr, ok := m.For(t).(kind.StateTransfer)
	if !ok {
		return errors.New("the main store takes no sequence counters")
	}
	return tr.ImportSequences(ctx, t, seqs)
}

func (m *tenantMain) ClearTimers(ctx context.Context, t port.Tenant) error {
	tr, ok := m.For(t).(kind.StateTransfer)
	if !ok {
		return errors.New("the main store keeps no timers")
	}
	return tr.ClearTimers(ctx, t)
}

func (m *tenantMain) ExportKeys(ctx context.Context, t port.Tenant, now time.Time) ([]kind.KeyedResponse, error) {
	ct, ok := m.For(t).(kind.ContextTransfer)
	if !ok {
		return nil, errors.New("the main store exports no responses by key")
	}
	return ct.ExportKeys(ctx, t, now)
}

func (m *tenantMain) ImportKeys(ctx context.Context, t port.Tenant, keys []kind.KeyedResponse) error {
	ct, ok := m.For(t).(kind.ContextTransfer)
	if !ok {
		return errors.New("the main store takes no responses by key")
	}
	return ct.ImportKeys(ctx, t, keys)
}

func (m *tenantMain) DropTypes(ctx context.Context, t port.Tenant, types []reasonr.TypeRef) error {
	ct, ok := m.For(t).(kind.ContextTransfer)
	if !ok {
		return errors.New("the main store drops no types")
	}
	return ct.DropTypes(ctx, t, types)
}

func (m *tenantMain) PutEntities(ctx context.Context, t port.Tenant, a *reasonr.Arena, rs []kind.EntityState) error {
	sink, ok := m.For(t).(kind.EntitySink)
	if !ok {
		return errors.New("the main store writes no entities")
	}
	return sink.PutEntities(ctx, t, a, rs)
}

// DropTenant drops a tenant's data from its store (an ephemeral tenant).
func (m *tenantMain) DropTenant(ctx context.Context, t port.Tenant) error {
	if d, ok := m.For(t).(interface {
		DropTenant(ctx context.Context, tenant port.Tenant) error
	}); ok {
		return d.DropTenant(ctx, t)
	}
	return nil
}

// TenantKeys are every store's tenants' keys (reasonrd sensitive rotate):
// a tenant's from the store it is placed in.
func (m *tenantMain) TenantKeys(ctx context.Context) (map[port.Tenant][]byte, error) {
	out := map[port.Tenant][]byte{}
	for _, name := range m.names {
		rot, ok := rows.As[port.TenantKeyRotator](m.stores[name])
		if !ok {
			continue
		}
		keys, err := rot.TenantKeys(ctx)
		if err != nil {
			return nil, err
		}
		for t, k := range keys {
			if m.Place(t) == name {
				out[t] = k
			}
		}
	}
	return out, nil
}

func (m *tenantMain) ReplaceTenantKey(ctx context.Context, t port.Tenant, old, wrapped []byte) (bool, error) {
	rot, ok := rows.As[port.TenantKeyRotator](m.For(t))
	if !ok {
		return false, errors.New("the main store rewraps no tenant keys")
	}
	return rot.ReplaceTenantKey(ctx, t, old, wrapped)
}

// keys is the key store of the effect stream's stores (the asynchronous
// projections, the analytics): a tenant's keys from its main store.
func (m *tenantMain) keys() port.KeyStore { return routedKeys{m} }

type routedKeys struct{ m *tenantMain }

func (r routedKeys) of(t port.Tenant) (port.KeyStore, error) {
	ks, ok := rows.As[port.KeyStore](r.m.For(t))
	if !ok {
		return nil, errors.New("the main store keeps no keys")
	}
	return ks, nil
}

func (r routedKeys) TenantKey(ctx context.Context, t port.Tenant) ([]byte, error) {
	ks, err := r.of(t)
	if err != nil {
		return nil, err
	}
	return ks.TenantKey(ctx, t)
}

func (r routedKeys) CreateTenantKey(ctx context.Context, t port.Tenant, wrapped []byte) ([]byte, error) {
	ks, err := r.of(t)
	if err != nil {
		return nil, err
	}
	return ks.CreateTenantKey(ctx, t, wrapped)
}

func (r routedKeys) SubjectKeys(ctx context.Context, t port.Tenant, subjects []port.SubjectRef) ([]port.WrappedKey, error) {
	ks, err := r.of(t)
	if err != nil {
		return nil, err
	}
	return ks.SubjectKeys(ctx, t, subjects)
}

func (r routedKeys) CreateSubjectKey(ctx context.Context, t port.Tenant, s port.SubjectRef, wrapped []byte) (port.WrappedKey, error) {
	ks, err := r.of(t)
	if err != nil {
		return port.WrappedKey{}, err
	}
	return ks.CreateSubjectKey(ctx, t, s, wrapped)
}

// stateOf is the name of a main store among the stores.
func stateOf(stores map[string]any, st kind.UnitStore) string {
	names := make([]string, 0, len(stores))
	for name := range stores {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if s, ok := stores[name].(kind.UnitStore); ok && s == st {
			return name
		}
	}
	return ""
}
