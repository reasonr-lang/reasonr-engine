package kind

import (
	"context"

	"github.com/tycheg/reasonr-engine/port"
)

type afterPrepareKey struct{}

// WithAfterPrepare returns a context whose command calls f when its
// prepare is done, before its unit of work: a test holds the command there
// (RFC §27.1, meanwhile).
func WithAfterPrepare(ctx context.Context, f func()) context.Context {
	return context.WithValue(ctx, afterPrepareKey{}, f)
}

// AfterPrepare returns the function of WithAfterPrepare, or nil.
func AfterPrepare(ctx context.Context) func() {
	f, _ := ctx.Value(afterPrepareKey{}).(func())
	return f
}

type contextKey struct{}

// WithContext returns a context naming the bounded context a call reads
// and commits in (compiler plan 0050): a main store of contexts with
// stores of their own reads a response by key in that context's store.
func WithContext(ctx context.Context, boundedContext string) context.Context {
	return context.WithValue(ctx, contextKey{}, boundedContext)
}

// ContextOf returns the bounded context of WithContext, or "".
func ContextOf(ctx context.Context) string {
	c, _ := ctx.Value(contextKey{}).(string)
	return c
}

// StoreBits is where the number of a bounded context's own main store
// starts in a position it gives (compiler plan 0050): the store's own
// positions stay below 2^48, and a client's read-your-writes position
// names the stream it waits on.
const StoreBits = 48

// StorePosition is store number i's position p; 0 — the default store's.
func StorePosition(i int, p port.Position) port.Position {
	return port.Position(i)<<StoreBits | p
}

// SplitPosition is a position's store number (0 — the default store) and
// that store's own position.
func SplitPosition(p port.Position) (int, port.Position) {
	return int(p >> StoreBits), p & (1<<StoreBits - 1)
}
