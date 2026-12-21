// Package kernel is the kernel of the ReasonR engine (RFC §30–31), shared
// by the memory and stateless engines. The kernel holds the tenant
// programs, runs commands and queries with the interpreter, routes reads to
// stores (entities and synchronous projections to the main store,
// asynchronous ones to their own), commits units of work, repeating them on
// a version conflict (RFC §30.6), turns uniqueness violations into business
// errors, answers by idempotency keys, runs fired timers and manual
// migrations, and after commit hands notifications to other actors to the hub.
//
// The kernel implements port.Executor and knows nothing of concrete adapters.
package kernel

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"github.com/reasonr-lang/reasonr-engine/internal/filelink"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/engerr"
	"github.com/reasonr-lang/reasonr-engine/internal/entitycache"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Config holds the kernel's components and settings.
type Config struct {
	Programs kind.Programs  // the models of data tenants
	Store    kind.UnitStore // the main store
	// Async holds the stores of asynchronous projections by projection
	// name; other projections are synchronous (in the main store).
	Async  map[string]kind.ProjectionStore
	Timers kind.TimerSource     // nil — timers do not run (Fire is not available)
	Hub    kind.NotificationHub // nil — notifications to other actors are not delivered
	// Changes is the change feed: with it the kernel caches the grants and
	// scope filters of callers between calls (compiler plan 0029); nil —
	// they are computed per call.
	Changes port.ChangeFeed
	// AdmissionTTL bounds the life of a cached grant or filter in case the
	// feed lost a batch; 0 — DefaultAdmissionTTL.
	AdmissionTTL time.Duration
	// Cache is the entity cache commands and queries read records by
	// identifier through (compiler plan 0058, cache.go); nil — none. It
	// needs Changes: without the feed the kernel caches nothing.
	Cache *entitycache.Cache
	Clock port.Clock // nil — the system clock
	// UUID issues uuid bytes (version 4); nil — cryptographically random.
	UUID func() [16]byte
	// Retries is how many times a command runs on version conflicts; 0 —
	// DefaultRetries.
	Retries int
	// ConsistencyWait is how long a query with After waits for asynchronous
	// projections and the event store; 0 — DefaultConsistencyWait.
	ConsistencyWait time.Duration
	// Events is the event store histories are read from; nil — the main
	// store keeps them (kind.History).
	Events kind.EventLog
	// Analytics is what aggregate searches read (compiler plan 0047); nil —
	// they fail.
	Analytics kind.AnalyticsLog
	// AnalyticsPage and AnalyticsStream bound an aggregate search's time;
	// 0 — 10 s and 10 min.
	AnalyticsPage, AnalyticsStream time.Duration
	// IdempotencyTTL is how long a response by key is kept; 0 —
	// DefaultIdempotencyTTL.
	IdempotencyTTL time.Duration
	// TimerAttempts is after how many faults a timer becomes dead; 0 —
	// DefaultTimerAttempts.
	TimerAttempts int
	// FanoutRate is the rows a second each tenant's fan-outs run at
	// (compiler plan 0049): a fan-out's next page waits for its tenant's
	// share; 0 — no limit.
	FanoutRate float64
	// Contexts are the bounded contexts the process serves (RFC §23.2):
	// commands and queries of others get port.ErrMisdirected, their ACL
	// reactions do not enter this process's units of work; nil — all.
	Contexts []string
	// ContextsOf, when set, gives them now in place of Contexts: a kind
	// whose parts take bounded contexts from each other while they run
	// (one moved between shards). nil from it — all.
	ContextsOf func() []string
	// ContextMain names the bounded contexts with main stores of their own
	// (contexts.<C>.main, compiler plan 0050): a unit of work stays in one
	// store — the ACL reactions of a context in another store are
	// delivered from the effect stream, in their own unit of work.
	ContextMain map[string]string
	// ContextPlace is the store of a bounded context now, when contexts
	// move between stores (reasonrd context move, plan 0050, C5); nil —
	// ContextMain's.
	ContextPlace func(cx string) string
	// CheckDeterminism: run each command twice and compare the results
	// (reasonrd test --check-determinism).
	CheckDeterminism bool
	// BeforeCommit is called before each commit without locks: tests call
	// other commands from it to get a version conflict.
	BeforeCommit func(w *reasonr.UnitOfWork)
	// JournalCalls keeps each unit's call beside its events (compiler plan
	// 0051, G1): the event store writes it to the call journal.
	JournalCalls bool
	// OnRequests is called after committing a unit of work with external
	// requests: it wakes this process's sender (dispatch.Sender.Wake).
	OnRequests func()
	// Notify gets the notifications of each committed unit of work (the
	// addressed ones too) for the bus without guarantees
	// (dispatch.Notifier.Notify): the values are valid only during the
	// call; nil — not called.
	Notify  func(tenant port.Tenant, pos port.Position, at time.Time, a *reasonr.Arena, ns []reasonr.Notification)
	Logger  *slog.Logger // nil — no logs
	Metrics port.Metrics // nil — no metrics
	// Meter counts through the catalog of metrics (engine/obs); nil — one
	// over Metrics without tenant labels.
	Meter *obs.Meter
	// Tracer makes the spans of the calls (compiler plan 0048, §4); nil — none.
	Tracer *obs.Tracer
	// SLO are the default objectives of the calls (engine.yaml slo): a call
	// over its objective is logged at warn and its trace kept; zero — none.
	SLO obs.Objectives
	// Features is the feature flag rollout (engine/features): the caller's
	// flag set per unit of work; nil — every flag is off.
	Features kind.FeatureSource
	// External answers external queries (compiler plan 0026); nil — they
	// fail with unavailable(system).
	External kind.ExternalQuerier
	// Files keeps uploaded files (compiler plan 0028): the file arguments of
	// commands are checked against it; nil — not checked.
	Files kind.FileStore
	// FileLinks checks the signature a shown file comes back with; nil — a
	// command takes only the caller's own uploads.
	FileLinks *filelink.Links
}

// features fills the caller's feature flags.
func (k *Kernel) features(tenant port.Tenant, s *reasonr.Schema, c *reasonr.Caller, a *reasonr.Arena) {
	if k.cfg.Features != nil {
		c.Features = k.cfg.Features.Features(tenant, s, c, a)
	}
}

// Features returns the kernel's feature flag rollout or nil (ports.FeatureExecutor).
func (k *Kernel) Features() kind.FeatureSource { return k.cfg.Features }

// Default settings.
const (
	DefaultRetries         = 16
	DefaultConsistencyWait = kind.DefaultConsistencyWait
	DefaultIdempotencyTTL  = 24 * time.Hour
	DefaultTimerAttempts   = 10
	// TimerLease is the lease of a fired timer.
	TimerLease = kind.TimerLease
)

// ErrNondetermined: a repeated execution of a command gave another result.
var ErrNondetermined = errors.New("a repeated execution gave another result")

// Migrator is an interpreter that can run manual migrations: each unit of
// work of a migration is passed to commit (RFC §32, item 3).
type Migrator interface {
	Migrate(ctx context.Context, name string, env reasonr.Env, now time.Time, commit func(*reasonr.Outcome) error) error
}

// ErrNoMigrations: the tenant's interpreter does not run migrations.
var ErrNoMigrations = errors.New("the interpreter does not run migrations")

// Kernel is the engine kernel. Its methods are safe for concurrent calls.
type Kernel struct {
	cfg   Config
	log   *slog.Logger
	clock port.Clock

	mu     sync.Mutex
	placed map[*reasonr.Schema][]kind.ProjectionStore // by TypeRef-1: nil — synchronous

	admission  *admission // nil — no cache
	codecs     sync.Map   // *reasonr.Schema → *reasonr.RecordCodec: default states of blind writes
	cacheTypes sync.Map   // *reasonr.Schema → map[TypeRef]bool: the types the entity cache keeps

	meter *obs.Meter
	// fanouts paces the tenants' fan-outs (fanout.go); nil — no limit.
	fanouts *fanouts
}

// New returns a kernel. Programs and Store are required.
func New(cfg Config) (*Kernel, error) {
	if cfg.Programs == nil || cfg.Store == nil {
		return nil, errors.New("kernel: Programs and Store are required")
	}
	if cfg.Retries <= 0 {
		cfg.Retries = DefaultRetries
	}
	if cfg.ConsistencyWait <= 0 {
		cfg.ConsistencyWait = DefaultConsistencyWait
	}
	if cfg.IdempotencyTTL <= 0 {
		cfg.IdempotencyTTL = DefaultIdempotencyTTL
	}
	if cfg.TimerAttempts <= 0 {
		cfg.TimerAttempts = DefaultTimerAttempts
	}
	if cfg.UUID == nil {
		cfg.UUID = randomUUID
	}
	k := &Kernel{cfg: cfg, log: cfg.Logger, clock: cfg.Clock, placed: map[*reasonr.Schema][]kind.ProjectionStore{},
		admission: newAdmission(cfg.Changes, cfg.AdmissionTTL, time.Now), fanouts: newFanouts(cfg.FanoutRate)}
	if k.log == nil {
		k.log = slog.New(slog.DiscardHandler)
	}
	if k.clock == nil {
		k.clock = ports.SystemClock{}
	}
	k.meter = cfg.Meter
	if k.meter == nil {
		k.meter = obs.New(cfg.Metrics, obs.Options{})
	}
	k.cacheFollow()
	return k, nil
}

func randomUUID() [16]byte {
	var u [16]byte
	_, _ = rand.Read(u[:])
	u[6] = u[6]&0x0f | 0x40
	u[8] = u[8]&0x3f | 0x80
	return u
}

// Programs holds the models of data tenants: tenant → interpreter. Many
// tenants may use one interpreter (RFC §21.1). It implements port.Catalog.
type Programs struct {
	mu      sync.RWMutex
	tenants map[port.Tenant]reasonr.Interpreter
	removed map[port.Tenant]bool
	// Adopt gives the program of a tenant this process does not know, or
	// nil: in test mode another process's ephemeral test tenant, run with
	// this process's model (shared test tenants, compiler plan 0046); nil
	// — none is adopted.
	Adopt func(port.Tenant) reasonr.Interpreter
}

// NewPrograms returns an empty set of programs.
func NewPrograms() *Programs {
	return &Programs{tenants: map[port.Tenant]reasonr.Interpreter{}, removed: map[port.Tenant]bool{}}
}

// Set assigns a program to a data tenant.
func (p *Programs) Set(t port.Tenant, interp reasonr.Interpreter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tenants[t] = interp
	delete(p.removed, t)
}

// Remove removes a tenant (the ephemeral tenants of tests): its programs
// answer ErrDeletedTenant from then on.
func (p *Programs) Remove(t port.Tenant) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.tenants, t)
	p.removed[t] = true
}

// Tenants returns the data tenants by name.
func (p *Programs) Tenants() []port.Tenant {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]port.Tenant, 0, len(p.tenants))
	for t := range p.tenants {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Interpreter returns the tenant's program.
func (p *Programs) Interpreter(t port.Tenant) (reasonr.Interpreter, error) {
	p.mu.RLock()
	interp, removed := p.tenants[t], p.removed[t]
	p.mu.RUnlock()
	if interp != nil {
		return interp, nil
	}
	if removed {
		return nil, fmt.Errorf("%w %q", port.ErrDeletedTenant, t)
	}
	if p.Adopt != nil {
		if interp := p.Adopt(t); interp != nil {
			p.mu.Lock()
			if p.tenants[t] == nil && !p.removed[t] {
				p.tenants[t] = interp
			}
			interp = p.tenants[t]
			p.mu.Unlock()
			if interp != nil {
				return interp, nil
			}
		}
	}
	return nil, fmt.Errorf("%w %q", port.ErrUnknownTenant, t)
}

// Schema returns the schema of the tenant's model (port.Catalog).
func (p *Programs) Schema(t port.Tenant) (*reasonr.Schema, error) {
	interp, err := p.Interpreter(t)
	if err != nil {
		return nil, err
	}
	return interp.Schema(), nil
}

var _ kind.Executor = (*Kernel)(nil)

// Schema returns the schema of the tenant's model (port.Catalog).
func (k *Kernel) Schema(t port.Tenant) (*reasonr.Schema, error) { return k.cfg.Programs.Schema(t) }

// Clock returns the kernel clock.
func (k *Kernel) Clock() port.Clock { return k.clock }

// Subscribe subscribes to an actor's notifications through the hub.
func (k *Kernel) Subscribe(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, actor reasonr.Value) (kind.Subscription, error) {
	if k.cfg.Hub == nil {
		return nil, errors.New("kernel: no notification hub")
	}
	return k.cfg.Hub.Subscribe(ctx, tenant, a, actor)
}

// Query runs a query. With After it first waits for the tenant's
// asynchronous projections. The caller releases the result (Release).
func (k *Kernel) Query(ctx context.Context, req *kind.QueryRequest) (out *reasonr.QueryOutcome, err error) {
	interp, err := k.cfg.Programs.Interpreter(req.Tenant)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	method := methodName(interp.Schema(), req.Call.Type, req.Call.Query)
	ctx, span := k.cfg.Tracer.Start(obs.WithCall(ctx, req.Tenant, method), method, obs.SpanServer)
	defer func() {
		var codes []string
		if out != nil {
			codes = errorCodes(interp.Schema(), out.Errors)
		}
		d := time.Since(start)
		k.meter.Query(req.Tenant, method, codes, err, d)
		k.logCall(ctx, "query", req.Tenant, method, codes, err, d)
		k.slow(ctx, span, interp.Schema(), req.Tenant, req.Call.Type, req.Call.Query, method, k.cfg.SLO.Query, d)
		endCall(ctx, span, req.Tenant, codes, err)
	}()
	if req.After > 0 {
		if err := k.await(ctx, req.Tenant, interp.Schema(), req.After); err != nil {
			return nil, err
		}
	}
	if ti := interp.Schema().Type(req.Call.Type); ti != nil && ti.Kind == reasonr.TypeExternal {
		return k.external(ctx, req, interp.Schema(), ti)
	}
	if err := k.local(interp.Schema(), req.Call.Type); err != nil {
		return nil, err
	}
	call := req.Call
	call.Caller.Tenant = string(req.Tenant)
	call.Now = k.clock.Now(req.Tenant).Add(port.Offset(ctx))
	k.features(req.Tenant, interp.Schema(), &call.Caller, call.Arena)
	if err := k.callerOf(ctx, interp, req.Tenant, &call.Caller, call.Arena, call.Type, call.Query); err != nil {
		return nil, err
	}
	ok, err := k.permitted(ctx, interp, req.Tenant, call.Caller, call.Arena, call.Now, call.Type, call.Query)
	if err == nil && !ok && req.Via != nil {
		// A picker's search of a place the caller may use.
		ok, err = k.permitted(ctx, interp, req.Tenant, call.Caller, call.Arena, call.Now, req.Via.Type, req.Via.Method)
	}
	if err != nil || !ok {
		if err != nil {
			return nil, err
		}
		out := reasonr.NewQueryOutcome(reasonr.GetArena())
		out.SetErrors([]reasonr.BusinessError{{Name: "forbidden", Args: out.Arena.Record(0)}})
		return out, nil
	}
	var e reasonr.Env = &env{k: k, tenant: req.Tenant, schema: interp.Schema(), after: req.After, useCache: true}
	if s := k.newScopes(interp, req.Tenant, e, actingFor(interp.Schema(), call.Caller, call.Type, call.Query), call.Arena, call.Now); s != nil {
		e = &scopedEnv{Env: e, s: s}
	}
	return interp.Query(ctx, call, e)
}

// await waits until every asynchronous projection store of the model has
// applied the position after; if not within ConsistencyWait — port.ErrNotReady.
func (k *Kernel) await(ctx context.Context, tenant port.Tenant, s *reasonr.Schema, after port.Position) error {
	if i, _ := kind.SplitPosition(after); i > 0 {
		// A position of a bounded context's own store (plan 0050): its
		// projections are synchronous, in its store.
		return nil
	}
	var stores []kind.ProjectionStore
	for _, ps := range k.placement(s) {
		if ps == nil {
			continue
		}
		dup := false
		for _, x := range stores {
			dup = dup || x == ps
		}
		if !dup {
			stores = append(stores, ps)
		}
	}
	deadline := time.Now().Add(k.cfg.ConsistencyWait)
	for _, ps := range stores {
		for {
			pos, err := ps.Applied(ctx, tenant)
			if err != nil {
				return err
			}
			if pos >= after {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%w: %d applied, %d needed", port.ErrNotReady, pos, after)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	return nil
}

// awaitEvents waits until the event store has the events of the position
// after; if not within ConsistencyWait — port.ErrNotReady.
func (k *Kernel) awaitEvents(ctx context.Context, tenant port.Tenant, after port.Position) error {
	if after == 0 {
		return nil
	}
	deadline := time.Now().Add(k.cfg.ConsistencyWait)
	for {
		ok, err := k.cfg.Events.Reached(ctx, tenant, after)
		if err != nil || ok {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: the events of %d are not written", port.ErrNotReady, after)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// placement returns the asynchronous projection stores of the model by
// type number (TypeRef-1); nil — the type is stored in the main store.
func (k *Kernel) placement(s *reasonr.Schema) []kind.ProjectionStore {
	k.mu.Lock()
	defer k.mu.Unlock()
	if p, ok := k.placed[s]; ok {
		return p
	}
	var p []kind.ProjectionStore
	if len(k.cfg.Async) > 0 {
		p = make([]kind.ProjectionStore, len(s.Types))
		for i := range s.Types {
			if s.Types[i].Kind == reasonr.TypeProjection {
				p[i] = k.cfg.Async[s.Types[i].Name]
			}
		}
	}
	k.placed[s] = p
	return p
}

// async returns the store of the asynchronous projection t or nil.
func (k *Kernel) async(s *reasonr.Schema, t reasonr.TypeRef) kind.ProjectionStore {
	p := k.placement(s)
	if t == 0 || int(t) > len(p) {
		return nil
	}
	return p[t-1]
}

// NewID issues an identifier by the type's strategy: uuid — Config.UUID,
// sequence — the main store; t == 0 — a timer identifier.
func (k *Kernel) NewID(ctx context.Context, tenant port.Tenant, t reasonr.TypeRef) (reasonr.Value, error) {
	s, err := k.Schema(tenant)
	if err != nil {
		return reasonr.None, err
	}
	return k.newID(ctx, tenant, s, t)
}

func (k *Kernel) newID(ctx context.Context, tenant port.Tenant, s *reasonr.Schema, t reasonr.TypeRef) (reasonr.Value, error) {
	if t == 0 {
		return reasonr.TimerID(k.cfg.UUID()), nil
	}
	ti := s.Type(t)
	if ti == nil {
		return reasonr.None, fmt.Errorf("kernel: no type %d", t)
	}
	switch ti.ID {
	case reasonr.IDUUID:
		return reasonr.ID(t, reasonr.UUID(k.cfg.UUID())), nil
	case reasonr.IDSequence:
		n, err := k.cfg.Store.NextSequence(ctx, tenant, t, 1)
		if err != nil {
			return reasonr.None, err
		}
		return reasonr.ID(t, reasonr.Bigint(n)), nil
	}
	return reasonr.None, fmt.Errorf("kernel: the caller sets the identifier of %s", ti.Name)
}

// env is the reasonr.Env of one call: it routes reads to stores and issues
// identifiers; ids is the identifier log for the determinism check.
type env struct {
	k      *Kernel
	tenant port.Tenant
	schema *reasonr.Schema
	ids    *idLog
	issued *idLog        // the identifiers the unit issued, for the call journal
	blind  *blindTarget  // a blind write's entity, not loaded (plan 0032); nil — none
	after  port.Position // the query's After: histories wait for the event store to reach it
	// useCache: the unit reads records through the entity cache (a command
	// with its probe, a query); noCache: not in this run, after a conflict
	// or a stale probe; served are the records it read from the cache.
	useCache, noCache bool
	served            []served
}

// reader is the store of the type t and its name as a dependency.
func (e *env) reader(t reasonr.TypeRef) (kind.Reader, string) {
	if ps := e.k.async(e.schema, t); ps != nil {
		return ps, "projections"
	}
	return e.k.cfg.Store, "main"
}

func (e *env) Load(ctx context.Context, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value) (reasonr.Record, uint64, bool, error) {
	if b := e.blind; b != nil && b.t == t && reasonr.Equal(a, id, b.a, b.id) {
		return b.base(a) // the increments go over a zero state
	}
	if rec, v, ok, served, err := e.cachedLoad(ctx, a, t, id); served {
		return rec, v, ok, err
	}
	r, dep := e.reader(t)
	start := time.Now()
	rec, v, ok, err := r.Load(ctx, e.tenant, a, t, id)
	e.k.meter.Dependency(dep, "load", start, err)
	return rec, v, ok, err
}

func (e *env) Find(ctx context.Context, a *reasonr.Arena, q *reasonr.FindSpec) (reasonr.Rows, error) {
	r, dep := e.reader(q.Type)
	start := time.Now()
	rows, err := r.Find(ctx, e.tenant, a, q)
	e.k.meter.Dependency(dep, "find", start, err)
	return rows, err
}

// Aggregate runs an aggregate search (compiler plan 0047) on the analytics
// store, once it has the query's After.
func (e *env) Aggregate(ctx context.Context, a *reasonr.Arena, s *reasonr.AggSpec) (reasonr.AggRows, error) {
	an, err := e.analytics(ctx)
	if err != nil {
		return reasonr.AggRows{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(e.k.cfg.AnalyticsPage, 10*time.Second))
	defer cancel()
	start := time.Now()
	rows, err := an.Aggregate(ctx, e.tenant, a, s)
	err = tooHeavy(ctx, err)
	e.k.meter.Dependency("analytics", "aggregate", start, err)
	return rows, err
}

// tooHeavy is an aggregate search's error: past its limit, ErrTooHeavy.
func tooHeavy(ctx context.Context, err error) error {
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", engerr.ErrTooHeavy, err)
	}
	return err
}

// AggregateStream runs a stream's search (compiler plan 0047), once the
// store has the query's After.
func (e *env) AggregateStream(ctx context.Context, a *reasonr.Arena, s *reasonr.AggSpec, fn func(ga *reasonr.Arena, group reasonr.Value) error) error {
	an, err := e.analytics(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(e.k.cfg.AnalyticsStream, 10*time.Minute))
	defer cancel()
	return tooHeavy(ctx, an.AggregateStream(ctx, e.tenant, a, s, fn))
}

// analytics is the analytics store once its rows have the query's After.
func (e *env) analytics(ctx context.Context) (kind.AnalyticsLog, error) {
	an := e.k.cfg.Analytics
	if an == nil {
		return nil, errors.New("an aggregate search needs the analytics store: set analytics in engine.yaml")
	}
	if e.after == 0 {
		return an, nil
	}
	deadline := time.Now().Add(e.k.cfg.ConsistencyWait)
	for {
		ok, err := an.Reached(ctx, e.tenant, e.after)
		if err != nil {
			return nil, err
		}
		if ok {
			return an, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: the analytics rows of %d are not written", port.ErrNotReady, e.after)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// ExternalQuery answers an external query (compiler plan 0026).
func (e *env) ExternalQuery(ctx context.Context, a *reasonr.Arena, system reasonr.TypeRef, query reasonr.MethodRef, args reasonr.Record) (reasonr.Value, error) {
	if e.k.cfg.External == nil {
		return reasonr.None, errors.New("no integration answers external queries")
	}
	return e.k.cfg.External.ExternalQuery(ctx, e.tenant, e.schema, a, system, query, args)
}

// History reads an entity's event history (compiler plan 0028): from the
// event store once it has the query's After, or from the main store.
func (e *env) History(ctx context.Context, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value, size int, cursor string) ([]reasonr.HistoryEntry, string, error) {
	if ev := e.k.cfg.Events; ev != nil {
		if err := e.k.awaitEvents(ctx, e.tenant, e.after); err != nil {
			return nil, "", err
		}
		return ev.History(ctx, e.tenant, a, t, id, size, cursor)
	}
	h, ok := e.k.cfg.Store.(kind.History)
	if !ok {
		return nil, "", errors.New("history: the store keeps no event history")
	}
	return h.History(ctx, e.tenant, a, t, id, size, cursor)
}

func (e *env) NewID(ctx context.Context, _ *reasonr.Arena, t reasonr.TypeRef) (reasonr.Value, error) {
	if e.ids != nil && e.ids.replay {
		return e.ids.next(t)
	}
	v, err := e.k.newID(ctx, e.tenant, e.schema, t)
	if err == nil && e.ids != nil {
		e.ids.add(t, v)
	}
	if err == nil && e.issued != nil {
		e.issued.add(t, v)
	}
	return v, err
}

// local checks that the type t belongs to a bounded context of this process
// (Config.Contexts); otherwise port.ErrMisdirected. Types outside bounded
// contexts (a flat module) are its own.
func (k *Kernel) local(s *reasonr.Schema, t reasonr.TypeRef) error {
	contexts := k.contexts()
	if contexts == nil {
		return nil
	}
	ti := s.Type(t)
	if ti == nil {
		return nil
	}
	cx, _, ok := strings.Cut(ti.Name, ".")
	if !ok || slices.Contains(contexts, cx) {
		return nil
	}
	return fmt.Errorf("%w: %s is in bounded context %s", port.ErrMisdirected, ti.Name, cx)
}

// group are the bounded contexts a call of context cx runs the ACL
// reactions of in its unit of work: those the process serves whose main
// store is cx's (plan 0050); nil — every context, as Config.Contexts.
func (k *Kernel) group(s *reasonr.Schema, cx string) []string {
	served := k.contexts()
	if len(k.cfg.ContextMain) == 0 && k.cfg.ContextPlace == nil {
		return served
	}
	place := func(c string) string { return k.cfg.ContextMain[c] }
	if k.cfg.ContextPlace != nil {
		place = k.cfg.ContextPlace
	}
	store := place(cx)
	var out []string
	for _, c := range schemaContexts(s, k.cfg.ContextMain) {
		if place(c) == store && (served == nil || slices.Contains(served, c)) {
			out = append(out, c)
		}
	}
	if out == nil {
		out = []string{} // none here: not nil, which means all
	}
	return out
}

// schemaContexts are the bounded contexts of a schema's types and those
// the configuration names.
func schemaContexts(s *reasonr.Schema, named map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(c string) {
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	for i := range s.Types {
		cx, _, _ := strings.Cut(s.Types[i].Name, ".")
		if strings.Contains(s.Types[i].Name, ".") {
			add(cx)
		}
	}
	for c := range named {
		add(c)
	}
	slices.Sort(out)
	return out
}

// contextOf is the bounded context of a type; "" — outside any.
func contextOf(s *reasonr.Schema, t reasonr.TypeRef) string {
	if ti := s.Type(t); ti != nil {
		if cx, _, ok := strings.Cut(ti.Name, "."); ok {
			return cx
		}
	}
	return ""
}

// contexts are the bounded contexts the process serves now (Config); nil
// — all.
func (k *Kernel) contexts() []string {
	if k.cfg.ContextsOf != nil {
		return k.cfg.ContextsOf()
	}
	return k.cfg.Contexts
}
