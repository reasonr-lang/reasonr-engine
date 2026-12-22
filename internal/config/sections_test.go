package config

import (
	"strings"
	"testing"
	"time"
)

// TestSections: the sections beside the stores — the bounded contexts'
// processes, the telemetry's journals, the gateway, the egress guard, the
// objectives, the fan-out's rate — read as written.
func TestSections(t *testing.T) {
	c, err := Decode([]byte(`stores:
  main: { type: memory }
  billing: { type: memory }
state: main
events: main
contexts:
  Billing: { main: billing }
  Dispatch: { serve: false, at: "https://dispatch:8443", ca: /etc/ca.pem }
  Ordering: { serve: false, bus: true }
telemetry:
  calls: { retention: 30d }
  usage: { window: 12h }
  logs: { format: json, level: debug }
  metrics: { type: prometheus, listen: ":9090" }
gateway: { api: "http://engine-api:8080" }
egress: { mode: block, kinds: [email, phone], threshold: "0.5", recognizer: { type: presidio } }
slo: { command: 300ms, query: 100ms, availability: 99.9% }
fanout: { rate: 500 }
limits: { analytics_page: 5s, analytics_stream: 1m, call_timeout: 10s, idempotency_ttl: 24h }
ingress:
  - { type: http, listen: ":8080" }
`))
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case c.ContextMain["Billing"] != "billing", c.ContextPeers["Dispatch"] != "https://dispatch:8443", c.ContextPeerCA["Dispatch"] != "/etc/ca.pem":
		t.Errorf("contexts: %v %v %v", c.ContextMain, c.ContextPeers, c.ContextPeerCA)
	case len(c.ContextsOff) != 2 || len(c.ContextsBus) != 1 || c.ContextsBus[0] != "Ordering":
		t.Errorf("contexts served: off %v, bus %v", c.ContextsOff, c.ContextsBus)
	case c.CallsRetention != 30*24*time.Hour || c.UsageWindow != 12*time.Hour || !c.UsageSet || c.Logs.Format != "json" || c.Logs.Level != "debug":
		t.Errorf("telemetry: %v %v %+v", c.CallsRetention, c.UsageWindow, c.Logs)
	case c.Gateway != "http://engine-api:8080":
		t.Errorf("gateway: %q", c.Gateway)
	case c.Egress == nil || c.Egress.Mode != "block" || len(c.Egress.Kinds) != 2 || c.Egress.Threshold != 0.5 || c.Egress.Recognizer == nil:
		t.Errorf("egress: %+v", c.Egress)
	case c.SLO.Command != 300*time.Millisecond || c.SLO.Query != 100*time.Millisecond || c.SLO.Availability != 99.9:
		t.Errorf("slo: %+v", c.SLO)
	case c.FanoutRate != 500:
		t.Errorf("fanout: %v", c.FanoutRate)
	case c.Limits.AnalyticsPage != 5*time.Second || c.Limits.CallTimeout != 10*time.Second:
		t.Errorf("limits: %+v", c.Limits)
	}
	if err := c.MetricsListen(":9191"); err != nil || c.Metrics.Get("listen").Value != ":9191" {
		t.Errorf("MetricsListen: %v", err)
	}
	if c.HTTP() == nil {
		t.Error("no http ingress")
	}
	off, err := Decode([]byte("telemetry: { calls: off, usage: off }\n"))
	if err != nil || !off.CallsOff || !off.UsageOff {
		t.Errorf("telemetry off: %+v %v", off, err)
	}
	if err := off.MetricsListen(":1"); err == nil {
		t.Error("MetricsListen without prometheus")
	}
	other, err := Decode([]byte("ingress:\n  - { type: queue }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if other.HTTP() != nil {
		t.Error("an http ingress where none is")
	}
	if err := other.Listen(":1"); err == nil {
		t.Error("Listen without an http ingress")
	}
}

// TestSectionErrors: each mistake of those sections named with its line.
func TestSectionErrors(t *testing.T) {
	for in, want := range map[string]string{
		"- a\n":                                                              "expected a map of sections",
		"engine: stateless\nstateless: x\n":                                  "stateless: expected a map of settings",
		"contexts:\n  A: x\n":                                                "contexts.A: expected {main, serve}",
		"contexts:\n  A: { nope: 1 }\n":                                      `unknown key "nope"`,
		"contexts:\n  A: { serve: maybe }\n":                                 "serve",
		"contexts:\n  A: { at: \"http://a:1\" }\n":                           `contexts.A.at "http://a:1": the address of the process that serves it`,
		"contexts:\n  A: { serve: false, at: \"ftp://a\" }\n":                "contexts.A.at",
		"contexts:\n  A: { serve: false, at: \"http://a:1\", ca: x }\n":      "contexts.A.ca: the authority of an https peer",
		"contexts:\n  A: { bus: true }\n":                                    "contexts.A: bus: true is a context of another process",
		"contexts:\n  A: { bus: maybe }\n":                                   "bus",
		"stores: x\n":                                                        "stores: expected a map name → store",
		"projections: x\n":                                                   "projections: expected a map projection → store",
		"stores:\n  a: { type: memory }\nstate: a\nprojections:\n  X: [a]\n": "projections.X: expected a store name",
		"integrations: x\n":                                                  "integrations: expected a map system → transport",
		"tenants: x\n":                                                       "tenants: expected a map tenant",
		"telemetry: { calls: on }\n":                                         "telemetry.calls: off, or {retention: 30d}",
		"telemetry: { calls: { retention: 0d } }\n":                          "telemetry.calls.retention: a duration over 0",
		"telemetry: { usage: { window: soon } }\n":                           "telemetry.usage.window: a duration over 0",
		"telemetry: { usage: { days: 3 } }\n":                                `unknown key "days"`,
		"telemetry: { nope: 1 }\n":                                           `unknown key "nope"`,
		"gateway: { api: engine }\n":                                         `gateway.api "engine": the api role's address`,
		"gateway: { url: x }\n":                                              `unknown key "url"`,
		"egress: { mode: drop }\n":                                           `egress.mode "drop": mask, block or allow`,
		"egress: { mode: mask, threshold: \"2\" }\n":                         `egress.threshold "2": a score from 0 to 1`,
		"egress: { nope: 1 }\n":                                              `unknown key "nope"`,
		"slo: { availability: 100% }\n":                                      `slo.availability "100%": a share of the calls in percent`,
		"slo: { command: fast }\n":                                           "command",
		"slo: { nope: 1 }\n":                                                 `unknown key "nope"`,
		"fanout: { rate: -5 }\n":                                             "fanout.rate: the rows a second",
		"fanout: { nope: 1 }\n":                                              `unknown key "nope"`,
		"limits: { analytics_page: soon }\n":                                 "analytics_page",
		"limits: { call_timeout: soon }\n":                                   "call_timeout",
		"main_stores: [nowhere]\n":                                           `no store "nowhere"`,
		"context_stores: [nowhere]\n":                                        `no store "nowhere"`,
		"stores:\n  a: { type: memory }\n  b: { type: memory }\nstate: a\nevents: b\nmain_stores: [b]\n": "events: tenants with main stores of their own keep their events there",
	} {
		_, err := Decode([]byte(in))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v; want %q", in, err, want)
		}
	}
}
