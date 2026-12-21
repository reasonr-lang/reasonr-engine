package host

import (
	"context"
	"errors"
	"fmt"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// UnavailableWait is how long a request the store answered unavailable for
// now is repeated before the transports answer 503 (compiler plan 0046,
// Z4): a primary's switchover lasts about a second, which then costs the
// user that second rather than the apps' growing waits between repeats.
var UnavailableWait = 3 * time.Second

// DefaultCallTimeout bounds one attempt of a call on the stores
// (limits.call_timeout): a store that hangs — a network that drops the
// packets, a proxy gone — answers nothing, and the call would wait for the
// caller to go away.
const DefaultCallTimeout = 15 * time.Second

// unavailableRetry repeats a request, every 100 ms, while the store is
// unavailable for now. A query always; a command only with its
// idempotency key: its response is stored with its unit of work, so a
// commit whose answer was lost is not made twice.
type unavailableRetry struct {
	kind.Executor
	// Timeout bounds each attempt (limits.call_timeout); 0 — DefaultCallTimeout.
	Timeout time.Duration
}

func (r unavailableRetry) Command(ctx context.Context, req *kind.CommandRequest) (*kind.CommandResult, error) {
	if req.Idempotency == "" {
		return attempt(ctx, r.Timeout, func(ctx context.Context) (*kind.CommandResult, error) { return r.Executor.Command(ctx, req) })
	}
	return repeatUnavailable(ctx, r.Timeout, func(ctx context.Context) (*kind.CommandResult, error) { return r.Executor.Command(ctx, req) })
}

func (r unavailableRetry) Query(ctx context.Context, req *kind.QueryRequest) (*reasonr.QueryOutcome, error) {
	return repeatUnavailable(ctx, r.Timeout, func(ctx context.Context) (*reasonr.QueryOutcome, error) { return r.Executor.Query(ctx, req) })
}

// Features keeps the executor's feature flags visible to the transports.
func (r unavailableRetry) Features() kind.FeatureSource {
	if fx, ok := r.Executor.(ports.FeatureExecutor); ok {
		return fx.Features()
	}
	return nil
}

func repeatUnavailable[T any](ctx context.Context, timeout time.Duration, f func(context.Context) (T, error)) (T, error) {
	deadline := time.Now().Add(UnavailableWait)
	for {
		v, err := attempt(ctx, timeout, f)
		if err == nil || !port.Unavailable(err) || !time.Now().Before(deadline) {
			return v, err
		}
		select {
		case <-ctx.Done():
			return v, err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// attempt runs f once within timeout: an attempt the stores did not answer
// in time is unavailable for now, as one they refused.
func attempt[T any](ctx context.Context, timeout time.Duration, f func(context.Context) (T, error)) (T, error) {
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	actx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	v, err := f(actx)
	if err != nil && ctx.Err() == nil && errors.Is(actx.Err(), context.DeadlineExceeded) && !port.Unavailable(err) {
		err = fmt.Errorf("%w: the stores did not answer in %s: %w", port.ErrUnavailable, timeout, err)
	}
	return v, err
}
