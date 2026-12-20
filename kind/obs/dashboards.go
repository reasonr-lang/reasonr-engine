package obs

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Dashboards (plan 0048, §6) are Grafana's JSON models made from the
// model and the configuration: the environment, each bounded context
// with its commands' and queries' p50, p80, p95 and p99, and the lags.
// They read the shipped recording rules.

// Model is what the dashboards know of the models: the calls by bounded
// context.
type Model struct {
	// Contexts are the bounded contexts with their public commands and
	// queries by full name.
	Contexts map[string][]string
	// Tenants: the environment labels the metrics by tenant (D5).
	Tenants bool
	// Memory: the engine kind keeps the state in memory: the Memory dashboard.
	Memory bool
}

// Dashboard is one of Grafana's dashboards: its file name and its JSON.
type Dashboard struct {
	File string
	JSON []byte
}

type panel struct {
	title, unit string
	exprs       []target
	kind        string // timeseries, stat
}

type target struct{ expr, legend string }

// Dashboards are the environment's dashboards.
func Dashboards(m Model) []Dashboard {
	tenantVar := ""
	if m.Tenants {
		tenantVar = `,tenant=~"$tenant"`
	}
	env := []panel{
		{title: "Calls that fail (the error budget)", unit: "percentunit", exprs: []target{{
			`(sum(rate(reasonr_commands_total{outcome=~"failed|unavailable|conflict"` + tenantVar + `}[5m])) + sum(rate(reasonr_queries_total{outcome=~"failed|unavailable|conflict"` + tenantVar + `}[5m]))) / ` +
				`clamp_min(sum(rate(reasonr_commands_total{` + strings.TrimPrefix(tenantVar, ",") + `}[5m])) + sum(rate(reasonr_queries_total{` + strings.TrimPrefix(tenantVar, ",") + `}[5m])), 1e-9)`, "failed"}}},
		{title: "Commands by outcome", unit: "reqps", exprs: []target{{`sum by (outcome) (rate(reasonr_commands_total{` + strings.TrimPrefix(tenantVar, ",") + `}[5m]))`, "{{outcome}}"}}},
		{title: "Queries by outcome", unit: "reqps", exprs: []target{{`sum by (outcome) (rate(reasonr_queries_total{` + strings.TrimPrefix(tenantVar, ",") + `}[5m]))`, "{{outcome}}"}}},
		{title: "Errors by code", unit: "reqps", exprs: []target{{`sum by (code) (rate(reasonr_errors_total{` + strings.TrimPrefix(tenantVar, ",") + `}[5m]))`, "{{code}}"}}},
		{title: "HTTP by route and code", unit: "reqps", exprs: []target{{`sum by (route, code) (rate(reasonr_http_requests_total[5m]))`, "{{route}} {{code}}"}}},
		{title: "Lags", unit: "s", exprs: []target{{`max by (queue, consumer) (reasonr_lag_seconds)`, "{{queue}} {{consumer}}"}}},
		{title: "Dependencies p99", unit: "s", exprs: []target{{`reasonr:dependency_seconds:p99`, "{{dependency}} {{op}}"}}},
		{title: "Dependency errors", unit: "reqps", exprs: []target{{`sum by (dependency, op) (rate(reasonr_dependency_errors_total[5m]))`, "{{dependency}} {{op}}"}}},
		{title: "External requests by outcome", unit: "reqps", exprs: []target{{`sum by (system, outcome) (rate(reasonr_requests_total[5m]))`, "{{system}} {{outcome}}"}}},
		{title: "External requests p99", unit: "s", exprs: []target{{`reasonr:request_seconds:p99`, "{{system}}.{{method}}"}}},
		{title: "Timers by outcome", unit: "reqps", exprs: []target{{`sum by (outcome) (rate(reasonr_timers_total[5m]))`, "{{outcome}}"}}},
		{title: "Notifications by outcome", unit: "reqps", exprs: []target{{`sum by (channel, outcome) (rate(reasonr_notifications_total[5m]))`, "{{channel}} {{outcome}}"}}},
		{title: "Screens: time to the first data p95", unit: "s", exprs: []target{{`reasonr:ui_first_data_seconds:p95`, "{{app}} {{name}}"}}},
		{title: "Screens: failed and crashed", unit: "reqps", exprs: []target{{`sum by (app, kind) (rate(reasonr_ui_receipts_total{kind=~"failed|crash"}[5m]))`, "{{app}} {{kind}}"}}},
		{title: "Sign-ins by outcome", unit: "reqps", exprs: []target{{`sum by (method, outcome) (rate(reasonr_signins_total[5m]))`, "{{method}} {{outcome}}"}}},
		{title: "Processes up and ready", unit: "short", exprs: []target{{`sum(reasonr_up)`, "up"}, {`sum(reasonr_ready)`, "ready"}}},
		{title: "Go heap of its limit", unit: "percentunit", exprs: []target{{`go_memory_heap_bytes / (go_memory_limit_bytes > 0)`, "{{instance}}"}}},
		{title: "CPU", unit: "short", exprs: []target{{`rate(process_cpu_seconds_total[5m])`, "{{instance}}"}}},
		{title: "Goroutines", unit: "short", exprs: []target{{`go_goroutines`, "{{instance}}"}}},
	}
	out := []Dashboard{dashboard("reasonr-environment", "ReasonR · Environment", env, m.Tenants, nil)}
	if m.Memory {
		mem := []panel{
			{title: "State by bounded context and aggregate", unit: "bytes", exprs: []target{{`sum by (context, aggregate) (reasonr_memory_bytes)`, "{{context}}.{{aggregate}}"}}},
			{title: "Accounted and its limit, by shard", unit: "bytes", exprs: []target{
				{`max by (shard) (reasonr_memory_accounted_bytes)`, "accounted {{shard}}"}, {`max by (shard) (reasonr_memory_limit_bytes)`, "limit {{shard}}"},
				{`max by (shard) (predict_linear(reasonr_memory_accounted_bytes[1d], 7 * 86400))`, "in 7 days {{shard}}"}}},
			{title: "Floor and peak around the evictions", unit: "bytes", exprs: []target{{`reasonr:memory_floor_bytes`, "floor {{shard}}"}, {`reasonr:memory_peak_bytes`, "peak {{shard}}"}}},
			{title: "The eviction interval: configured and needed", unit: "s", exprs: []target{
				{`max by (shard) (reasonr_eviction_every_seconds)`, "evict.every {{shard}}"}, {`reasonr:eviction_needed_seconds`, "needed {{shard}}"}}},
			{title: "Eviction pauses p50–p99", unit: "s", exprs: []target{{`reasonr:eviction_seconds:p50`, "p50"}, {`reasonr:eviction_seconds:p99`, "p99"}}},
			{title: "Evicted bytes by aggregate", unit: "Bps", exprs: []target{{`sum by (context, aggregate) (rate(reasonr_evicted_bytes_total[1h]))`, "{{context}}.{{aggregate}}"}}},
			{title: "Misses and rehydrations", unit: "reqps", exprs: []target{
				{`sum by (context, aggregate) (rate(reasonr_misses_total[5m]))`, "miss {{context}}.{{aggregate}}"},
				{`sum by (context, aggregate) (rate(reasonr_rehydrations_total[1h]))`, "rehydrated {{context}}.{{aggregate}}"}}},
			{title: "Bytes per row by aggregate", unit: "bytes", exprs: []target{
				{`sum by (context, aggregate) (reasonr_memory_bytes) / clamp_min(sum by (context, aggregate) (reasonr_memory_rows), 1)`, "{{context}}.{{aggregate}}"}}},
			{title: "Snapshots: entries behind", unit: "short", exprs: []target{{`max by (shard) (reasonr_snapshot_entries_behind)`, "{{shard}}"}}},
		}
		out = append(out, dashboard("reasonr-memory", "ReasonR · Memory", mem, false, nil))
	}
	names := make([]string, 0, len(m.Contexts))
	for c := range m.Contexts {
		names = append(names, c)
	}
	sort.Strings(names)
	for _, c := range names {
		methods := m.Contexts[c]
		re := regexpOf(methods)
		var panels []panel
		pct := func(title, rule string) panel {
			p := panel{title: title, unit: "s"}
			for _, q := range []string{"p50", "p80", "p95", "p99"} {
				p.exprs = append(p.exprs, target{fmt.Sprintf(`reasonr:%s:%s{method=~"$method"}`, rule, q), q + " {{method}}"})
			}
			return p
		}
		panels = append(panels,
			pct("Commands: p50, p80, p95, p99", "command_seconds"),
			pct("Commands' prepare: p50, p80, p95, p99", "command_prepare_seconds"),
			pct("Queries: p50, p80, p95, p99", "query_seconds"),
			panel{title: "Calls by outcome", unit: "reqps", exprs: []target{
				{`sum by (method, outcome) (rate(reasonr_commands_total{method=~"$method"` + tenantVar + `}[5m]))`, "{{method}} {{outcome}}"},
				{`sum by (method, outcome) (rate(reasonr_queries_total{method=~"$method"` + tenantVar + `}[5m]))`, "{{method}} {{outcome}}"}}},
			panel{title: "Errors by code", unit: "reqps", exprs: []target{
				{`sum by (code, method) (rate(reasonr_errors_total{method=~"$method"` + tenantVar + `}[5m]))`, "{{method}} {{code}}"}}},
			panel{title: "Version conflicts", unit: "reqps", exprs: []target{
				{`sum by (method) (rate(reasonr_command_conflicts_total{method=~"$method"` + tenantVar + `}[5m]))`, "{{method}}"}}},
		)
		out = append(out, dashboard("reasonr-context-"+strings.ToLower(c), "ReasonR · "+c, panels, m.Tenants, &variable{"method", re, methods}))
	}
	return out
}

type variable struct {
	name, all string
	values    []string
}

func regexpOf(methods []string) string {
	q := make([]string, len(methods))
	for i, m := range methods {
		q[i] = strings.ReplaceAll(m, ".", `\\.`)
	}
	return strings.Join(q, "|")
}

func dashboard(uid, title string, panels []panel, tenants bool, v *variable) Dashboard {
	var ps []map[string]any
	for i, p := range panels {
		var targets []map[string]any
		for j, t := range p.exprs {
			targets = append(targets, map[string]any{"refId": string(rune('A' + j)), "expr": t.expr, "legendFormat": t.legend,
				"datasource": map[string]any{"type": "prometheus", "uid": "${datasource}"}})
		}
		kind := p.kind
		if kind == "" {
			kind = "timeseries"
		}
		ps = append(ps, map[string]any{
			"id": i + 1, "type": kind, "title": p.title,
			"gridPos":     map[string]any{"h": 8, "w": 12, "x": (i % 2) * 12, "y": (i / 2) * 8},
			"datasource":  map[string]any{"type": "prometheus", "uid": "${datasource}"},
			"fieldConfig": map[string]any{"defaults": map[string]any{"unit": p.unit}, "overrides": []any{}},
			"targets":     targets,
		})
	}
	vars := []map[string]any{{"name": "datasource", "type": "datasource", "query": "prometheus", "label": "Prometheus"}}
	if tenants {
		vars = append(vars, map[string]any{"name": "tenant", "type": "query", "label": "Tenant", "includeAll": true, "multi": true,
			"allValue": ".*", "datasource": map[string]any{"type": "prometheus", "uid": "${datasource}"},
			"query": map[string]any{"query": "label_values(reasonr_commands_total, tenant)"}, "refresh": 2})
	}
	if v != nil {
		opts := []map[string]any{}
		for _, m := range v.values {
			opts = append(opts, map[string]any{"text": m, "value": m, "selected": false})
		}
		vars = append(vars, map[string]any{"name": v.name, "type": "custom", "label": "Method", "includeAll": true, "multi": true,
			"allValue": v.all, "query": strings.Join(v.values, ","), "options": opts,
			"current": map[string]any{"text": "All", "value": "$__all"}})
	}
	d := map[string]any{
		"uid": uid, "title": title, "tags": []string{"reasonr"}, "timezone": "utc", "schemaVersion": 39, "version": 1,
		"refresh": "30s", "time": map[string]any{"from": "now-6h", "to": "now"},
		"templating": map[string]any{"list": vars}, "panels": ps,
	}
	b, _ := json.MarshalIndent(d, "", "  ")
	return Dashboard{File: uid + ".json", JSON: append(b, '\n')}
}
