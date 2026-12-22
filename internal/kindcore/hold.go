package kindcore

import (
	"context"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/port"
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

type operatorKey struct{}

// WithOperator names the operator who sends a call as someone (reasonrd
// call, compiler plan 0051): the unit's history says the call was the
// operator's.
func WithOperator(ctx context.Context, operator string) context.Context {
	return context.WithValue(ctx, operatorKey{}, operator)
}

// OperatorOf returns the operator of WithOperator, or "".
func OperatorOf(ctx context.Context) string {
	o, _ := ctx.Value(operatorKey{}).(string)
	return o
}

// ByOperator is the suffix of a unit's By when an operator sent its call:
// "Drivers.Driver:… by operator ann".
const ByOperator = " by operator "

type impersonatorKey struct{}

// WithImpersonator names the real caller of a call made acting as someone
// else (X-Reasonr-Act-As, RFC §19): the unit's By keeps both, so the
// history and an audit over [T.events] see who did it. by's values are in
// the call's arena.
func WithImpersonator(ctx context.Context, by reasonr.Caller) context.Context {
	return context.WithValue(ctx, impersonatorKey{}, by)
}

// ImpersonatorOf returns the caller of WithImpersonator, or false.
func ImpersonatorOf(ctx context.Context) (reasonr.Caller, bool) {
	c, ok := ctx.Value(impersonatorKey{}).(reasonr.Caller)
	return c, ok
}

// ByImpersonator is the suffix of a unit's By when its caller acted as
// someone else: "Riders.Rider:… impersonated by Auth.User:…".
const ByImpersonator = " impersonated by "

// CallerOfBy is the caller a unit's By names, without the operator or the
// impersonator who sent the call for it.
func CallerOfBy(by string) string {
	by, _, _ = strings.Cut(by, ByOperator)
	by, _, _ = strings.Cut(by, ByImpersonator)
	return by
}
