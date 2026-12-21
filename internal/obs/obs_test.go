package obs

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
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

// TestAlerts: every alert the catalog names exists, and every alert
// reads the catalog's metrics, its percentiles' rules or the standard
// exporters'; a call's @slo has its own alert and leaves the default's.
func TestAlerts(t *testing.T) {
	o := DefaultObjectives
	o.Calls = []Objective{{Method: "Booking.Ride.Book", SLO: map[string]time.Duration{"p99": 20 * time.Millisecond}}}
	alerts := Alerts(o)
	names := map[string]bool{}
	for _, n := range AlertNames(alerts) {
		names[n] = true
	}
	for _, d := range Catalog {
		for _, f := range strings.FieldsFunc(d.ReadBy, func(r rune) bool { return r == ' ' || r == ';' || r == '(' || r == ',' }) {
			if strings.HasPrefix(f, "Reasonr") && !names[f] {
				t.Errorf("%s: the catalog names alert %s, which does not exist", d.Name, f)
			}
		}
	}
	metric := regexp.MustCompile(`\b(reasonr_[a-z_]+|reasonr:[a-z_]+:p[0-9]+|go_[a-z_]+|process_[a-z_]+)\b`)
	rules := map[string]bool{}
	for _, r := range RecordingRules() {
		rules[r.Record] = true
	}
	for _, a := range alerts {
		if a.Runbook == "" || a.Summary == "" || a.Severity == "" {
			t.Errorf("%s: no runbook, summary or severity", a.Name)
		}
		for _, m := range metric.FindAllString(a.Expr, -1) {
			base := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(m, "_bucket"), "_count"), "_sum")
			if Lookup(base) == nil && !rules[m] {
				t.Errorf("%s reads %s: neither in the catalog nor a recorded percentile", a.Name, m)
			}
		}
	}
	y := RulesYAML(alerts)
	if !strings.Contains(y, `reasonr:command_seconds:p99{method=\"Booking.Ride.Book\"} > 0.02`) ||
		!strings.Contains(y, `reasonr:command_seconds:p99{method!~\"Booking.Ride.Book\"} > 0.01`) {
		t.Fatalf("the objectives' alerts:\n%s", y)
	}
}

// TestDashboards: valid JSON, a dashboard per bounded context with its methods.
func TestDashboards(t *testing.T) {
	ds := Dashboards(Model{Contexts: map[string][]string{"Booking": {"Booking.Ride.Book", "Booking.Ride.Details"}}, Tenants: true})
	if len(ds) != 2 || ds[1].File != "reasonr-context-booking.json" {
		t.Fatalf("the dashboards: %d", len(ds))
	}
	for _, d := range ds {
		var v map[string]any
		if err := json.Unmarshal(d.JSON, &v); err != nil {
			t.Fatalf("%s: %v", d.File, err)
		}
	}
	if s := string(ds[1].JSON); !strings.Contains(s, `reasonr:command_seconds:p95{method=~\"$method\"}`) || !strings.Contains(s, `Booking\\\\.Ride\\\\.Book`) {
		t.Fatalf("the context's dashboard:\n%s", s)
	}
}
