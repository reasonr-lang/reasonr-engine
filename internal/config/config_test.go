package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestFull(t *testing.T) {
	data, err := os.ReadFile("testdata/full.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	dsn, _ := c.Stores["main"].String("dsn", "")
	urls, _ := c.Stores["search"].Strings("urls")
	if c.State != "main" || dsn != "postgres://app@db/main" || len(urls) != 1 || urls[0] != "https://os:9200" {
		t.Errorf("stores: %q %q %v", c.State, dsn, urls)
	}
	if c.Projections["OrderMart"] != "search" || c.Projections["default"] != "main" || c.Events != "analytics" {
		t.Errorf("projections: %v, events %q", c.Projections, c.Events)
	}
	if Type(c.Bus) != "kafka" || !c.BusNotifications {
		t.Errorf("bus: %v", c.Bus)
	}
	if Type(c.Integrations["Matching"]) != "grpc" || len(c.Integrations) != 2 || c.RequestWorkers != 32 || c.IntegrationsAuth.Get("kid").Value != "2026-10" || Type(c.Hub) != "postgres" || len(c.Delivery) != 2 {
		t.Errorf("integrations, hub, delivery")
	}
	if len(c.Ingress) != 2 || Type(c.Ingress[1]) != "grpc" {
		t.Fatalf("ingress: %d", len(c.Ingress))
	}
	if r, _ := c.Ingress[0].Get("log").Bool("requests", false); !r {
		t.Error("ingress[0].log.requests")
	}
	if l, _ := c.Ingress[1].String("listen", ""); l != ":9090" {
		t.Errorf("ingress[1].listen %q", l)
	}
	claim, _ := c.Auth[0].Get("actor").Get("type").String("claim", "")
	if len(c.Auth) != 1 || Type(c.Auth[0]) != "jwt" || claim != "actor_type" {
		t.Errorf("auth: %q", claim)
	}
	if c.Tenants["acme-staging"] != "acme" || c.Tenants["default"] != "base" || len(c.Tenants) != 3 {
		t.Errorf("tenants: %v", c.Tenants)
	}
	if r := c.RequestRetry; r.Initial != 500*time.Millisecond || r.Multiplier != 1.5 || r.MaxInterval != 30*time.Second || r.MaxElapsed != 2*time.Hour {
		t.Errorf("integrations.retry: %+v", r)
	}
	if c.Logs.Format != "json" || Type(c.Metrics) != "prometheus" || Type(c.Traces) != "otlp" {
		t.Errorf("telemetry")
	}
	if c.Limits.Retries != 16 || c.Limits.ConsistencyWait != 2*time.Second || c.Limits.IdempotencyTTL != 24*time.Hour {
		t.Errorf("limits: %+v", c.Limits)
	}
}

func TestCrypto(t *testing.T) {
	c, err := Decode([]byte("stores:\n  main: { type: memory }\n  audit: { type: memory }\nstate: main\n" +
		"crypto:\n  kms: { type: local, key_env: K }\n  cache: { subjects: 10, ttl: 1m }\n  forget_log: audit\n"))
	if err != nil {
		t.Fatal(err)
	}
	if Type(c.Crypto.KMS) != "local" || c.Crypto.Subjects != 10 || c.Crypto.TTL != time.Minute || c.Crypto.ForgetLog != "audit" {
		t.Fatalf("crypto: %+v", c.Crypto)
	}
}

func TestImpersonation(t *testing.T) {
	c, err := Decode([]byte("impersonation:\n  roles: [admin, support]\n"))
	if err != nil || len(c.Impersonation) != 2 || c.Impersonation[0] != "admin" || c.Impersonation[1] != "support" {
		t.Fatalf("impersonation: %v %v", c.Impersonation, err)
	}
	if c, err = Decode([]byte("# empty\n")); err != nil || c.Impersonation != nil {
		t.Fatalf("no one acts as another actor by default: %v %v", c.Impersonation, err)
	}
}

func TestTraining(t *testing.T) {
	c, err := Decode([]byte("training: { reset: \"03:30\", zone: Europe/Berlin }\n"))
	if err != nil || c.Training == nil || c.Training.Reset != 3*time.Hour+30*time.Minute || c.Training.Zone.String() != "Europe/Berlin" {
		t.Fatalf("training: %+v %v", c.Training, err)
	}
	if c, err = Decode([]byte("training: {}\n")); err != nil || c.Training.Reset != 4*time.Hour || c.Training.Zone != time.UTC {
		t.Fatalf("the defaults: %+v %v", c.Training, err)
	}
	if c, err = Decode([]byte("# empty\n")); err != nil || c.Training != nil {
		t.Fatalf("no training tenants by default: %+v %v", c.Training, err)
	}
	for in, want := range map[string]string{
		"training: { reset: 4 }\n":                   "training.reset: a time of day",
		"training: { zone: Mars/Base }\n":            "training.zone",
		"training: { every: 1d }\n":                  `unknown key "every"`,
		"tenants:\n  training-x: {}\ntraining: {}\n": "a training tenant's",
	} {
		if _, err := Decode([]byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v; want %q", in, err, want)
		}
	}
}

func TestDefaults(t *testing.T) {
	c, err := Decode([]byte("# empty\n"))
	if err != nil || c.State != "main" || Type(c.Stores["main"]) != "memory" || c.Tenants["default"] != "base" || len(c.Ingress) != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = Decode([]byte("stores:\n  db: { type: memory }\n"))
	if err != nil || c.State != "db" {
		t.Fatalf("a single store is the main one: %v", err)
	}
}

func TestErrors(t *testing.T) {
	for in, want := range map[string]string{
		"engine: stores\n":                                        "1: engine",
		"stors: {}\n":                                             `1: unknown key "stors"`,
		"stores:\n  a: { dsn: x }\n":                              "2: stores.a: no type",
		"stores:\n  a: { type: memory }\nstate: b\n":              `3: state: no store "b"`,
		"projections:\n  X: nope\n":                               `2: X: no store "nope"`,
		"tenants:\n  t1: { extension: base }\n":                   "2: tenants.t1: base is not an extension; do not write extension for the base model",
		"limits: { retries: many }\n":                             "1: retries: expected an integer",
		"limits: { consistency_wait: 2 }\n":                       "1: consistency_wait: expected a duration",
		"notifications: { delivery: [sse] }\n":                    `1: delivery "sse"`,
		"state: main\nstate: x\n":                                 `2: key "state" is repeated`,
		"stores:\n  a: { type: memory\n":                          "2: expected",
		"stores:\n\ta: x\n":                                       "2: a tab",
		"tenants:\n  t1: { extension: 'a }\n":                     "2: unclosed string",
		"telemetry:\n  logs: { colour: red }\n":                   `2: unknown key "colour"`,
		"ingress:\n  - type: http\n   listen: x\n":                "3: expected a list item",
		"stores:\n  a: { type: memory }\n  b: { type: memory }\n": "state: set",
		"crypto: { kms: { key: x } }\n":                           "crypto.kms: no type",
		"crypto: { forget_log: audit }\n":                         `no store "audit"`,
		"crypto: { cache: { size: 1 } }\n":                        `unknown key "size"`,
		"integrations:\n  workers: -1\n":                          "2: integrations.workers: expected a positive",
		"integrations:\n  workers: many\n":                        "2: workers: expected an integer",
		"limits: { request_ttl: 1h }\n":                           `1: unknown key "request_ttl"`,
		"integrations:\n  retry: { multiplier: 0.5 }\n":           "2: integrations.retry.multiplier: expected a number of at least 1",
		"integrations:\n  retry: { initial: -1s }\n":              "2: integrations.retry.initial: expected a positive",
		"integrations:\n  retry: { max_elapsed: 1 }\n":            "2: max_elapsed: expected a duration",
		"integrations:\n  retry: 3\n":                             "2: integrations.retry: expected a map",
		"integrations:\n  auth: x\n":                              "2: integrations.auth: expected a map",
		"integrations:\n  auth: { key: x }\n":                     `2: unknown key "key"`,
		"bus:\n  type: log\n  publish: [A.b]\n":                   "3: bus.publish is no longer supported",
		"bus: { type: log, notifications: maybe }\n":              "notifications",
		"impersonation: { role: admin }\n":                        `unknown key "role"`,
		"tenants:\n  t1: { analytics: big }\n":                    `tenants.t1.analytics: no store "big"`,
	} {
		_, err := Decode([]byte(in))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v; want %q", in, err, want)
		}
	}
}

func TestYAML(t *testing.T) {
	n, err := Parse([]byte(`
a:
  - x
  - "y # not a comment"
  -
    k: v
  - [1, {p: q, r: [s]}]
b: 'it''s'
c:
- 1
- 2
d: ~
e: http://host:80/path#frag
`))
	if err != nil {
		t.Fatal(err)
	}
	a := n.Get("a")
	if a.Kind != List || len(a.Values) != 4 || a.Values[1].Value != "y # not a comment" || a.Values[2].Get("k").Value != "v" {
		t.Fatalf("a: %+v", a)
	}
	if r := a.Values[3].Values[1].Get("r"); r == nil || r.Values[0].Value != "s" {
		t.Error("nested flow collections")
	}
	if n.Get("b").Value != "it's" || len(n.Get("c").Values) != 2 || n.Get("d").Kind != Null || n.Get("e").Value != "http://host:80/path#frag" {
		t.Errorf("b, c, d, e: %+v", n)
	}
}

// TestFilesS3: files as a bucket of an S3-compatible store, its defaults
// and its errors (compiler plan 0042, P2).
func TestFilesS3(t *testing.T) {
	base := "stores:\n  main: { type: memory }\nstate: main\n"
	c, err := Decode([]byte(base + "files: { type: s3, endpoint: \"http://rustfs:9000\", bucket: files }\n"))
	if err != nil {
		t.Fatal(err)
	}
	f := c.FilesS3
	if f == nil || f.Endpoint != "http://rustfs:9000" || f.Bucket != "files" || f.Region != "us-east-1" || !f.PathStyle ||
		f.AccessKeyEnv != "REASONR_S3_ACCESS_KEY" || f.SecretKeyEnv != "REASONR_S3_SECRET_KEY" || c.Files != "" {
		t.Fatalf("files: %+v", f)
	}
	if c, err := Decode([]byte(base + "files: /var/lib/reasonr/files\n")); err != nil || c.Files != "/var/lib/reasonr/files" || c.FilesS3 != nil {
		t.Fatalf("a directory: %v %+v", err, c)
	}
	for _, bad := range []string{
		"files: { type: gcs, endpoint: x, bucket: y }\n",
		"files: { type: s3, bucket: y }\n",
		"files: { type: s3, endpoint: x, bucket: y, colour: red }\n",
	} {
		if _, err := Decode([]byte(base + bad)); err == nil {
			t.Errorf("no error: %s", bad)
		}
	}
}

// TestTenantAnalytics: a tenant's analytics in a store of its own (compiler
// plan 0047, A8).
func TestTenantAnalytics(t *testing.T) {
	c, err := Decode([]byte("stores:\n  main: { type: memory }\n  big: { type: memory }\nstate: main\nanalytics: main\ntenants:\n  default: {}\n  acme: { analytics: big }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Analytics != "main" || c.TenantAnalytics["acme"] != "big" || len(c.TenantAnalytics) != 1 || c.Tenants["acme"] != "base" {
		t.Errorf("%q %v %v", c.Analytics, c.TenantAnalytics, c.Tenants)
	}
}

// TestTenantMain: a tenant's main store of its own (compiler plan 0047, A8);
// the events then stay in each main store.
func TestTenantMain(t *testing.T) {
	c, err := Decode([]byte(`stores:
  main: {type: memory}
  big: {type: memory}
state: main
tenants:
  default: {}
  acme: {main: big}
  small: {main: main}
events: main
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.TenantMain["acme"] != "big" || len(c.TenantMain) != 1 {
		t.Errorf("%v", c.TenantMain)
	}
	if _, err := Decode([]byte("stores:\n  main: {type: memory}\n  big: {type: memory}\n  ev: {type: memory}\nstate: main\ntenants:\n  acme: {main: big}\nevents: ev\n")); err == nil || !strings.Contains(err.Error(), "keep their events there") {
		t.Errorf("events apart: %v", err)
	}
	if _, err := Decode([]byte("stores:\n  main: {type: memory}\ntenants:\n  acme: {main: nope}\n")); err == nil || !strings.Contains(err.Error(), `no store "nope"`) {
		t.Errorf("an unknown store: %v", err)
	}
}

// TestFanoutRate: fanout.rate is the rows a second of each tenant's
// fan-outs (compiler plan 0049); anything but a positive number is an error.
func TestFanoutRate(t *testing.T) {
	c, err := Decode([]byte("fanout: { rate: 500 }\n"))
	if err != nil || c.FanoutRate != 500 {
		t.Fatalf("fanout.rate: %v %v", c, err)
	}
	for _, bad := range []string{"fanout: { rate: -1 }\n", "fanout: { rate: fast }\n", "fanout: { pace: 1 }\n"} {
		if _, err := Decode([]byte(bad)); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// TestFrameworkFlags: framework.flags sets the framework's run-time flags
// by name (compiler plan 0056).
func TestFrameworkFlags(t *testing.T) {
	c, err := Decode([]byte("framework:\n  flags: { port.loadRows: true, other.flag: false }\n"))
	if err != nil || !c.Flags["port.loadRows"] || c.Flags["other.flag"] || len(c.Flags) != 2 {
		t.Fatalf("framework.flags: %v %v", c.Flags, err)
	}
	for _, bad := range []string{"framework: { flags: [port.loadRows] }\n", "framework: { flags: { port.loadRows: yes please } }\n", "framework: { tags: {} }\n"} {
		if _, err := Decode([]byte(bad)); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// TestContextMain: contexts as a map names a bounded context's own main
// store and the contexts this process does not serve (compiler plan 0050).
func TestContextMain(t *testing.T) {
	c, err := Decode([]byte("stores: { main: { type: memory }, billing: { type: memory } }\nstate: main\ncontexts: { Billing: { main: billing }, Dispatch: { serve: false } }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.ContextMain["Billing"] != "billing" || len(c.ContextMain) != 1 || len(c.ContextsOff) != 1 || c.ContextsOff[0] != "Dispatch" || c.Contexts != nil {
		t.Fatalf("contexts: %v %v %v", c.ContextMain, c.ContextsOff, c.Contexts)
	}
	if c, err := Decode([]byte("contexts: [Ordering, Auth]\n")); err != nil || len(c.Contexts) != 2 || c.ContextMain != nil {
		t.Fatalf("contexts as a list: %v %v", c, err)
	}
	if _, err := Decode([]byte("contexts: { Billing: { store: x } }\n")); err == nil {
		t.Fatal("an unknown key of a context is accepted")
	}
}

// TestExecution: tenants.<t>.execution says how a tenant's model runs
// (compiler plan 0055).
func TestExecution(t *testing.T) {
	c, err := Decode([]byte("tenants:\n  default: {execution: compiled}\n  demo: {demo: true}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.TenantExecution["default"] != "compiled" || c.TenantExecution["demo"] != "" {
		t.Fatalf("executions: %v", c.TenantExecution)
	}
	if _, err := Decode([]byte("tenants:\n  default: {execution: jit}\n")); err == nil || !strings.Contains(err.Error(), "interpreted, compiled or differential") {
		t.Fatalf("an unknown execution: %v", err)
	}
}
