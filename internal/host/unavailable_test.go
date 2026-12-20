package host

import (
	"context"
	"fmt"
	"testing"
	"time"

	reasonr "github.com/tycheg/reasonr-compiler"
	kind "github.com/tycheg/reasonr-engine/internal/kindcore"
	"github.com/tycheg/reasonr-engine/port"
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
	if _, err := (unavailableRetry{f}).Query(ctx, &kind.QueryRequest{}); err != nil || f.calls != 4 {
		t.Fatalf("query: %v after %d calls", err, f.calls)
	}
	f = &flaky{failing: 3}
	if _, err := (unavailableRetry{f}).Command(ctx, &kind.CommandRequest{Idempotency: "k"}); err != nil || f.calls != 4 {
		t.Fatalf("command with a key: %v after %d calls", err, f.calls)
	}
	f = &flaky{failing: 3}
	if _, err := (unavailableRetry{f}).Command(ctx, &kind.CommandRequest{}); !port.Unavailable(err) || f.calls != 1 {
		t.Fatalf("command without a key: %v after %d calls", err, f.calls)
	}
	defer func(w time.Duration) { UnavailableWait = w }(UnavailableWait)
	UnavailableWait = 250 * time.Millisecond
	f = &flaky{failing: 1000}
	if _, err := (unavailableRetry{f}).Query(ctx, &kind.QueryRequest{}); !port.Unavailable(err) || f.calls > 5 {
		t.Fatalf("a long stop: %v after %d calls", err, f.calls)
	}
}
