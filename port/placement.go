package port

import (
	"context"
	"errors"
)

// A tenant's own main store (compiler plan 0047, A8): a large client's
// tenant may keep its tables, timers, outbox, keys and sequences in a
// cluster of its own. reasonrd tenant move copies it there while it works,
// then holds its commits for the seconds the last units take and switches
// it. The store it left refuses its commits from then on, naming the store
// it went to, and every engine process routes it there.

// TenantMoved is the error of a main store that holds a tenant: To is the
// store the tenant went to; "" — it is being moved, its commits wait (the
// error is ErrUnavailable: the API repeats the call, the apps repeat it).
type TenantMoved struct {
	Tenant Tenant
	To     string
}

func (e *TenantMoved) Error() string {
	if c, ok := FencedContext(e.Tenant); ok {
		if e.To == "" {
			return "bounded context " + c + " is being moved to another main store"
		}
		return "bounded context " + c + " moved to the main store " + e.To
	}
	if e.To == "" {
		return "tenant " + string(e.Tenant) + " is being moved to another main store"
	}
	return "tenant " + string(e.Tenant) + " moved to the main store " + e.To
}

// Unwrap: a tenant being moved is unavailable for now.
func (e *TenantMoved) Unwrap() error {
	if e.To == "" {
		return ErrUnavailable
	}
	return nil
}

// ContextFence is the fence of a bounded context moved between main stores
// (reasonrd context move, compiler plan 0050, C5): a fence of every tenant's
// units of the context, kept with the tenants' — a store refuses them as
// TenantMoved{Tenant: ContextFence(c)}.
func ContextFence(c string) Tenant { return Tenant("@" + c) }

// FencedContext is the bounded context of a context's fence; ok is false
// for a tenant's.
func FencedContext(t Tenant) (string, bool) {
	if len(t) > 1 && t[0] == '@' {
		return string(t[1:]), true
	}
	return "", false
}

// MovedTo is the store a tenant went to by err; "" — err is not a move.
func MovedTo(err error) (to string, held bool) {
	var m *TenantMoved
	if !errors.As(err, &m) {
		return "", false
	}
	return m.To, m.To == ""
}

// TenantPlacement is a main store tenants move from and to.
type TenantPlacement interface {
	// Fence holds a tenant: its commits and sequence numbers in this store
	// wait for the running ones, then refuse with TenantMoved{To: to}
	// ("" — held while it is moved). Unfence lets them in again (a tenant
	// moved back).
	Fence(ctx context.Context, tenant Tenant, to string) error
	Unfence(ctx context.Context, tenant Tenant) error
	// Fenced are the tenants the store refuses, by the store each went to
	// ("" — held).
	Fenced(ctx context.Context) (map[Tenant]string, error)
	// LastPosition is the position of the store's last unit of work;
	// RaisePositions numbers its next units above after, so a tenant's
	// positions keep growing in the store it moves to.
	LastPosition(ctx context.Context) (Position, error)
	RaisePositions(ctx context.Context, after Position) error
	// DropMoved deletes the rows the store keeps for a tenant as its main
	// store — entities, projections, timers, keys, requests, responses,
	// events and history — but its fence and its analytics, which may be
	// here too.
	DropMoved(ctx context.Context, tenant Tenant) error
}

// KeyTransfer is a key store whose tenant's keys move with it: the tenant
// key and every subject key as they are wrapped, so what the effect
// stream's stores sealed with them opens in the store the tenant moved to.
type KeyTransfer interface {
	// AllSubjectKeys are a tenant's subject keys and tombstones.
	AllSubjectKeys(ctx context.Context, tenant Tenant) ([]WrappedKey, error)
	// PutKeys keeps a tenant's key (unless it has one) and its subject
	// keys: a newer version or a tombstone replaces the kept one.
	PutKeys(ctx context.Context, tenant Tenant, tenantKey []byte, subjects []WrappedKey) error
}

// ContextDrop is a main store bounded contexts move from (reasonrd context
// move --drop-old, compiler plan 0050, C5).
type ContextDrop interface {
	// DropContext deletes the rows the store keeps for a tenant's bounded
	// context — its entities, projections, timers, counters and events —
	// but its fence.
	DropContext(ctx context.Context, tenant Tenant, cx string) error
}
