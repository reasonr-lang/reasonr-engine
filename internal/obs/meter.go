package obs

import (
	"context"
	"errors"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/engerr"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Options are an environment's choices of its metrics
// (telemetry.metrics in engine.yaml).
type Options struct {
	// Tenants adds the label tenant to the per-tenant metrics: fine with a
	// hundred tenants, not with ten thousand (D5).
	Tenants bool
}

// Meter counts through the catalog's metrics. A nil *Meter counts
// nothing, so a component without metrics passes none.
type Meter struct {
	tenants bool
	m       port.Metrics
	c       map[string]port.Counter
	h       map[string]port.Histogram
	g       map[string]port.Gauge
}

// New registers the catalog's metrics in m.
func New(m port.Metrics, o Options) *Meter {
	if m == nil {
		return nil
	}
	if tl, ok := m.(interface{ TenantLabels() bool }); ok && tl.TenantLabels() {
		o.Tenants = true
	}
	mt := &Meter{tenants: o.Tenants, m: m, c: map[string]port.Counter{}, h: map[string]port.Histogram{}, g: map[string]port.Gauge{}}
	for i := range Catalog {
		mt.register(&Catalog[i])
	}
	return mt
}

func (mt *Meter) register(d *Def) {
	labels := d.Labels
	if d.PerTenant && mt.tenants {
		labels = append(append([]string(nil), labels...), "tenant")
	}
	switch d.Kind {
	case Counter:
		mt.c[d.Name] = mt.m.Counter(d.Name, d.Help, labels...)
	case Histogram:
		mt.h[d.Name] = mt.m.Histogram(d.Name, d.Help, d.Buckets, labels...)
	case Gauge:
		mt.g[d.Name] = mt.m.Gauge(d.Name, d.Help, labels...)
	}
}

// Metrics is the port the meter writes to, for the metrics outside the
// catalog's helpers; nil for a nil meter.
func (mt *Meter) Metrics() port.Metrics {
	if mt == nil {
		return nil
	}
	return mt.m
}

// with appends the tenant when the environment labels tenants.
func (mt *Meter) with(t port.Tenant, values ...string) []string {
	if !mt.tenants {
		return values
	}
	return append(values, string(t))
}

// Add adds to a counter of the catalog by name.
func (mt *Meter) Add(name string, t port.Tenant, delta float64, values ...string) {
	if mt == nil {
		return
	}
	c := mt.c[name]
	if c == nil {
		return
	}
	if d := Lookup(name); d != nil && d.PerTenant {
		values = mt.with(t, values...)
	}
	c.Add(delta, values...)
}

// Observe observes a histogram of the catalog by name.
func (mt *Meter) Observe(name string, t port.Tenant, v float64, values ...string) {
	if mt == nil {
		return
	}
	h := mt.h[name]
	if h == nil {
		return
	}
	if d := Lookup(name); d != nil && d.PerTenant {
		values = mt.with(t, values...)
	}
	h.Observe(v, values...)
}

// Set sets a gauge of the catalog by name.
func (mt *Meter) Set(name string, v float64, values ...string) {
	if mt == nil {
		return
	}
	if g := mt.g[name]; g != nil {
		g.Set(v, values...)
	}
}

// The outcomes of a call.
const (
	OK          = "ok"
	Rejected    = "rejected"
	Conflict    = "conflict"
	Forbidden   = "forbidden"
	Unavailable = "unavailable"
	Failed      = "failed"
)

// Outcome classifies a call by its business errors and its error: a
// forbidden call, one rejected by an error of the model, one that found
// a dependency unavailable or kept conflicting, one that failed.
func Outcome(errs []string, err error) string {
	switch {
	case errors.Is(err, port.ErrConflict):
		return Conflict
	case port.Unavailable(err), errors.Is(err, port.ErrNotReady):
		return Unavailable
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return Unavailable
	case err != nil:
		return Failed
	}
	for _, e := range errs {
		if e == "forbidden" {
			return Forbidden
		}
	}
	if len(errs) > 0 {
		return Rejected
	}
	return OK
}

// ErrorCode is the code of a failed call's error for reasonr_errors_total:
// the engine's own by name, the rest internal by kind.
func ErrorCode(err error) string {
	switch {
	case errors.Is(err, port.ErrConflict):
		return "conflict"
	case port.Unavailable(err), errors.Is(err, port.ErrNotReady):
		return "unavailable"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, port.ErrPermanent):
		return "internal.permanent"
	case errors.Is(err, engerr.ErrTooHeavy):
		return "tooHeavy"
	case errors.Is(err, port.ErrUnknownTenant):
		return "unknownTenant"
	case errors.Is(err, port.ErrMisdirected):
		return "misdirected"
	}
	return "internal.engine"
}

// Command counts a command's call: its outcome, its duration and its
// errors' codes (the model's qualified by the type that declared them).
func (mt *Meter) Command(t port.Tenant, method string, codes []string, err error, d time.Duration) {
	if mt == nil {
		return
	}
	o := Outcome(codes, err)
	mt.Add(CommandsTotal, t, 1, method, o)
	mt.Observe(CommandSeconds, t, d.Seconds(), method)
	mt.errors(t, method, codes, err)
}

// Query counts a query's call as Command does.
func (mt *Meter) Query(t port.Tenant, method string, codes []string, err error, d time.Duration) {
	if mt == nil {
		return
	}
	o := Outcome(codes, err)
	mt.Add(QueriesTotal, t, 1, method, o)
	mt.Observe(QuerySeconds, t, d.Seconds(), method)
	mt.errors(t, method, codes, err)
}

func (mt *Meter) errors(t port.Tenant, method string, codes []string, err error) {
	for _, c := range codes {
		mt.Add(ErrorsTotal, t, 1, c, method)
	}
	if err != nil {
		mt.Add(ErrorsTotal, t, 1, ErrorCode(err), method)
	}
}

// Lag sets the age of a queue's oldest item not yet handled.
func (mt *Meter) Lag(queue, consumer string, age time.Duration) {
	mt.Set(LagSeconds, max(age, 0).Seconds(), queue, consumer)
}

// Dependency counts a call of a dependency: its duration and, when it
// failed for a reason other than a conflict or a missing row, an error.
func (mt *Meter) Dependency(dep, op string, start time.Time, err error) {
	if mt == nil {
		return
	}
	mt.Observe(DependencySeconds, "", time.Since(start).Seconds(), dep, op)
	if err != nil && !expected(err) {
		mt.Add(DependencyErrors, "", 1, dep, op)
	}
}

func expected(err error) bool {
	return errors.Is(err, port.ErrConflict) || errors.Is(err, port.ErrDuplicateKey) || errors.Is(err, port.ErrTimerGone) ||
		errors.Is(err, port.ErrUnknownTenant) || errors.Is(err, context.Canceled)
}

// CounterOf registers the catalog's counter name in m, without the tenant
// label: for a transport that counts by its own labels.
func CounterOf(m port.Metrics, name string) port.Counter {
	d := mustLookup(name, Counter)
	return m.Counter(d.Name, d.Help, d.Labels...)
}

// HistogramOf registers the catalog's histogram name in m, as CounterOf.
func HistogramOf(m port.Metrics, name string) port.Histogram {
	d := mustLookup(name, Histogram)
	return m.Histogram(d.Name, d.Help, d.Buckets, d.Labels...)
}

// GaugeOf registers the catalog's gauge name in m, as CounterOf.
func GaugeOf(m port.Metrics, name string) port.Gauge {
	d := mustLookup(name, Gauge)
	return m.Gauge(d.Name, d.Help, d.Labels...)
}

func mustLookup(name string, k Kind) *Def {
	d := Lookup(name)
	if d == nil || d.Kind != k {
		panic("obs: the catalog has no " + string(k) + " " + name)
	}
	return d
}

// WithTenants marks the metrics as labelled by tenant: every meter New
// makes over them adds the label, whatever its Options say.
func WithTenants(m port.Metrics) port.Metrics { return tenantLabels{m} }

type tenantLabels struct{ port.Metrics }

func (tenantLabels) TenantLabels() bool { return true }

// Discard counts nothing: the metrics of a process without telemetry.metrics.
var Discard discard

type discard struct{}

func (discard) Add(float64, ...string)     {}
func (discard) Set(float64, ...string)     {}
func (discard) Observe(float64, ...string) {}
