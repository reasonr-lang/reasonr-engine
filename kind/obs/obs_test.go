package obs

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tycheg/reasonr-engine/port"
)

// TestCatalog: every metric has a unique name in the naming scheme, a
// help, an area and what reads it (a metric nothing reads is removed).
func TestCatalog(t *testing.T) {
	seen := map[string]bool{}
	for _, d := range Catalog {
		if seen[d.Name] {
			t.Errorf("%s: twice", d.Name)
		}
		seen[d.Name] = true
		if d.Help == "" || d.Area == "" || d.ReadBy == "" {
			t.Errorf("%s: no help, area or reader", d.Name)
		}
		standard := strings.HasPrefix(d.Name, "go_") || strings.HasPrefix(d.Name, "process_")
		if !standard && !strings.HasPrefix(d.Name, "reasonr_") {
			t.Errorf("%s: not reasonr_<area>_<what>_<unit>", d.Name)
		}
		switch d.Kind {
		case Counter:
			if !strings.HasSuffix(d.Name, "_total") {
				t.Errorf("%s: a counter ends in _total", d.Name)
			}
		case Histogram:
			if !strings.HasSuffix(d.Name, "_seconds") && !strings.HasSuffix(d.Name, "_bytes") {
				t.Errorf("%s: a histogram ends in its unit", d.Name)
			}
			if d.Buckets == nil {
				t.Errorf("%s: no buckets", d.Name)
			}
		case Gauge:
		default:
			t.Errorf("%s: kind %q", d.Name, d.Kind)
		}
		for _, l := range d.Labels {
			if l == "tenant" {
				t.Errorf("%s: tenant is added by the meter (PerTenant)", d.Name)
			}
		}
	}
}

// TestOutcome: a call's outcome from its errors.
func TestOutcome(t *testing.T) {
	cases := []struct {
		codes []string
		err   error
		want  string
	}{
		{nil, nil, OK},
		{[]string{"Booking.Ride.noDriver"}, nil, Rejected},
		{[]string{"forbidden"}, nil, Forbidden},
		{nil, fmt.Errorf("%w: %w", port.ErrUnavailable, port.ErrConflict), Conflict},
		{nil, port.ErrUnavailable, Unavailable},
		{nil, errors.New("boom"), Failed},
	}
	for _, c := range cases {
		if got := Outcome(c.codes, c.err); got != c.want {
			t.Errorf("Outcome(%v, %v) = %s, want %s", c.codes, c.err, got, c.want)
		}
	}
}

// TestTenants: the label is added only where the environment opts in.
func TestTenants(t *testing.T) {
	rec := &recorder{labels: map[string][]string{}}
	New(rec, Options{})
	if got := rec.labels[CommandsTotal]; strings.Join(got, ",") != "method,outcome" {
		t.Fatalf("without tenants: %v", got)
	}
	rec = &recorder{labels: map[string][]string{}}
	m := New(WithTenants(rec), Options{})
	if got := rec.labels[CommandsTotal]; strings.Join(got, ",") != "method,outcome,tenant" {
		t.Fatalf("with tenants: %v", got)
	}
	if got := rec.labels[LagSeconds]; strings.Join(got, ",") != "queue,consumer" {
		t.Fatalf("a metric not per tenant: %v", got)
	}
	m.Command("lonestar", "Booking.Ride.Book", []string{"Booking.Ride.noDriver"}, nil, 0)
	if want := "reasonr_commands_total method=Booking.Ride.Book,outcome=rejected,tenant=lonestar 1"; !rec.has(want) {
		t.Fatalf("no %q in %v", want, rec.samples)
	}
	if want := "reasonr_errors_total code=Booking.Ride.noDriver,method=Booking.Ride.Book,tenant=lonestar 1"; !rec.has(want) {
		t.Fatalf("no %q in %v", want, rec.samples)
	}
	var nilMeter *Meter
	nilMeter.Command("t", "m", nil, nil, 0) // a nil meter counts nothing
}

// TestRules: four percentiles of each histogram marked so.
func TestRules(t *testing.T) {
	rules := RecordingRules()
	want := map[string]string{
		"reasonr:command_seconds:p99":         "histogram_quantile(0.99, sum by (le, method) (rate(reasonr_command_seconds_bucket[5m])))",
		"reasonr:command_prepare_seconds:p50": "histogram_quantile(0.5, sum by (le, method) (rate(reasonr_command_prepare_seconds_bucket[5m])))",
		"reasonr:query_seconds:p80":           "histogram_quantile(0.8, sum by (le, method) (rate(reasonr_query_seconds_bucket[5m])))",
		"reasonr:query_seconds:p95":           "histogram_quantile(0.95, sum by (le, method) (rate(reasonr_query_seconds_bucket[5m])))",
	}
	got := map[string]string{}
	for _, r := range rules {
		got[r.Record] = r.Expr
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	y := RulesYAML([]Alert{{Name: "X", Expr: "up == 0", Severity: "critical", Summary: `a "b"`, Runbook: "x"}})
	if !strings.Contains(y, "- record: reasonr:command_seconds:p99") || !strings.Contains(y, `summary: "a \"b\""`) {
		t.Fatalf("the rule file:\n%s", y)
	}
}

type recorder struct {
	labels  map[string][]string
	samples []string
}

func (r *recorder) Counter(name, _ string, labels ...string) port.Counter {
	r.labels[name] = labels
	return sample{r, name, labels}
}

func (r *recorder) Histogram(name, _ string, _ []float64, labels ...string) port.Histogram {
	r.labels[name] = labels
	return sample{r, name, labels}
}

func (r *recorder) Gauge(name, _ string, labels ...string) port.Gauge {
	r.labels[name] = labels
	return sample{r, name, labels}
}

func (r *recorder) has(s string) bool {
	for _, x := range r.samples {
		if x == s {
			return true
		}
	}
	return false
}

type sample struct {
	r      *recorder
	name   string
	labels []string
}

func (s sample) record(v float64, values []string) {
	pairs := make([]string, len(s.labels))
	for i, l := range s.labels {
		val := ""
		if i < len(values) {
			val = values[i]
		}
		pairs[i] = l + "=" + val
	}
	s.r.samples = append(s.r.samples, fmt.Sprintf("%s %s %g", s.name, strings.Join(pairs, ","), v))
}

func (s sample) Add(v float64, values ...string)     { s.record(v, values) }
func (s sample) Observe(v float64, values ...string) { s.record(v, values) }
func (s sample) Set(v float64, values ...string)     { s.record(v, values) }
