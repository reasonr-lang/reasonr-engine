package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/tycheg/reasonr-engine/kind/obs"
	"github.com/tycheg/reasonr-engine/port"
)

// The observability of an environment (compiler plan 0048):
//
//	reasonrd telemetry metrics [--format md|json] — the catalog of the metrics
//	reasonrd telemetry rules — the Prometheus rule file: the percentiles and the alerts
//	reasonrd telemetry set logs.level=info [traces.sample=100%] [--tenant t] [--context C] [--method C.Type.M] [--for 2h] --model <module> --config engine.yaml
//	reasonrd telemetry show [--format text|json] --model <module> --config engine.yaml
//	reasonrd telemetry reset [<key>] [--tenant t] [--context C] [--method C.Type.M] --model <module> --config engine.yaml
//	reasonrd telemetry log --model <module> --config engine.yaml
//
// The switches live in the environment's main store; every process reads a
// change within seconds (obs.Refresh), and the narrowest scope wins.

const telemetryUsage = "reasonrd: telemetry metrics [--format md|json] — the catalog of the metrics; " +
	"telemetry rules — the Prometheus rule file (the percentiles, the alerts); " +
	"telemetry set key=value… [--tenant t] [--context C] [--method C.Type.M] [--for 2h] — switch logs.level or traces.sample at run time; " +
	"telemetry show — the switches and the values in effect; telemetry reset [key] [scope] — remove switches; telemetry log — the journal"

// telemetryCommand — reasonrd telemetry metrics|rules|set|show|reset|log.
func telemetryCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, telemetryUsage)
		return 2
	}
	switch args[0] {
	case "metrics":
		return telemetryMetrics(args[1:], stdout, stderr)
	case "rules":
		fmt.Fprint(stdout, obs.RulesYAML(nil))
		return 0
	case "set", "reset":
		return telemetrySet(ctx, args[0] == "reset", args[1:], stdout, stderr)
	case "show":
		return telemetryShow(ctx, args[1:], stdout, stderr)
	case "log":
		return telemetryLog(ctx, args[1:], stdout, stderr)
	}
	fmt.Fprintln(stderr, telemetryUsage)
	return 2
}

func telemetryMetrics(args []string, stdout, stderr io.Writer) int {
	format := "md"
	if len(args) == 2 && args[0] == "--format" {
		format = args[1]
	} else if len(args) != 0 {
		fmt.Fprintln(stderr, telemetryUsage)
		return 2
	}
	switch format {
	case "md":
		fmt.Fprint(stdout, obs.Markdown())
	case "json":
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(obs.Catalog); err != nil {
			fmt.Fprintf(stderr, "reasonrd: %v\n", err)
			return 1
		}
	default:
		fmt.Fprintln(stderr, telemetryUsage)
		return 2
	}
	return 0
}

// openSwitches builds the engine by the configuration for its main store's switches.
func (c *common) openSwitches(ctx context.Context, args []string, stderr io.Writer) (*obs.Switches, int) {
	if code := c.load(args, stderr, false); code != 0 {
		return nil, code
	}
	if code := c.build(ctx, stderr, false); code != 0 {
		return nil, code
	}
	sw := c.engine.Switches
	if sw == nil || sw.Store == nil {
		fmt.Fprintf(stderr, "reasonrd: the main store %q keeps no telemetry switches\n", c.cfg.State)
		return nil, 2
	}
	return sw, 0
}

// keyValues separates the key=value arguments (set) or the keys (reset)
// at the start of the arguments from the flags.
func keyValues(args []string) ([]string, []string) {
	i := 0
	for i < len(args) && !strings.HasPrefix(args[i], "-") {
		i++
	}
	return args[:i], args[i:]
}

func telemetrySet(ctx context.Context, reset bool, args []string, stdout, stderr io.Writer) int {
	verb := map[bool]string{false: "set", true: "reset"}[reset]
	pairs, args := keyValues(args)
	c := newCommon("telemetry "+verb, stderr)
	tenant := c.fs.String("tenant", "", "a data tenant")
	context_ := c.fs.String("context", "", "a bounded context")
	method := c.fs.String("method", "", "a method: Context.Type.Method")
	var forD time.Duration
	if !reset {
		c.fs.Func("for", "how long the switch lives (0 — never; without it, a switch that adds detail lives 24h)", func(v string) error {
			d, err := time.ParseDuration(v)
			if err != nil {
				return err
			}
			forD = d
			if d == 0 {
				forD = -1
			}
			return nil
		})
	}
	sw, code := c.openSwitches(ctx, args, stderr)
	if code != 0 {
		return code
	}
	defer c.engine.Close()
	if !reset && len(pairs) == 0 {
		fmt.Fprintln(stderr, "reasonrd: telemetry set logs.level=info|traces.sample=100% …")
		return 2
	}
	sc := port.TelemetryScope{Tenant: port.Tenant(*tenant), Context: *context_, Method: *method}
	if code := c.checkScope(sc, stderr); code != 0 {
		return code
	}
	now := time.Now().UTC()
	old := map[string]string{}
	if list, err := sw.Store.TelemetrySwitches(ctx); err == nil {
		for _, s := range list {
			if s.Scope == sc {
				old[s.Key] = s.Value
			}
		}
	}
	var changes []port.TelemetryChange
	if reset {
		if len(pairs) == 0 {
			changes = append(changes, port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Scope: sc}, Reset: true})
		}
		for _, key := range pairs {
			if err := obs.CheckSwitch(key, map[string]string{obs.KeyLogsLevel: "info", obs.KeyTracesSample: "0"}[key]); err != nil {
				fmt.Fprintf(stderr, "reasonrd: %v\n", err)
				return 2
			}
			changes = append(changes, port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Key: key, Scope: sc}, Reset: true, Old: old[key]})
		}
	}
	for _, p := range pairs {
		if reset {
			break
		}
		key, value, ok := strings.Cut(p, "=")
		if !ok {
			fmt.Fprintf(stderr, "reasonrd: %q: key=value\n", p)
			return 2
		}
		if err := obs.CheckSwitch(key, value); err != nil {
			fmt.Fprintf(stderr, "reasonrd: %v\n", err)
			return 2
		}
		changes = append(changes, port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Key: key, Value: value, Scope: sc,
			Expires: obs.Expires(key, value, now, forD)}, Old: old[key]})
	}
	for _, ch := range changes {
		ch.By, ch.At = operator(), now
		if err := sw.Store.ChangeTelemetry(ctx, ch); err != nil {
			fmt.Fprintf(stderr, "reasonrd: %v\n", err)
			return 1
		}
		switch {
		case ch.Reset && ch.Key == "":
			fmt.Fprintf(stdout, "reset: every switch of %s\n", sc)
		case ch.Reset:
			fmt.Fprintf(stdout, "reset: %s of %s\n", ch.Key, sc)
		case ch.Expires.IsZero():
			fmt.Fprintf(stdout, "%s=%s for %s, no expiry\n", ch.Key, ch.Value, sc)
		default:
			fmt.Fprintf(stdout, "%s=%s for %s until %s\n", ch.Key, ch.Value, sc, ch.Expires.Format(time.RFC3339))
		}
	}
	return 0
}

// checkScope checks a scope against the configuration and the models.
func (c *common) checkScope(sc port.TelemetryScope, stderr io.Writer) int {
	if sc.Tenant != "" {
		if _, ok := c.cfg.Tenants[string(sc.Tenant)]; !ok {
			fmt.Fprintf(stderr, "reasonrd: tenant %q is not in tenants (%s)\n", sc.Tenant, c.configName())
			return 2
		}
	}
	if sc.Method == "" && sc.Context == "" {
		return 0
	}
	for _, mi := range c.models {
		s := mi.model.Schema()
		for i := range s.Types {
			ti := &s.Types[i]
			ctxName, _, _ := strings.Cut(ti.Name, ".")
			if sc.Context != "" && ctxName == sc.Context && sc.Method == "" {
				return 0
			}
			for j := range ti.Methods {
				if ti.Name+"."+ti.Methods[j].Name == sc.Method {
					return 0
				}
			}
		}
	}
	if sc.Method != "" {
		fmt.Fprintf(stderr, "reasonrd: the models have no method %q (Context.Type.Method)\n", sc.Method)
	} else {
		fmt.Fprintf(stderr, "reasonrd: the models have no bounded context %q\n", sc.Context)
	}
	return 2
}

func telemetryShow(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommon("telemetry show", stderr)
	format := c.fs.String("format", "text", "text or json")
	sw, code := c.openSwitches(ctx, args, stderr)
	if code != 0 {
		return code
	}
	defer c.engine.Close()
	list, err := sw.Store.TelemetrySwitches(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 1
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Key != list[j].Key {
			return list[i].Key < list[j].Key
		}
		return list[i].Scope.String() < list[j].Scope.String()
	})
	if err := sw.Load(ctx); err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 1
	}
	type effective struct {
		Key, Value, From string
	}
	var eff []effective
	for _, key := range []string{obs.KeyLogsLevel, obs.KeyTracesSample} {
		v, from := sw.Effective(key, obs.Call{})
		eff = append(eff, effective{key, v, from})
	}
	if *format == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"switches": list, "environment": eff})
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tVALUE\tSCOPE\tEXPIRES")
	now := time.Now()
	for _, s := range list {
		exp := "never"
		switch {
		case !s.Expires.IsZero() && !now.Before(s.Expires):
			exp = "expired " + s.Expires.Format(time.RFC3339)
		case !s.Expires.IsZero():
			exp = s.Expires.Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Key, s.Value, s.Scope, exp)
	}
	_ = tw.Flush()
	fmt.Fprintln(stdout, "\nIn effect for the environment:")
	for _, e := range eff {
		fmt.Fprintf(stdout, "  %s=%s (%s)\n", e.Key, e.Value, e.From)
	}
	return 0
}

func telemetryLog(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommon("telemetry log", stderr)
	sw, code := c.openSwitches(ctx, args, stderr)
	if code != 0 {
		return code
	}
	defer c.engine.Close()
	log, err := sw.Store.TelemetryLog(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 1
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "AT\tBY\tCHANGE\tSCOPE\tOLD\tEXPIRES")
	for _, ch := range log {
		what := ch.Key + "=" + ch.Value
		if ch.Reset {
			what = "reset " + ch.Key
		}
		exp := ""
		if !ch.Expires.IsZero() {
			exp = ch.Expires.Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", ch.At.Format(time.RFC3339), ch.By, strings.TrimSpace(what), ch.Scope, ch.Old, exp)
	}
	_ = tw.Flush()
	return 0
}
