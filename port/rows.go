package port

import (
	"context"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port/flags"
)

// The store ports of adapters (plan 0021, decision 5): a store writes,
// reads and searches rows; everything that needs the model — the state
// encoding, the index key values, personal data encryption and blind keys,
// the outbox, timer and request records — the engine does before it calls
// the store (engine/rows). The data layout of a store is the
// engine's: a row per entity or projection row with its state (canonical
// JSON without personal values), the ciphertexts of its personal values,
// their subjects and the index key columns.

// ColumnKind is how a key column holds its value; the store keeps the
// order of the model (strings bytewise, timestamps by nanoseconds,
// enumerations by number).
type ColumnKind uint8

const (
	ColInt     ColumnKind = iota // int64: int, bigint, date, time, duration, enum, a sequence id
	ColFloat                     // float64
	ColNumeric                   // string: the digits of a decimal
	ColNanos                     // string: a timestamp in Unix nanoseconds (it exceeds int64)
	ColText                      // string: a string, a string id
	ColBytes                     // []byte: bytes
	ColBool                      // bool
	ColUUID                      // [16]byte: uuid, Timer.Id, a uuid id
	ColOpaque                    // []byte: a composite value in the engine's binary encoding — equality only
	ColBlind                     // []byte: the blind value of a personal key (RFC §20) — equality only
	// ColWords is a string: the words of a string field in an @text index,
	// lowercase without accents and joined by spaces (compiler plan 0026).
	// It is searched by OpMatches only.
	ColWords
)

// Scalar is the value of a key or id column: nil (none), int64, float64,
// string, bool, []byte or [16]byte by its ColumnKind.
type Scalar = any

// Table is the layout of an entity or projection type in a store.
type Table struct {
	Type       string // the model type: Ordering.Order
	Projection bool
	ID         ColumnKind // the id column
	Keys       []Column   // the index key columns
	Indexes    []Index
	// Personal: rows have personal values (the sealed and subjects columns).
	Personal bool
	// Marks are the type's semantic annotations (compiler plan 0026):
	// recent, append, large; Plans.For considers them after the index's.
	Marks []string
	// Ordered: the order of the key columns and the id is the model's, so
	// the store may sort by them.
	Ordered bool
}

// Column is a key column.
type Column struct {
	Name string // k_customer, k_route__from
	Kind ColumnKind
	// Field is the personal field of a blind key column: forget erases the
	// column when the field's value is erased.
	Field string
}

// Index is an index of key columns ("id" is the id column).
type Index struct {
	Name    string
	Columns []string
	Desc    []bool // for each column: descending

	Unique bool
	// Text: an @text index of one ColWords column, searched by words.
	Text bool
	// Source is the index's name in the model (byCell), and Marks its
	// semantic annotations (recent, Geo.near): Plans.For chooses its plan
	// by them (compiler plan 0026).
	Source string
	Marks  []string
}

// Layout is a model's storage layout: what the store creates and checks.
type Layout struct {
	Model  string  // the model name: base or an extension
	Tables []Table // every stored type
	// Schema is the model schema (JSON); LastSchema returns it.
	Schema []byte
	// Rewrite lists the tables whose existing rows the engine rewrites
	// (a changed personal marking, a renamed personal field, data written
	// before encryption): EnsureSchema calls Rewriter on each of their rows.
	// The store also rewrites the rows of a table it adds key columns to.
	Rewrite []string
	// Replace lists the key columns ("Type.k_column") that changed between
	// blind and plain: the store drops and adds them again.
	Replace []string
}

// Row is an entity or projection row.
type Row struct {
	ID       Scalar
	Version  uint64
	State    []byte       // canonical JSON without personal values
	Sealed   []byte       // the ciphertexts of personal values: the engine's format
	Subjects []SubjectRef // the subjects of the personal values
	Keys     []Scalar     // the key columns in Table.Keys order
}

// Rewriter rewrites a stored row of table t: forget erases the values of
// forgotten subjects, a schema change fills new key columns and re-encrypts
// personal values. The store calls it in its transaction and writes a
// changed row (changed == true) with the next version.
type Rewriter func(ctx context.Context, tenant Tenant, t *Table, r Row) (out Row, changed bool, err error)

// CondOp is the operator of a search condition.
type CondOp uint8

const (
	OpEq CondOp = iota
	OpNe
	OpLt
	OpLe
	OpGt
	OpGe
	OpIn // Values holds the alternatives
	// OpMatches: Values holds the words of a term (strings), and each
	// begins a word of a ColWords column. A store that searches by words
	// declares it in Capabilities.Conds; otherwise the engine matches the
	// rows it reads.
	OpMatches
)

// Cond is a condition on a key column ("id" — the id column).
type Cond struct {
	Column string
	Op     CondOp
	Values []Scalar
}

// Order is a sort column ("id" — the id column).
type Order struct {
	Column string
	Desc   bool
}

// Query is a search of rows by key columns.
type Query struct {
	Table *Table
	Conds []Cond
	// Order is the order of rows; empty — any.
	Order []Order
	// After continues after the row with these values of the Order columns
	// (keyset pagination); nil — from the start.
	After []Scalar
	Limit int // < 0 — every row
}

// RowWrite writes a row whole.
type RowWrite struct {
	Table *Table
	Row   Row // Row.Version is the version the row had: 0 — a new row
	// Projection: a synchronous projection row: the store locks the row
	// and writes it with its stored version + 1, without a check.
	Projection bool
	// Key is the canonical JSON of the id: asynchronous projections keep
	// deletion marks by it.
	Key string
	// Increments, for a blind write (compiler plan 0032; a store with
	// Capabilities.Increments): the store adds each to the stored row with
	// no version check and writes the version + 1; a row that does not
	// exist is written as Row (the defaults with the increments) with
	// version 1.
	Increments []Increment
	// Ensure: the row is written only if it does not exist, and an existing
	// one is left as it is, unlocked (the row of a sharded counter, compiler
	// plan 0049, whose increments go to rows of their own).
	Ensure bool
}

// Increment is a counted field of a blind write: Delta added to the
// state's Field and, when the field is an index key, to its Column.
type Increment struct {
	Field  string     // the field's name in the state
	Column string     // the key column; "" — not a key
	Kind   ColumnKind // ColInt, ColFloat or ColNumeric
	Delta  Scalar     // int64, float64 or the digits of a decimal
	// Small: a 32-bit int, whose sum must fit; a sum that does not fails
	// the commit.
	Small bool
}

// RowDelete deletes a projection row.
type RowDelete struct {
	Table *Table
	ID    Scalar
	Key   string // the canonical JSON of the id
}

// TimerRecord is a timer of a unit of work.
type TimerRecord struct {
	ID       [16]byte
	At       time.Time // by the real clock
	Offset   time.Duration
	Entity   string // the entity type
	EntityID []byte // the id's canonical JSON
	Command  string
	Args     []byte // canonical JSON without personal values
	Sealed   []byte
}

// RequestRecord is an external request of a unit of work.
type RequestRecord struct {
	Key             [16]byte // the idempotency key
	System, Request string
	Args, Sealed    []byte
	Timer           *[16]byte // the deadline timer; nil — none
	// Trace is the traceparent of the call that sent the request; "" — none.
	Trace string
}

// UnitRecord is a unit of work prepared for a store.
type UnitRecord struct {
	Writes  []RowWrite
	Deletes []RowDelete
	// Timers to set; DeleteTimers to delete; Fired is the fired timer
	// deleted in the transaction (ErrTimerGone if it is gone).
	Timers       []TimerRecord
	DeleteTimers [][16]byte
	Fired        *[16]byte
	// Outbox is the effect stream record; nil — no work (a rejected
	// command): no outbox entry and no position.
	Outbox   []byte
	Requests []RequestRecord
	// Forget destroys the keys of the subjects and erases their values
	// through Rewrite in the tenant's rows of ForgetTables (the model's
	// tables with personal values).
	Forget       []SubjectRef
	ForgetTables []*Table
	Rewrite      Rewriter
	// Keys are the subject key versions the unit encrypted with: if one is
	// destroyed by now, the commit fails with ErrConflict.
	Keys []KeyVersion
	// NewKeys are the subject keys the unit created: the store writes them
	// in the transaction (version 1, or the next one over a tombstone of
	// the previous version); a key written by now in another way is
	// ErrConflict.
	NewKeys []WrappedKey
	// Fences are the bounded contexts whose records the unit changes
	// (compiler plan 0050, C5): while one is fenced (ContextFence) the
	// store refuses the unit as it refuses a fenced tenant's.
	Fences      []string
	Idempotency string // the retry key; Result gives its response until Expires
	// Result encodes the response with the unit's position (0 — no work);
	// nil — no response is stored.
	Result  func(pos Position) ([]byte, error)
	Expires time.Time
	Now     time.Time
}

// UniqueKeyViolation is a unique index violation at commit: the engine
// turns it into the index's business error.
type UniqueKeyViolation struct {
	Type, Index string
}

func (u *UniqueKeyViolation) Error() string {
	return "unique index " + u.Type + "." + u.Index + " violated"
}

// RowReader reads rows.
type RowReader interface {
	Load(ctx context.Context, tenant Tenant, t *Table, id Scalar) (Row, bool, error)
	Find(ctx context.Context, tenant Tenant, q *Query) ([]Row, error)
}

// RowBatchReader loads rows by identifier in one round trip (compiler plan
// 0056): the rows found, in the order of ids, a missing one left out. The
// engine calls it, instead of Load row by row, where it reads many rows it
// knows the identifiers of (a tenant's or a bounded context's move) — when
// LoadRows is on.
type RowBatchReader interface {
	LoadRows(ctx context.Context, tenant Tenant, t *Table, ids []Scalar) ([]Row, error)
}

// InOrder puts the rows a store found in the order of ids, each once, for
// RowBatchReader: a store's answer comes in its own order.
func InOrder(found []Row, ids []Scalar) []Row {
	by := make(map[any]int, len(found))
	for i, r := range found {
		by[ScalarKey(r.ID)] = i
	}
	out := make([]Row, 0, len(found))
	for _, id := range ids {
		k := ScalarKey(id)
		if i, ok := by[k]; ok {
			out = append(out, found[i])
			delete(by, k)
		}
	}
	return out
}

// ScalarKey is a scalar as a map key: bytes as a string.
func ScalarKey(s Scalar) any {
	if b, ok := s.([]byte); ok {
		return string(b)
	}
	return s
}

// LoadRows switches the engine to RowBatchReader where a store has it.
var LoadRows = flags.Declare(&flags.Flag{
	Name: "port.loadRows", Owner: "reasonr-engine", Since: "0.7.11", On: "0.8.0", Remove: "0.8.2",
	Doc: "Load a batch of rows in one round trip (port.RowBatchReader) where the engine reads many rows by identifier",
})

// RowStore is the main transactional row store.
type RowStore interface {
	RowReader
	NextSequence(ctx context.Context, tenant Tenant, typ string, n int) (int64, error)
	// Commit writes a unit of work in one transaction: versions
	// (ErrConflict), the fired timer (ErrTimerGone), uniqueness
	// (*UniqueKeyViolation), the keys, forget, the outbox (its position is
	// returned), the requests and the response by key (ErrDuplicateKey).
	Commit(ctx context.Context, tenant Tenant, u *UnitRecord) (Position, error)
	// Remembered returns the response stored by key, not expired at now; nil — none.
	Remembered(ctx context.Context, tenant Tenant, key string, now time.Time) ([]byte, error)
	Capabilities() Capabilities
}

// LeasedTimerRecord is a leased timer.
type LeasedTimerRecord struct {
	Tenant Tenant
	TimerRecord
	Attempts int
}

// TimerStore holds fired timers with leases.
type TimerStore interface {
	Lease(ctx context.Context, req LeaseRequest) ([]LeasedTimerRecord, error)
	Retry(ctx context.Context, tenant Tenant, id [16]byte, at time.Time) error
	Dead(ctx context.Context, tenant Tenant, id [16]byte, reason string) error
}

// OutboxRecord is a committed unit of work in the effect stream.
type OutboxRecord struct {
	Tenant   Tenant
	Position Position
	Payload  []byte
}

// Outbox gives the committed units of work by position.
type Outbox interface {
	Read(ctx context.Context, from Position, limit int) ([]OutboxRecord, error)
	Wait(ctx context.Context, after Position) error
}

// OutboxTrimmer deletes the outbox entries the effect stream no longer
// needs (optional for an Outbox): those at positions no greater than upto
// (every consumer has processed them) written before before, except the
// positions of dead letters, which a retry reads again. It returns the
// number deleted.
type OutboxTrimmer interface {
	Trim(ctx context.Context, upto Position, before time.Time) (int64, error)
}

// AsyncProjections is a store of projections written from the effect
// stream. Apply writes the rows of the unit at position pos (version pos)
// unless the row or its deletion mark is newer, then erases the values of
// the subjects forget lists in the rows of the tables forgetTables through
// rewrite; a repeated position changes nothing.
type AsyncProjections interface {
	RowReader
	Apply(ctx context.Context, tenant Tenant, pos Position, writes []RowWrite, deletes []RowDelete,
		forget []SubjectRef, forgetTables []*Table, rewrite Rewriter) error
	Applied(ctx context.Context, tenant Tenant) (Position, error)
	Capabilities() Capabilities
}

// ProjectionRow is an asynchronous projection row of a batch: a write, or a
// deletion (Delete, by Row.ID), at the position Pos — the row's new
// version.
type ProjectionRow struct {
	Pos    Position
	Table  *Table
	Key    string // the canonical JSON of the id: deletion marks are kept by it
	Row    Row
	Delete bool
}

// ProjectionBatch is a tenant's part of a batch of units of work: its rows
// and its last position, recorded as applied.
type ProjectionBatch struct {
	Tenant   Tenant
	Position Position
	Rows     []ProjectionRow
}

// BatchProjections is an asynchronous projection store that applies the
// rows of several units of work in one transaction (a batch of the effect
// stream): a row is applied only if its position is greater than its
// version and its deletion mark, as by Apply.
type BatchProjections interface {
	ApplyBatch(ctx context.Context, batch []ProjectionBatch) error
}

// EventRecord is an event in the event store.
type EventRecord struct {
	Tenant   Tenant
	Position Position
	Entity   int // the entity's number in the unit
	Seq      int // the event's number
	Type     string
	ID       []byte // the entity id's canonical JSON
	Version  uint64
	Name     string
	Args     []byte // canonical JSON, personal ones null
	Sealed   []byte
	At       time.Time
	// By is who made the event's unit of work (compiler plan 0049); "" —
	// not kept.
	By string
	// Moved is when an import brought an archived event from another
	// system; Reconstructed — the import made it of a fact the source kept
	// only as a state (compiler plan 0068).
	Moved         time.Time
	Reconstructed bool
}

// CallRecord is a unit of work's call in the call journal (compiler plan
// 0051, G1): the command, the fired timer or the event an ACL reacted to,
// by its type, its entity's id and its method; its arguments as canonical
// JSON, personal ones null and sealed beside them; Meta the rest of it as
// JSON — the caller, the clock, the identifiers issued, the program.
type CallRecord struct {
	Tenant   Tenant
	Position Position
	Kind     string
	Type     string
	ID       []byte
	Method   string
	Args     []byte
	Sealed   []byte
	At       time.Time
	By       string
	Meta     []byte
}

// CallQuery selects journaled calls: the one of a unit (Position), or an
// entity's (Type and ID), newest first, up to Limit (0 — 100).
type CallQuery struct {
	Position Position
	Type     string
	ID       []byte
	Limit    int
}

// CallLog is the call journal, kept beside the event store.
type CallLog interface {
	AppendCalls(ctx context.Context, calls []CallRecord) error
	ReadCalls(ctx context.Context, tenant Tenant, q CallQuery) ([]CallRecord, error)
	// DropCalls deletes the calls of the units before the moment (the
	// journal's retention): how many.
	DropCalls(ctx context.Context, before time.Time) (int64, error)
}

// EventLog is the event store; it gives the bus its events (EventFeed).
type EventLog interface {
	Append(ctx context.Context, events []EventRecord) error
}

// QueuedRequest is a leased external request.
type QueuedRequest struct {
	Tenant    Tenant
	Position  Position
	At        time.Time
	Request   RequestRecord
	Deadline  time.Time
	TimerGone bool
	Attempts  int
}

// Requests is the queue of external requests in the main store.
type Requests interface {
	LeaseRequests(ctx context.Context, now time.Time, limit int, ttl time.Duration) ([]QueuedRequest, error)
	RequestDone(ctx context.Context, tenant Tenant, key [16]byte) error
	RetryRequest(ctx context.Context, tenant Tenant, key [16]byte, at time.Time, reason string) error
}

// RowSink writes entity rows in batches without locks (kind.EntitySink of
// a kind that keeps its entities in memory): a row is written only if its
// version is greater than the stored one.
type RowSink interface {
	PutRows(ctx context.Context, tenant Tenant, rows []RowWrite) error
}

// TenantRows are a tenant's rows of a batch.
type TenantRows struct {
	Tenant Tenant
	Rows   []RowWrite
}

// RowBatchSink is a row sink that writes the rows of several tenants in
// one transaction, by the rules of PutRows.
type RowBatchSink interface {
	PutRowsBatch(ctx context.Context, batch []TenantRows) error
}

// TimerExport is the state of a tenant a transfer moves between engines.
type TimerExport struct {
	Timers    []TimerRecord
	Sequences map[string]int64 // by type
}

// Transfer moves a tenant's timers and counters.
type Transfer interface {
	ExportTimers(ctx context.Context, tenant Tenant) (TimerExport, error)
	ImportSequences(ctx context.Context, tenant Tenant, seqs map[string]int64) error
	ClearTimers(ctx context.Context, tenant Tenant) error
}

// Schemas is a store that needs the layout in advance.
type Schemas interface {
	// LastSchema returns the schema of the model written last; nil — never deployed.
	LastSchema(ctx context.Context, model string) ([]byte, error)
	// EnsureSchema creates the missing tables, key columns and indexes, has
	// the rows of Layout.Rewrite rewritten (for the tenants), and records the
	// schema.
	EnsureSchema(ctx context.Context, l *Layout, tenants []Tenant, rewrite Rewriter) error
}

// KeyFinisher is a store that fills again, after a rollout, the key
// columns a migration added on tables with rows (reasonrd migrate
// --finish, compiler plan 0046): the previous release, running until the
// rollout ended, wrote rows without them. It returns the rows rewritten.
type KeyFinisher interface {
	FinishKeys(ctx context.Context, l *Layout, tenants []Tenant, rewrite Rewriter) (int64, error)
}

// SchemaPlanner is a store that tells what EnsureSchema would do without
// doing it (reasonrd migrate --plan, compiler plan 0042 §6): its statements,
// each with the time it took in a transaction then rolled back, and the
// rows rewritten after it.
type SchemaPlanner interface {
	PlanSchema(ctx context.Context, l *Layout, tenants []Tenant, rewrite Rewriter) (*SchemaPlan, error)
}

// SchemaPlan is a schema change as planned.
type SchemaPlan struct {
	Steps []SchemaStep
	// Rewrite is a table's rows rewritten after the change (a changed
	// personal marking, a key column between blind and plain).
	Rewrite map[string]int64
	// Later are the steps run after the change's transaction, taking no
	// lock writes wait on (compiler plan 0046): an index on a table with
	// rows built concurrently, new key columns filled a page at a time.
	Later []SchemaStep
}

// SchemaStep is a statement of a schema change: the times it ran in a row
// (a row's rewrite repeats one) and their time.
type SchemaStep struct {
	Statement string
	Times     int
	Took      time.Duration
	// Blocks are the tables whose writes wait from this statement until
	// the change commits (compiler plan 0046): the locks it took that a
	// write conflicts with, on tables that existed before the change.
	Blocks []TableLock
}

// TableLock is a lock a schema change holds on a table until it commits.
type TableLock struct {
	Table string
	// Mode is the store's name of the lock; Reads: reads wait too.
	Mode  string
	Reads bool
	// Rows is the table's size as the store estimates it.
	Rows int64
}

// EventHistory reads the event log of one entity newest first (compiler
// plan 0028: history(id, pageReq)).
type EventHistory interface {
	// History returns up to limit events of the entity of type typ with
	// the identifier id (canonical JSON) older than before, newest first:
	// by position, then by event number, both descending.
	History(ctx context.Context, tenant Tenant, typ string, id []byte, before HistoryCursor, limit int) ([]EventRecord, error)
}

// HistoryCursor is a place in an entity's history; the zero cursor is the
// newest end. A cursor at position 0 is a place in the archived history
// (HistoryArchive), its numbers start at 1.
type HistoryCursor struct {
	Position Position
	Seq      int
}

// Before reports whether an event at (pos, seq) is older than the cursor.
func (c HistoryCursor) Before(pos Position, seq int) bool {
	return c == HistoryCursor{} || pos < c.Position || pos == c.Position && seq < c.Seq
}

// HistoryArchive keeps the history a logical import brought (RFC §32): the
// events of a tenant before its first unit of work. An archived event has
// no position (0) and its own number (Seq, from 1, in the order of time);
// EventHistory reads the archive after the tenant's own events, the bus and
// the reactions never see it. Personal arguments are not archived (null).
type HistoryArchive interface {
	// ArchiveEvents adds events to a tenant's archive; a repeated number is
	// skipped.
	ArchiveEvents(ctx context.Context, events []EventRecord) error
	// ArchivedEvents passes a tenant's archive to fn in the order of the
	// numbers.
	ArchivedEvents(ctx context.Context, tenant Tenant, fn func(EventRecord) error) error
}

// UsageStore keeps which parts of each program ran (compiler plan 0051,
// G6): per program (its hash), its units' names once, and per period — a
// day, or a month past the window — the bits of the units that ran,
// OR-ed by every process's flush.
type UsageStore interface {
	// PutUsageBits ORs bits into the program's row of the day; units are the
	// program's units' names as JSON, kept the first time.
	PutUsageBits(ctx context.Context, program string, day time.Time, units []byte, bits []byte) error
	// UsageBits are the rows of the periods from since on, and the programs'
	// units.
	UsageBits(ctx context.Context, since time.Time) ([]UsageRow, map[string][]byte, error)
	// MergeUsageBits merges the days before the moment into their months.
	MergeUsageBits(ctx context.Context, before time.Time) error
}

// UsageRow is a program's bits of a period: Day is its first day, Month
// whether it is a month's.
type UsageRow struct {
	Program string
	Day     time.Time
	Month   bool
	Bits    []byte
}
