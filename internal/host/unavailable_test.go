package host

import (
	"context"
	"fmt"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// flaky is a store switching over: unavailable for the first calls.
type flaky struct {
	kind.Executor
	calls, failing int
}

func (f *flaky) Command(context.Context, *kind.CommandRequest) (*kind.CommandResult, error) {
	if f.calls++; f.calls <= f.failing {
		return nil, fmt.Errorf("commit: %w", port.ErrUnavailable)
	}
	return &kind.CommandResult{}, nil
}

func (f *flaky) Query(context.Context, *kind.QueryRequest) (*reasonr.QueryOutcome, error) {
	if f.calls++; f.calls <= f.failing {
		return nil, fmt.Errorf("load: %w", port.ErrUnavailable)
	}
	return &reasonr.QueryOutcome{}, nil
}

// A switchover's moment is waited out in the engine (compiler plan 0046,
// Z4): a query and a command with its key pass; a command without a key,
// which a repeat could make twice, is not repeated; a store unavailable
// for longer is answered unavailable.
func TestUnavailableRetry(t *testing.T) {
	ctx := context.Background()
	f := &flaky{failing: 3}
	if _, err := (unavailableRetry{Executor: f}).Query(ctx, &kind.QueryRequest{}); err != nil || f.calls != 4 {
		t.Fatalf("query: %v after %d calls", err, f.calls)
	}
	f = &flaky{failing: 3}
	if _, err := (unavailableRetry{Executor: f}).Command(ctx, &kind.CommandRequest{Idempotency: "k"}); err != nil || f.calls != 4 {
		t.Fatalf("command with a key: %v after %d calls", err, f.calls)
	}
	f = &flaky{failing: 3}
	if _, err := (unavailableRetry{Executor: f}).Command(ctx, &kind.CommandRequest{}); !port.Unavailable(err) || f.calls != 1 {
		t.Fatalf("command without a key: %v after %d calls", err, f.calls)
	}
	defer func(w time.Duration) { UnavailableWait = w }(UnavailableWait)
	UnavailableWait = 250 * time.Millisecond
	f = &flaky{failing: 1000}
	if _, err := (unavailableRetry{Executor: f}).Query(ctx, &kind.QueryRequest{}); !port.Unavailable(err) || f.calls > 5 {
		t.Fatalf("a long stop: %v after %d calls", err, f.calls)
	}
}

// hung is a store that answers nothing: a dropped network, a proxy gone.
type hung struct{ kind.Executor }

func (hung) Command(ctx context.Context, _ *kind.CommandRequest) (*kind.CommandResult, error) {
	<-ctx.Done()
	return nil, fmt.Errorf("commit: %w", ctx.Err())
}

func (hung) Query(ctx context.Context, _ *kind.QueryRequest) (*reasonr.QueryOutcome, error) {
	<-ctx.Done()
	return nil, fmt.Errorf("vm: Env.Load: %w", ctx.Err())
}

// A store that hangs is unavailable after limits.call_timeout, not an
// execution fault when the caller gives up; a caller gone stays its own
// cancellation.
func TestCallTimeout(t *testing.T) {
	defer func(w time.Duration) { UnavailableWait = w }(UnavailableWait)
	UnavailableWait = 0
	r := unavailableRetry{Executor: hung{}, Timeout: 30 * time.Millisecond}
	if _, err := r.Query(context.Background(), &kind.QueryRequest{}); !port.Unavailable(err) {
		t.Fatalf("query: %v", err)
	}
	if _, err := r.Command(context.Background(), &kind.CommandRequest{}); !port.Unavailable(err) {
		t.Fatalf("command: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Query(ctx, &kind.QueryRequest{}); port.Unavailable(err) {
		t.Fatalf("a caller gone: %v", err)
	}
}
