package kindcore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Executor is the topology boundary: a transport calls it without knowing
// where the command runs — in this process's kernel, in another process
// or in the in-memory engine. The arguments are already decoded by the
// schema, the caller is authenticated.
type Executor interface {
	Catalog // tenant models: for codecs, OpenAPI, Protobuf
	// Command runs a command and commits its unit of work. error is an
	// execution or infrastructure fault (internalError); business errors
	// are in CommandResult.Errors.
	Command(ctx context.Context, req *CommandRequest) (*CommandResult, error)
	// Query runs a query. With After it waits until the asynchronous
	// projections apply the position; if they do not — ErrNotReady.
	Query(ctx context.Context, req *QueryRequest) (*reasonr.QueryOutcome, error)
	// Subscribe subscribes to an actor's notifications from other actors.
	Subscribe(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, actor reasonr.Value) (Subscription, error)
}

// CommandRequest is a command call. The executor sets Call.Now by its own
// clock and Call.Caller.Tenant by Tenant.
type CommandRequest struct {
	Tenant port.Tenant
	Call   reasonr.CommandCall // the arguments are in Call.Arena
	// Idempotency is the retry key (Idempotency-Key): the response is
	// stored with the unit of work, and a retry gets the same response. ""
	// — no key.
	Idempotency string
	// Prepared: the call carries its prepared values — a kind that runs
	// commands outside the kernel admitted it (Admitter), and its prepare
	// ran there — so the kernel does not run prepare again (plan 0026).
	Prepared bool
	// Schema is the schema the transport encoded the call with (the
	// executor's Schema at the request's start); nil — the executor's
	// current one. A kind that changes a tenant's program while running
	// translates a call of the previous one (RFC §32).
	Schema *reasonr.Schema
}

// CommandResult is a command response. The values lie in Arena and are
// valid until Release.
type CommandResult struct {
	// Errors are business errors: the effects are dropped (RFC §30.2).
	Errors []reasonr.BusinessError
	// Notifications go to the command initiator: the transport returns them
	// in the response. Notifications to other actors went through NotificationHub.
	Notifications []reasonr.Notification
	// Position is the position of the committed unit of work; 0 if rejected.
	Position port.Position
	// Replayed: the response is taken by the idempotency key, the command did not run.
	Replayed bool
	// ID is the identifier the engine issued to a create command (RFC
	// §10.3); None for other commands and rejected ones.
	ID    reasonr.Value
	Arena *reasonr.Arena
	// Outcome is the interpreter result that owns Arena (the unit of work —
	// for tests and debugging); nil — Arena is taken from reasonr.GetArena.
	Outcome *reasonr.Outcome
}

// Release frees the response arena. A repeated call does nothing.
func (r *CommandResult) Release() {
	switch {
	case r.Outcome != nil:
		r.Outcome.Release()
	case r.Arena != nil:
		reasonr.PutArena(r.Arena)
	}
	r.Outcome, r.Arena = nil, nil
}

// QueryRequest is a query call.
type QueryRequest struct {
	Tenant port.Tenant
	Call   reasonr.QueryCall
	// After is the position the asynchronous projections must apply before
	// reading; 0 — read at once (RFC §31.3).
	After port.Position
	// Via, for a primitive's query parameter (an EntityPicker's search), is
	// the method of the place the primitive belongs to: a configurable actor
	// permitted that method may run the search without its own permission.
	// The search's access and scopes still apply.
	Via *Method
	// Schema is the schema the transport encoded the call with, as
	// CommandRequest's.
	Schema *reasonr.Schema
}

// Method names a method of a type.
type Method struct {
	Type   reasonr.TypeRef
	Method reasonr.MethodRef
}

// Subscription is a subscription to an actor's notifications.
type Subscription interface {
	// C returns the notification channel; it closes with the subscription.
	C() <-chan Delivery
	Close() error
}

// Delivery is a notification delivered to a subscriber, in its own arena.
type Delivery struct {
	Notification reasonr.Notification
	Arena        *reasonr.Arena
}

// ChangesKey is the recipient of the tenant's change signals (compiler plan
// 0027): after a unit of work changes records, the engine sends a
// notification with Owner 0 and the position as the only argument to this
// key, and live screens reread their data.
const ChangesKey = "*changes*"

// IsChange reports whether a delivered notification is a change signal.
func IsChange(n reasonr.Notification) bool { return n.Owner == 0 }

// ChangeOf reads a change signal: the position and the changed types.
func ChangeOf(tenant port.Tenant, a *reasonr.Arena, n reasonr.Notification) (port.ChangeBatch, bool) {
	if !IsChange(n) {
		return port.ChangeBatch{}, false
	}
	vals := a.Elems(n.Args.Value())
	if len(vals) == 0 {
		return port.ChangeBatch{}, false
	}
	b := port.ChangeBatch{Tenant: tenant, Position: port.Position(vals[0].Int())}
	for _, v := range vals[1:] {
		if v.Kind == reasonr.KindBytes {
			// The keys of the records the unit wrote (compiler plan 0058),
			// the last argument; a malformed one leaves the types alone.
			b.Keys, _ = DecodeChangeKeys(b.Types, a.Data(v))
			continue
		}
		b.Types = append(b.Types, a.Text(v))
	}
	return b, true
}

// EncodeChangeKeys writes the keys of a change signal: per key, its type's
// index among types, its identifier and its version.
func EncodeChangeKeys(types []string, keys []port.ChangeKey) []byte {
	var b []byte
	b = binary.AppendUvarint(b, uint64(len(keys)))
	for _, k := range keys {
		b = binary.AppendUvarint(b, uint64(slices.Index(types, k.Type)))
		b = binary.AppendUvarint(b, uint64(len(k.ID)))
		b = append(b, k.ID...)
		b = binary.AppendUvarint(b, k.Version)
	}
	return b
}

// DecodeChangeKeys reads what EncodeChangeKeys wrote.
func DecodeChangeKeys(types []string, b []byte) ([]port.ChangeKey, error) {
	bad := errors.New("a malformed change key")
	next := func() (uint64, bool) {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			return 0, false
		}
		b = b[n:]
		return v, true
	}
	count, ok := next()
	if !ok || count > uint64(len(b)) {
		return nil, bad
	}
	keys := make([]port.ChangeKey, 0, count)
	for range count {
		ti, ok1 := next()
		n, ok2 := next()
		if !ok1 || !ok2 || ti >= uint64(len(types)) || n > uint64(len(b)) {
			return nil, bad
		}
		// A copy: b is the signal's arena's, which its unit of work reuses
		// while the feed's subscribers read the keys.
		id := bytes.Clone(b[:n])
		b = b[n:]
		v, ok := next()
		if !ok {
			return nil, bad
		}
		keys = append(keys, port.ChangeKey{Type: types[ti], ID: id, Version: v})
	}
	return keys, nil
}

// ChangeSink is a kernel that hears of changes committed elsewhere at once,
// such as a gateway's kernel of the units its commands committed: it drops
// what it cached of them (compiler plan 0029).
type ChangeSink interface {
	Changed(b port.ChangeBatch)
}

// FileStore keeps the content of uploaded files (compiler plan 0028): a
// command takes a file by its value, a query returns it, and the API serves
// the content by the file's identifier.
type FileStore interface {
	// Put stores a file of at most max bytes uploaded by owner (FileOwner)
	// and returns its value.
	Put(ctx context.Context, tenant port.Tenant, name, media, owner string, r io.Reader, max int64) (reasonr.File, error)
	// Open returns a file's content; the caller closes it.
	Open(ctx context.Context, tenant port.Tenant, id string) (io.ReadCloser, reasonr.File, error)
	// Stat returns a file's value; ErrNoFile when there is none.
	Stat(ctx context.Context, tenant port.Tenant, id string) (reasonr.File, error)
	// Owner returns who uploaded a file; ErrNoFile when there is none.
	Owner(ctx context.Context, tenant port.Tenant, id string) (string, error)
	// Attach marks files a command took: Sweep keeps them.
	Attach(ctx context.Context, tenant port.Tenant, ids []string) error
	// Sweep deletes the uploads no command took that were stored before
	// the time, and returns how many.
	Sweep(ctx context.Context, before time.Time) (int, error)
}

// FileCensus is a file store whose taken files are released when no row
// references them (compiler plan 0049): the api role counts the rows'
// references every few hours. A released file is swept as an upload no
// command took, FileKeep after its release, unless a census or a command
// takes it again first.
type FileCensus interface {
	// Census releases the tenant's taken files not in refs, takes again its
	// released files in refs, and returns how many it released.
	Census(ctx context.Context, tenant port.Tenant, refs map[string]bool) (int, error)
}

// FileSealer is a file store that seals the file of a sensitive field with
// its subject's key (compiler plan 0049): the kernel seals a file a command
// puts into one before the commit; forget destroys the key, and the file
// reads as none.
type FileSealer interface {
	SealFor(ctx context.Context, tenant port.Tenant, id string, subject port.SubjectRef) error
}

// FileRestorer is a file store that takes a file with its value as it is:
// reasonrd import brings back the files of an export with their
// identifiers (RFC §32). A restored file is taken: the sweep keeps it.
type FileRestorer interface {
	Restore(ctx context.Context, tenant port.Tenant, f reasonr.File, data []byte) error
}

// FileOwner is who uploads a file: the caller's subject and roles, as the
// file check of a command compares them.
func FileOwner(a *reasonr.Arena, c reasonr.Caller) string {
	var b strings.Builder
	if c.Subject.Kind != reasonr.KindNone {
		b.WriteString(a.Format(c.Subject))
	}
	for _, r := range c.Roles {
		b.WriteString(" role=" + r)
	}
	return b.String()
}

// ErrNoFile: the tenant has no such file.
var ErrNoFile = errors.New("no such file")

// ErrTestFile: a test's file without content (file(name:, media:, size:)
// of a *.test.rr), which a store of a test mode engine knows by its id: a
// command keeps the value it was given.
var ErrTestFile = errors.New("a test's file")

// ErrFileTooLarge: the upload is larger than allowed.
var ErrFileTooLarge = errors.New("the file is too large")
