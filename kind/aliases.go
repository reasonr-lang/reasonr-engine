package kind

import (
	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/entitycache"
	"github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The contract of engine kinds is implemented inside the engine
// (internal/kindcore): here are only the names a kind, a test driver or a
// distribution uses; the rest stays internal.

// Admitter is a kernel that checks a command before it runs (compiler plan
// 0029: the caller's scopes). A kind that runs commands outside the kernel
// calls Admit first; a non-nil result is the response, and the command does
// not run.
type Admitter = kindcore.Admitter

// Catalog holds the model schemas of data tenants: adapters encode
// records, build index keys and search by them.
type Catalog = kindcore.Catalog

// ChangeSink is a kernel that hears of changes committed elsewhere at once,
// such as a gateway's kernel of the units its commands committed: it drops
// what it cached of them (compiler plan 0029).
type ChangeSink = kindcore.ChangeSink

// CommandRequest is a command call. The executor sets Call.Now by its own
// clock and Call.Caller.Tenant by Tenant.
type CommandRequest = kindcore.CommandRequest

// CommandResult is a command response. The values lie in Arena and are
// valid until Release.
type CommandResult = kindcore.CommandResult

// CommittedUnit is a committed unit of work in the effect stream: what
// asynchronous projections, the event store, buses and the integration
// service get after commit. There are no notifications here: they are not
// stored (RFC §13).
type CommittedUnit = kindcore.CommittedUnit

// Config is the part of engine.yaml an engine kind reads.
type Config = kindcore.Config

// Consumer handles the effect stream: the cursor, the lease and the dead
// letters go by its name.
type Consumer = kindcore.Consumer

// EffectSource holds committed units of work by position (the outbox).
type EffectSource = kindcore.EffectSource

// Effects are the consumers of a stream.
type Effects = kindcore.Effects

// EffectsConfig is an effect stream of a kind and what consumes it.
type EffectsConfig = kindcore.EffectsConfig

// Engine is an open engine of a kind.
type Engine = kindcore.Engine

// EngineState holds the timers and sequence counters of a tenant (the last
// issued number by type).
type EngineState = kindcore.EngineState

// EntityBatchSink is an entity sink that writes the states of several
// tenants at once (one transaction, where the store can).
type EntityBatchSink = kindcore.EntityBatchSink

// EntityEvents are the events of one entity in a unit of work.
type EntityEvents = kindcore.EntityEvents

// EntitySink is a store to which an engine kind that keeps its entities in
// memory writes their states after commit: in batches and without locks —
// one writer at a time, and a row is written only if its version is
// greater than the stored one, so a repeated batch is safe.
type EntitySink = kindcore.EntitySink

// EntityState is the last state of an entity (values in the batch arena).
type EntityState = kindcore.EntityState

// EventLog is the event store (events:) the kernel reads entity histories
// from: the effect stream writes a unit's events there after its commit,
// and Reached reports whether the events of every unit up to the position
// after are written, so a query with After waits for it — the caller sees
// its own events.
type EventLog = kindcore.EventLog

// Executor is the topology boundary: a transport calls it without knowing
// where the command runs — in this process's kernel, in another process
// or in the in-memory engine. The arguments are already decoded by the
// schema, the caller is authenticated.
type Executor = kindcore.Executor

// FeatureResolver is the feature flag rollout: the flags of a caller,
// the test switches.
type FeatureResolver = kindcore.FeatureResolver

// History is a store that reads an entity's event history (compiler plan
// 0028): the engine's reasonr.HistoryEnv delegates to it.
type History = kindcore.History

// Host is the shared part of the engine a kind gets.
type Host = kindcore.Host

// Kernel executes calls over one main store.
type Kernel = kindcore.Kernel

// KernelConfig is the configuration of a kernel: the executor of calls
// over one main store.
type KernelConfig = kindcore.KernelConfig

// KeyedResponse is a response stored by an idempotency key, as the store
// keeps it, until Expires.
type KeyedResponse = kindcore.KeyedResponse

// Kind is an engine kind; it registers itself with registry.RegisterKind.
type Kind = kindcore.Kind

// KindTestRoles is a kind whose tests need host roles next to it (the
// stateless timers and dispatch); without it the kind runs them itself.
type KindTestRoles = kindcore.KindTestRoles

// KindTool is a kind whose tool processes (reasonrd migrate, the kind's
// own commands) need the configuration adjusted: for example, to reach the
// running engine instead of holding state of their own. An error means the
// configuration does not say how.
type KindTool = kindcore.KindTool

// LeasedRequest is a leased external request at the level of model values:
// what the request queue gives the sender. The values lie in Arena,
// personal arguments are decrypted (none for forgotten subjects). The
// sender fills the ready request (port.LeasedRequest) before a transport
// of another module gets it.
type LeasedRequest = kindcore.LeasedRequest

// LeasedTimer is a leased timer: the command it calls.
type LeasedTimer = kindcore.LeasedTimer

// MemoryOptions are the settings of a store in memory.
type MemoryOptions = kindcore.MemoryOptions

// MemoryStore is a store in process memory: the main store, projections,
// timers, the outbox, the request queue, the state transfer, and the
// working set of a kind that keeps its state in memory.
type MemoryStore = kindcore.MemoryStore

// MemoryUsage is what a type's rows of a tenant take in an in-memory
// store: their count, the bytes of their encoded state and events, and
// of their unique index values apart (compiler plan 0048, D10).
type MemoryUsage = kindcore.MemoryUsage

// NotificationHub carries addressed notifications between server
// instances: one ran the command, the recipient is connected to another.
// Delivery is at most once and only to connected recipients (RFC §13).
type NotificationHub = kindcore.NotificationHub

// Programs holds the models of data tenants: tenant → interpreter.
type Programs = kindcore.Programs

// ProjectionStore is the engine's.
type ProjectionStore = kindcore.ProjectionStore

// QueryRequest is a query call.
type QueryRequest = kindcore.QueryRequest

// Reader reads entity and projection records (reasonr.Env without NewID).
// Records and cursors are written into the arena a, arguments are read from it.
type Reader = kindcore.Reader

// Readiness is an engine whose process is ready only at times (compiler
// plan 0046): a process that keeps state — of a role with state — is
// ready once it has caught up with the others, and an update moves to the
// next instance only then. /readyz answers 503 while Ready returns an
// error.
type Readiness = kindcore.Readiness

// RequestQueue holds external requests waiting to be sent, in the main
// store (RFC §18). The store writes the requests of a unit of work at
// Commit in the same transaction, and the sender (dispatch.Sender) takes
// the ready requests of every tenant and sends them in parallel and
// independently: an unavailable system delays only its own requests.
// Personal arguments are stored as ciphertext.
type RequestQueue = kindcore.RequestQueue

// Role is background work of an engine kind.
type Role = kindcore.Role

// StateTransfer is a store from which a tenant's state is exported and
// into which it is imported. Timers are imported with a unit of work
// (UnitStore.Commit with Work.Timers): so their arguments are encrypted as usual.
type StateTransfer = kindcore.StateTransfer

// Subscription is a subscription to an actor's notifications.
type Subscription = kindcore.Subscription

// TenantEntities are a tenant's entity states of a batch.
type TenantEntities = kindcore.TenantEntities

// TestAPI is a client of the test API of a test mode server for one run:
// the steps that do not go through the driver's own channel.
type TestAPI = kindcore.TestAPI

// TestAPIFactory opens a test API client.
type TestAPIFactory = kindcore.TestAPIFactory

// TestDriver is a driver of acceptance test runs an adapter adds to
// reasonrd test (--driver web, RFC §27.3): a binary that links it has the
// driver. It registers itself with registry.RegisterDriver.
type TestDriver = kindcore.TestDriver

// TestEntry is a test of a model to pick from.
type TestEntry = kindcore.TestEntry

// TestRuns are the runs of a model's tests on a driver.
type TestRuns = kindcore.TestRuns

// Rerun is a run of a test again to cover what its first runs did not (compiler plan 0067).
type Rerun = kindcore.Rerun

// TimerPreparer prepares a fired timer's command apart from its unit of
// work (compiler plan 0026): prepare calls queries and external systems,
// so a kind whose ordered execution must not run it (it scales only up,
// prepare scales out) hands such timers to its front processes. They prepare
// them and send them back prepared (LeasedTimer.Prepared).
type TimerPreparer = kindcore.TimerPreparer

// TimerState is a live timer of a tenant.
type TimerState = kindcore.TimerState

// Tool is an engine a command opened from engine.yaml and a model: an
// engine kind that runs elsewhere (another process) is reached as a tool
// process (KindTool turns its configuration into a client).
type Tool = kindcore.Tool

// Unit is a unit of work to commit. The values lie in Arena.
type Unit = kindcore.Unit

// UnitStore is the main transactional store: entities, synchronous
// projections, timers, the outbox, uniqueness, idempotency keys. The only
// port on the commit path of the stateless engine.
type UnitStore = kindcore.UnitStore

const (
	// DefaultConsistencyWait is how long a query with After waits for the
	// asynchronous projections by default.
	DefaultConsistencyWait = kindcore.DefaultConsistencyWait
	// EventsConsumer is the effect stream consumer that writes the event store:
	// its cursor is the position up to which the events are written.
	EventsConsumer = kindcore.EventsConsumer
	// TimerLease is how long a fired timer is leased to an instance.
	TimerLease = kindcore.TimerLease
)

// ChangeOf reads a change signal: the position and the changed types.
//
//deadcode:keep an engine kind's API, called outside the release's public modules
func ChangeOf(tenant port.Tenant, a *reasonr.Arena, n reasonr.Notification) (port.ChangeBatch, bool) {
	return kindcore.ChangeOf(tenant, a, n)
}

//deadcode:keep an engine kind's API, called outside the release's public modules
func DecodeConfig(data []byte) (*Config, error) { return kindcore.DecodeConfig(data) }

// LoadConfig reads engine.yaml; DecodeConfig decodes its text.
//
//deadcode:keep an engine kind's API, called outside the release's public modules
func LoadConfig(path string) (*Config, error) { return kindcore.LoadConfig(path) }

// ProjectionsConsumer is the effect stream consumer that writes the
// asynchronous projections of a store: its cursor is the position up to
// which they are applied, for every tenant.
//
//deadcode:keep an engine kind's API, called outside the release's public modules
func ProjectionsConsumer(store string) string { return kindcore.ProjectionsConsumer(store) }

// StoredType reports whether a type is stored as rows: aggregates and
// actors (inner entities live in the document of their aggregate).
//
//deadcode:keep an engine kind's API, called outside the release's public modules
func StoredType(ti *reasonr.TypeInfo) bool { return kindcore.StoredType(ti) }

// EntityCache is the engine's cache of entity records by identifier
// (compiler plan 0058), shared by the kinds: a kernel reads through the
// one in its KernelConfig, a kind's gateways keep one in front of their
// nodes.
type EntityCache = entitycache.Cache

// NewEntityCache returns an entity cache of limit bytes; limit <= 0 — none
// (nil).
func NewEntityCache(limit int64) *EntityCache { return entitycache.New(limit) }

// EntityCacheKey is the key of a record in an entity cache.
//
//deadcode:keep an engine kind's API, called outside the release's public modules
func EntityCacheKey(tenant port.Tenant, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value) string {
	return entitycache.Key(tenant, a, t, id)
}

// DefaultCacheSize is an entity cache's size by default: 256 MB.
const DefaultCacheSize = entitycache.DefaultSize

// ParseSize reads a size in bytes from the configuration: 256MB, 1GB, 64KB.
func ParseSize(s string) (int64, error) { return entitycache.ParseSize(s) }

// The reasons a record leaves an entity cache (reasonr_cache_dropped_total).
const (
	CacheDropChange   = entitycache.DropChange
	CacheDropConflict = entitycache.DropConflict
	CacheDropStale    = entitycache.DropStale
	CacheDropForget   = entitycache.DropForget
	CacheDropEpoch    = entitycache.DropEpoch
	CacheDropSize     = entitycache.DropSize
)
