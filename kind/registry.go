package kind

import (
	"context"
	"fmt"
	"io"

	"github.com/tycheg/reasonr-engine/internal/kindreg"
	"github.com/tycheg/reasonr-engine/internal/obs"
)

// RegisterKind registers an engine kind (engine: in engine.yaml); called
// from init of its module (reasonr-stateless).
func RegisterKind(name string, k Kind) { kindreg.RegisterKind(name, k) }

// RegisterDriver adds a test run driver to reasonrd test (--driver name);
// called from init of its module (the web driver).
func RegisterDriver(name string, d TestDriver) { kindreg.RegisterDriver(name, d) }

// Tool is an engine a command opened from engine.yaml and a model: an
// engine kind that runs elsewhere (another process) is reached as a tool
// process (KindTool turns its configuration into a client).
type Tool struct {
	Config   *Config
	Programs Programs
	Host     Host
	// Engine is the engine the kind opened; Executor is its executor, Store
	// the main store.
	Engine   Engine
	Executor Executor
	Store    UnitStore
	Close    func() error
}

// OpenTool reads the configuration and the model and opens the engine as a
// tool process of the command name (a non-zero code: the message is
// already printed to stderr); test — the test program with fakes.
func OpenTool(ctx context.Context, name, configPath, model string, test bool, stderr io.Writer) (*Tool, int) {
	open, _ := kindreg.ToolOpener().(func(ctx context.Context, name, configPath, model string, test bool, stderr io.Writer) (*Tool, int))
	if open == nil {
		fmt.Fprintln(stderr, "reasonrd: tools need the server (server.Main)")
		return nil, 2
	}
	return open(ctx, name, configPath, model, test, stderr)
}

// MetricKind is a metric's type.
type MetricKind string

// The kinds of metrics.
const (
	CounterMetric   MetricKind = "counter"
	GaugeMetric     MetricKind = "gauge"
	HistogramMetric MetricKind = "histogram"
)

// Metric is a metric an engine kind counts of its own: the engine's catalog
// lists it beside the engine's (reasonrd telemetry metrics), and the kind
// counts it through Host.Counter, Gauge or Histogram.
type Metric struct {
	Name string
	Kind MetricKind
	Help string
	// Labels are the label names, in the order the values come.
	Labels []string
	// Buckets are a histogram's bounds.
	Buckets []float64
	// ReadBy is what reads it: an alert, a runbook or a dashboard.
	ReadBy string
}

// RegisterMetrics adds a kind's metrics to the engine's catalog; called
// from init of its module, as RegisterKind.
func RegisterMetrics(ms ...Metric) {
	defs := make([]obs.Def, len(ms))
	for i, m := range ms {
		defs[i] = obs.Def{Name: m.Name, Kind: obs.Kind(m.Kind), Help: m.Help, Labels: m.Labels, Buckets: m.Buckets,
			Area: "The engine kind", ReadBy: m.ReadBy}
	}
	obs.Extend(defs...)
}
