package obs

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Objectives are an environment's service levels (plan 0048, §6): the
// defaults of engine.yaml (slo) and each call's @slo.
type Objectives struct {
	Command      time.Duration // the default p99 of a command
	Query        time.Duration // the default p99 of a query
	Availability float64       // the share of calls that do not fail, in percent: 99.9
	Calls        []Objective   // the calls with an @slo of their own
}

// DefaultObjectives are the objectives without slo in engine.yaml.
var DefaultObjectives = Objectives{Command: 10 * time.Millisecond, Query: 100 * time.Millisecond, Availability: 99.9}

// Objective is a call's @slo: its percentiles' limits.
type Objective struct {
	Method string // Context.Type.Method
	Query  bool
	SLO    map[string]time.Duration // p50, p80, p95, p99
}

// Limit is the call's slowest limit: a call over it is slow (its trace is
// kept, warn logs it); def — the environment's default for its kind.
func (o Objective) Limit(def time.Duration) time.Duration {
	for _, p := range []string{"p99", "p95", "p80", "p50"} {
		if d, ok := o.SLO[p]; ok {
			return d
		}
	}
	return def
}

// LagLimits are the limits of the lags by queue, in seconds: the alert
// ReasonrLag fires over them.
var LagLimits = map[string]float64{
	"effects": 60, "projections": 30, "analytics": 300, "timers": 60, "requests": 300, "notifications": 30,
}

func seconds(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'g', -1, 64) }

// Alerts are the alerting rules of an environment: from its objectives
// and from the engine's known failures, each with its runbook.
func Alerts(o Objectives) []Alert {
	budget := (100 - o.Availability) / 100
	failed := `outcome=~"failed|unavailable|conflict"`
	ratio := func(w string) string {
		return fmt.Sprintf(`(sum(rate(reasonr_commands_total{%[1]s}[%[2]s])) + sum(rate(reasonr_queries_total{%[1]s}[%[2]s]))) / `+
			`clamp_min(sum(rate(reasonr_commands_total[%[2]s])) + sum(rate(reasonr_queries_total[%[2]s])), 1e-9)`, failed, w)
	}
	alerts := []Alert{
		{Name: "ReasonrErrorBudgetBurn", Severity: "critical", For: "2m", Runbook: "error-budget",
			Summary: fmt.Sprintf("The calls fail 14 times faster than the %g%% objective allows: the month's budget goes in two days", o.Availability),
			Expr:    fmt.Sprintf("(%s) > %g and (%s) > %g", ratio("1h"), 14.4*budget, ratio("5m"), 14.4*budget)},
		{Name: "ReasonrErrorBudgetBurn", Severity: "warning", For: "15m", Runbook: "error-budget",
			Summary: fmt.Sprintf("The calls fail 6 times faster than the %g%% objective allows: the month's budget goes in five days", o.Availability),
			Expr:    fmt.Sprintf("(%s) > %g and (%s) > %g", ratio("6h"), 6*budget, ratio("30m"), 6*budget)},
		{Name: "ReasonrAvailability", Severity: "critical", For: "5m", Runbook: "availability",
			Summary: "More than 1% of the HTTP requests answer 5xx",
			Expr:    `sum(rate(reasonr_http_requests_total{code=~"5.."}[5m])) / clamp_min(sum(rate(reasonr_http_requests_total[5m])), 1e-9) > 0.01`},
		{Name: "ReasonrInternalErrors", Severity: "critical", For: "1m", Runbook: "internal-errors",
			Summary: "The engine failed a call by its own fault: {{ $labels.method }} ({{ $labels.code }})",
			Expr:    `sum by (method, code) (increase(reasonr_errors_total{code=~"internal.*"}[5m])) > 0`},
	}
	slow := func(kind, metric string, def time.Duration, own []Objective) {
		var named []string
		for _, c := range own {
			if c.Query != (kind == "Query") {
				continue
			}
			named = append(named, c.Method)
			for _, p := range []string{"p50", "p80", "p95", "p99"} {
				if d, ok := c.SLO[p]; ok {
					alerts = append(alerts, Alert{Name: "Reasonr" + kind + "Slow", Severity: "warning", For: "10m", Runbook: strings.ToLower(kind) + "-slow",
						Summary: fmt.Sprintf("%s %s: %s over its objective %s", strings.ToLower(kind), c.Method, p, d),
						Expr:    fmt.Sprintf(`reasonr:%s:%s{method=%q} > %s`, metric, p, c.Method, seconds(d)),
						Labels:  map[string]string{"method": c.Method}})
				}
			}
		}
		sort.Strings(named)
		filter := ""
		if len(named) > 0 {
			filter = fmt.Sprintf(`{method!~%q}`, strings.Join(named, "|"))
		}
		alerts = append(alerts, Alert{Name: "Reasonr" + kind + "Slow", Severity: "warning", For: "10m", Runbook: strings.ToLower(kind) + "-slow",
			Summary: fmt.Sprintf("%s {{ $labels.method }}: p99 over the environment's objective %s", strings.ToLower(kind), def),
			Expr:    fmt.Sprintf(`reasonr:%s:p99%s > %s`, metric, filter, seconds(def))})
	}
	slow("Command", "command_seconds", o.Command, o.Calls)
	slow("Query", "query_seconds", o.Query, o.Calls)
	queues := make([]string, 0, len(LagLimits))
	for q := range LagLimits {
		queues = append(queues, q)
	}
	sort.Strings(queues)
	for _, q := range queues {
		alerts = append(alerts, Alert{Name: "ReasonrLag", Severity: "warning", For: "5m", Runbook: "lag",
			Summary: fmt.Sprintf("The %s of {{ $labels.consumer }} lag {{ $value | humanizeDuration }} behind (limit %gs)", q, LagLimits[q]),
			Expr:    fmt.Sprintf(`max by (consumer) (reasonr_lag_seconds{queue=%q}) > %g`, q, LagLimits[q]), Labels: map[string]string{"queue": q}})
	}
	alerts = append(alerts,
		Alert{Name: "ReasonrDeadLetters", Severity: "warning", Runbook: "dead-letters",
			Summary: "{{ $labels.consumer }} buried units of work as dead letters",
			Expr:    `sum by (consumer) (increase(reasonr_effects_dead_total[10m])) > 0`},
		Alert{Name: "ReasonrConsumerFailing", Severity: "warning", For: "10m", Runbook: "lag",
			Summary: "{{ $labels.consumer }} keeps failing its deliveries",
			Expr:    `sum by (consumer) (rate(reasonr_effects_handled_total{outcome="failed"}[5m])) > 0`},
		Alert{Name: "ReasonrTimersFailing", Severity: "warning", Runbook: "timers",
			Summary: "Timer {{ $labels.timer }} failed or died",
			Expr:    `sum by (timer) (increase(reasonr_timers_total{outcome=~"failed|dead|forgotten"}[10m])) > 0`},
		Alert{Name: "ReasonrTimersLate", Severity: "warning", For: "10m", Runbook: "timers",
			Summary: "Timer {{ $labels.timer }} fires late: p99 over a minute",
			Expr:    `reasonr:timer_late_seconds:p99 > 60`},
		Alert{Name: "ReasonrRequestsFailing", Severity: "warning", For: "10m", Runbook: "external-system",
			Summary: "{{ $labels.system }}: more than 10% of the attempts are retried or dropped",
			Expr: `sum by (system) (rate(reasonr_requests_total{outcome=~"retry|dropped"}[10m])) / ` +
				`clamp_min(sum by (system) (rate(reasonr_requests_total[10m])), 1e-9) > 0.1`},
		Alert{Name: "ReasonrNotificationsFailing", Severity: "warning", For: "10m", Runbook: "notifications",
			Summary: "Notifications {{ $labels.notification }} fail on {{ $labels.channel }}",
			Expr:    `sum by (notification, channel) (rate(reasonr_notifications_total{outcome="failed"}[10m])) > 0`},
		Alert{Name: "ReasonrBusFailing", Severity: "warning", For: "10m", Runbook: "bus",
			Summary: "The bus fails or drops messages of {{ $labels.topic }}",
			Expr:    `sum by (topic) (rate(reasonr_bus_messages_total{outcome=~"failed|dropped"}[10m])) > 0`},
		Alert{Name: "ReasonrDependencyFailing", Severity: "critical", For: "2m", Runbook: "dependency",
			Summary: "{{ $labels.dependency }} fails its {{ $labels.op }} calls",
			Expr:    `sum by (dependency, op) (rate(reasonr_dependency_errors_total[5m])) > 0`},
		Alert{Name: "ReasonrSignInsFailing", Severity: "warning", For: "10m", Runbook: "access",
			Summary: "More than half of the {{ $labels.method }} sign-ins fail",
			Expr: `sum by (method) (rate(reasonr_signins_total{outcome="failed"}[10m])) / ` +
				`clamp_min(sum by (method) (rate(reasonr_signins_total[10m])), 1e-9) > 0.5`},
		Alert{Name: "ReasonrFilesFailing", Severity: "warning", For: "10m", Runbook: "files",
			Summary: "File {{ $labels.op }}s fail",
			Expr:    `sum by (op) (rate(reasonr_files_total{outcome="failed"}[10m])) > 0`},
		Alert{Name: "ReasonrAppCrashes", Severity: "warning", Runbook: "screens",
			Summary: "App {{ $labels.app }} crashes on {{ $labels.name }}",
			Expr:    `sum by (app, name) (increase(reasonr_ui_receipts_total{kind="crash"}[10m])) > 0`},
		Alert{Name: "ReasonrScreenSlow", Severity: "warning", For: "15m", Runbook: "screens",
			Summary: "Screen {{ $labels.name }} of {{ $labels.app }} takes over 3 s to its first data (p95)",
			Expr:    `reasonr:ui_first_data_seconds:p95 > 3`},
		Alert{Name: "ReasonrDown", Severity: "critical", For: "1m", Runbook: "process",
			Summary: "A process of the engine is down: {{ $labels.instance }}",
			Expr:    `up{job=~".*reasonr.*"} == 0`},
		Alert{Name: "ReasonrNotReady", Severity: "critical", For: "2m", Runbook: "process",
			Summary: "{{ $labels.instance }} is not ready to serve",
			Expr:    `reasonr_ready == 0`},
		Alert{Name: "ReasonrMemoryHigh", Severity: "warning", For: "10m", Runbook: "process",
			Summary: "{{ $labels.instance }} uses over 80% of its memory limit",
			Expr:    `go_memory_heap_bytes / (go_memory_limit_bytes > 0) > 0.8`},
		Alert{Name: "ReasonrCPUSaturated", Severity: "warning", For: "15m", Runbook: "process",
			Summary: "{{ $labels.instance }} has used a whole CPU for 15 minutes",
			Expr:    `rate(process_cpu_seconds_total[5m]) > 0.95`},
		// The memory of the kind that keeps the state in memory (§2): the
		// accounted bytes against the limit, the forecasts, the eviction.
		Alert{Name: "ReasonrStateMemoryHigh", Severity: "warning", For: "10m", Runbook: "memory",
			Summary: "Shard {{ $labels.shard }} node {{ $labels.node }}: the state takes over 80% of the memory limit",
			Expr:    `reasonr_memory_accounted_bytes / (reasonr_memory_limit_bytes > 0) > 0.8`},
		Alert{Name: "ReasonrMemoryForecast", Severity: "warning", For: "30m", Runbook: "memory",
			Summary: "Shard {{ $labels.shard }}: the memory runs out within 7 days at the last day's growth",
			Expr:    `predict_linear(reasonr_memory_accounted_bytes[1d], 7 * 86400) > (reasonr_memory_limit_bytes > 0)`},
		Alert{Name: "ReasonrMemoryForecast", Severity: "critical", For: "10m", Runbook: "memory",
			Summary: "Shard {{ $labels.shard }}: the memory runs out within 24 hours at the last hours' growth",
			Expr:    `predict_linear(reasonr_memory_accounted_bytes[6h], 86400) > (reasonr_memory_limit_bytes > 0)`},
		Alert{Name: "ReasonrMemoryFloor", Severity: "warning", For: "1h", Runbook: "memory",
			Summary: "Shard {{ $labels.shard }}: what stays after each eviction reaches the limit within 7 days: eviction no longer helps, grow or split the shard",
			Expr:    `predict_linear(reasonr:memory_floor_bytes[3d], 7 * 86400) > (reasonr_memory_limit_bytes > 0)`},
		Alert{Name: "ReasonrMemoryPeak", Severity: "warning", For: "30m", Runbook: "memory",
			Summary: "Shard {{ $labels.shard }}: before an eviction the memory reaches 95% of the limit",
			Expr:    `reasonr:memory_peak_bytes / (reasonr_memory_limit_bytes > 0) > 0.95`},
		Alert{Name: "ReasonrEvictionInterval", Severity: "warning", For: "1h", Runbook: "memory",
			Summary: "Shard {{ $labels.shard }}: evict.every is longer than the interval that keeps the peak under 80% of the limit ({{ $value | humanizeDuration }})",
			Expr:    `reasonr_eviction_every_seconds > reasonr:eviction_needed_seconds`},
		Alert{Name: "ReasonrEvictionPause", Severity: "warning", For: "30m", Runbook: "memory",
			Summary: fmt.Sprintf("Shard {{ $labels.shard }}: an eviction pauses the commands over their objective %s (p99)", o.Command),
			Expr:    fmt.Sprintf(`reasonr:eviction_seconds:p99 > %s`, seconds(o.Command))},
		Alert{Name: "ReasonrRehydrations", Severity: "warning", For: "1h", Runbook: "memory",
			Summary: "Shard {{ $labels.shard }}: over 10% of the evicted rows come back before the next eviction: it evicts too often",
			Expr:    `sum by (shard) (rate(reasonr_rehydrations_total[1d])) / clamp_min(sum by (shard) (rate(reasonr_evicted_rows_total[1d])), 1e-9) > 0.1`},
		Alert{Name: "ReasonrEvictionFailed", Severity: "warning", Runbook: "memory",
			Summary: "Shard {{ $labels.shard }}: an eviction was not written",
			Expr:    `increase(reasonr_evictions_total{outcome="failed"}[1h]) > 0`},
		Alert{Name: "ReasonrMemoryDrift", Severity: "warning", For: "1h", Runbook: "memory",
			Summary: "{{ $labels.instance }}: the Go heap drifted from the accounted bytes by over half: the forecasts are off",
			Expr: `abs(sum by (instance) (go_memory_heap_bytes) / clamp_min(sum by (instance) (reasonr_memory_accounted_bytes), 1) - ` +
				`avg_over_time((sum by (instance) (go_memory_heap_bytes) / clamp_min(sum by (instance) (reasonr_memory_accounted_bytes), 1))[1d:1h])) / ` +
				`clamp_min(avg_over_time((sum by (instance) (go_memory_heap_bytes) / clamp_min(sum by (instance) (reasonr_memory_accounted_bytes), 1))[1d:1h]), 1e-9) > 0.5`},
		Alert{Name: "ReasonrDiskFull", Severity: "critical", For: "5m", Runbook: "disk",
			Summary: "{{ $labels.mountpoint }} on {{ $labels.instance }} has under 10% of its space or inodes left",
			Expr: `(node_filesystem_avail_bytes{fstype!~"tmpfs|overlay"} / node_filesystem_size_bytes < 0.1) or ` +
				`(node_filesystem_files_free{fstype!~"tmpfs|overlay"} / node_filesystem_files < 0.1)`},
		Alert{Name: "ReasonrCertificateExpiring", Severity: "warning", Runbook: "certificates",
			Summary: "The certificate of {{ $labels.instance }} expires in under 14 days",
			Expr:    `probe_ssl_earliest_cert_expiry - time() < 14 * 86400`},
	)
	return alerts
}

// AlertNames are the names of the alerts, each once.
func AlertNames(alerts []Alert) []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range alerts {
		if !seen[a.Name] {
			seen[a.Name] = true
			out = append(out, a.Name)
		}
	}
	sort.Strings(out)
	return out
}
