package porttest

import (
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// RunTelemetry checks port.TelemetryStore: a switch set, set again over
// its previous value, reset alone or with the rest of its scope, expiries
// kept, the journal with the old values.
func RunTelemetry(t *testing.T, open Open) {
	ts := laidOut(t, open).(port.TelemetryStore)
	n := 0
	change := func(c port.TelemetryChange) {
		t.Helper()
		n++
		c.By, c.At = "ops", Start.Add(time.Duration(n)*time.Second)
		must(t, ts.ChangeTelemetry(ctx(t), c))
	}
	tenant := port.TelemetryScope{Tenant: T1}
	method := port.TelemetryScope{Tenant: T1, Method: "Shop.Order.Place"}
	until := Start.Add(2 * time.Hour)
	change(port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Key: "logs.level", Value: "info", Scope: method, Expires: until}})
	change(port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Key: "logs.level", Value: "debug", Scope: method, Expires: until}, Old: "info"})
	change(port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Key: "traces.sample", Value: "100%", Scope: tenant}})
	change(port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Key: "logs.level", Value: "warn", Scope: tenant}})
	change(port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Key: "logs.level", Value: "error"}})
	get := func() map[string]port.TelemetrySwitch {
		t.Helper()
		sw, err := ts.TelemetrySwitches(ctx(t))
		must(t, err)
		out := map[string]port.TelemetrySwitch{}
		for _, s := range sw {
			out[s.Key+" "+s.Scope.String()] = s
		}
		return out
	}
	sw := get()
	if len(sw) != 4 {
		t.Fatalf("TelemetrySwitches: %+v", sw)
	}
	if m := sw["logs.level tenant=t1 method=Shop.Order.Place"]; m.Value != "debug" || !m.Expires.Equal(until) {
		t.Fatalf("a switch set again: %+v", m)
	}
	if e := sw["logs.level environment"]; e.Value != "error" || !e.Expires.IsZero() {
		t.Fatalf("the environment's switch: %+v", e)
	}
	change(port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Key: "logs.level", Scope: tenant}, Reset: true, Old: "warn"})
	if sw := get(); len(sw) != 3 || sw["traces.sample tenant=t1"].Value != "100%" {
		t.Fatalf("a key reset: %+v", sw)
	}
	change(port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Scope: tenant}, Reset: true})
	if sw := get(); len(sw) != 2 {
		t.Fatalf("a scope reset: %+v", sw)
	}
	log, err := ts.TelemetryLog(ctx(t))
	if err != nil || len(log) != 7 || log[1].Old != "info" || log[1].By != "ops" || !log[5].Reset || log[6].Key != "" {
		t.Fatalf("TelemetryLog: %+v %v", log, err)
	}
	if !log[0].Expires.Equal(until) || log[0].Scope != method || !log[0].At.Equal(Start.Add(time.Second)) {
		t.Fatalf("a journal entry: %+v", log[0])
	}
}
