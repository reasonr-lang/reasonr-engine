package port

import (
	"context"
	"time"
)

// Cross-cutting ports: metrics, clocks, the lifecycle. Logs are
// the standard *slog.Logger, the format and output are an slog.Handler.

// Metrics is a factory of labeled metrics: Prometheus pull, OTLP push.
type Metrics interface {
	Counter(name, help string, labels ...string) Counter
	Histogram(name, help string, buckets []float64, labels ...string) Histogram
	Gauge(name, help string, labels ...string) Gauge
}

// Counter is an increasing counter; values are the label values in order.
type Counter interface {
	Add(delta float64, values ...string)
}

// Histogram is a distribution of values.
type Histogram interface {
	Observe(v float64, values ...string)
}

// Gauge is a current value.
type Gauge interface {
	Set(v float64, values ...string)
}

// Clock is the engine clock: real, or virtual per tenant (test mode).
type Clock interface {
	Now(t Tenant) time.Time
}

// Components may implement the lifecycle interfaces: the server starts
// them and closes them on shutdown.
type (
	Starter interface {
		Start(ctx context.Context) error
	}
	Closer interface{ Close() error }
)

// The run-time switches of the logs and the traces (compiler plan 0048,
// §5): an operator turns detail on where an incident is, without a
// restart. A switch is kept in the environment's main store and overrides
// engine.yaml for its scope; the narrowest scope wins.

// TelemetryScope is where a switch applies: every field set must match
// the call; none set — the whole environment.
type TelemetryScope struct {
	Tenant  Tenant `json:"tenant,omitempty"`
	Context string `json:"context,omitempty"` // a bounded context
	Method  string `json:"method,omitempty"`  // Context.Type.Method
}

// String is the scope for the output: "environment", "tenant=lonestar method=Booking.Ride.Book".
func (s TelemetryScope) String() string {
	out := ""
	add := func(k, v string) {
		if v == "" {
			return
		}
		if out != "" {
			out += " "
		}
		out += k + "=" + v
	}
	add("tenant", string(s.Tenant))
	add("context", s.Context)
	add("method", s.Method)
	if out == "" {
		return "environment"
	}
	return out
}

// TelemetrySwitch sets the key Key (logs.level, traces.sample) to Value
// in Scope until Expires (zero — never).
type TelemetrySwitch struct {
	Key     string         `json:"key"`
	Value   string         `json:"value"`
	Scope   TelemetryScope `json:"scope"`
	Expires time.Time      `json:"expires,omitzero"`
}

// TelemetryChange is a change of the switches, for the journal: a switch
// set (Value) or reset (Reset: Key's switch of the scope, every key of
// the scope when Key is ""), its previous value Old, by whom and when.
type TelemetryChange struct {
	TelemetrySwitch
	Reset bool      `json:"reset,omitempty"`
	Old   string    `json:"old,omitempty"`
	By    string    `json:"by,omitempty"`
	At    time.Time `json:"at"`
}

// TelemetryStore keeps the switches and their journal (the main store's
// system tables). A change and its journal entry are atomic.
type TelemetryStore interface {
	// TelemetrySwitches returns every switch, the expired ones too.
	TelemetrySwitches(ctx context.Context) ([]TelemetrySwitch, error)
	// ChangeTelemetry sets or resets switches and journals the change.
	ChangeTelemetry(ctx context.Context, c TelemetryChange) error
	// TelemetryLog returns the journal in time order.
	TelemetryLog(ctx context.Context) ([]TelemetryChange, error)
}
