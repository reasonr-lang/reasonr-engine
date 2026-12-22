package config

import (
	"cmp"
	"errors"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/obs"
)

// Config is the engine configuration. Component settings are nodes: the
// adapter factories read them by their type.
type Config struct {
	// Engine is the engine kind; stateless by default. The kinds are
	// registered by their modules (registry.RegisterKind).
	Engine string
	// Settings is the section named after an engine kind other than
	// stateless (for example, a kind named acme reads acme: …); the
	// kind's module parses it.
	Settings *Node
	// Plugins are the binary plugins (.so) the binary loads before it reads
	// the rest (plan 0024), relative to the configuration file.
	Plugins []string
	// Stores are the stores by name; each has a type and adapter settings.
	Stores map[string]*Node
	// State is the store of entities, timers, the outbox, uniqueness.
	State string
	// Projections is the projection store: "default" and by projection
	// name. A projection in the State store is synchronous, in another one asynchronous.
	Projections map[string]string
	Events      string // the event store; "" — not stored
	// Analytics is the store of the analytics rows (compiler plan 0047):
	// the aggregate searches read it; "" — none, unless the state store is
	// in memory, which keeps them.
	Analytics string
	// TenantAnalytics are the tenants whose analytics are in a store of
	// their own (tenants.<t>.analytics, plan 0047 A8): by tenant, the store.
	TenantAnalytics map[string]string
	// TenantMain are the tenants whose main store is one of their own
	// (tenants.<t>.main, plan 0047 A8): by tenant, the store.
	TenantMain map[string]string
	// MainStores are the main stores of tenants placed apart besides
	// those tenants.<t>.main names (main_stores): a tenant moves to one
	// with reasonrd tenant move, then engine.yaml names it.
	MainStores []string
	// Files is the directory of uploaded files (compiler plan 0028); "" —
	// in memory.
	Files string
	// FilesS3 is files: {type: s3, …}: the uploads in a bucket of an
	// S3-compatible store (compiler plan 0042, P2).
	FilesS3 *FilesS3
	// Features is the store of the feature flag state and journal (RFC
	// §23.4); State by default.
	Features string
	Bus      *Node // the bus: all events from the event store (RFC §31)
	// BusCodec is the codec of bus message bodies (bus.codec, plan 0021):
	// json by default.
	BusCodec string
	// BusNotifications is bus.notifications: publish notifications to the
	// bus without delivery guarantees.
	BusNotifications bool
	Integrations     map[string]*Node // the transport to the integration service: default and per external system
	// RequestWorkers is integrations.workers: concurrent sends of external
	// requests; 0 — the default (64).
	RequestWorkers int
	Hub            *Node    // the notification hub (notifications.hub)
	Delivery       []string // notification delivery to other actors: websocket, longpoll
	Ingress        []*Node  // incoming transports
	Auth           []*Node  // authenticators
	// Impersonation is impersonation.roles: callers with one of these
	// roles may act as an actor of the model (X-Reasonr-Act-As); nil — no
	// one, except in test mode.
	Impersonation []string

	// RequestRetry is integrations.retry: the retry strategy of external
	// requests.
	RequestRetry Retry
	// IntegrationsAuth is integrations.auth: the engine's JWT signing key
	// for the integration service; nil — not set (in --test a key is
	// created at startup).
	IntegrationsAuth *Node
	// Contexts are the model's bounded contexts this process serves (RFC
	// §23.2): their commands, queries and ACL reactions to events of other
	// bounded contexts; nil — all. The processes share the main store:
	// events of other bounded contexts come from the outbox.
	Contexts []string
	// ContextMain names a bounded context's own main store
	// (contexts.<C>.main, compiler plan 0050): its records, timers,
	// outbox and sequences are there, apart from state:'s; the others'
	// stay in state:. ContextsOff are the contexts the map names that this
	// process does not serve (contexts.<C>.serve: false).
	ContextMain map[string]string
	ContextsOff []string
	// ContextStores are the main stores a bounded context moves to
	// (context_stores, reasonrd context move, compiler plan 0050, C5)
	// besides those contexts.<C>.main names: every process names them.
	ContextStores []string
	// ContextsBus are the bounded contexts whose events come from the bus
	// (contexts.<C>.bus: true): they run in other processes, with stores
	// this one does not reach.
	ContextsBus []string
	// ContextPeers are the addresses of the processes that serve bounded
	// contexts this one does not (contexts.<C>.at): its API forwards their
	// calls there (compiler plan 0050, C3).
	ContextPeers map[string]string
	// ContextPeerCA is a peer's certificate authority (contexts.<C>.ca, a
	// PEM file) when its address is https; "" — the system's.
	ContextPeerCA map[string]string
	// Tenants maps a data tenant to a model: base (no extension) or an extension name.
	Tenants map[string]string
	// TenantExecution is how a tenant's model runs (tenants.<t>.execution,
	// compiler plan 0055): interpreted (the default), compiled — its
	// compiled code linked into the binary, differential — both, compared.
	TenantExecution map[string]string
	// TenantThemes are the brands of the tenants' apps (compiler plan 0053,
	// U3): by tenant, by app ("" for every app), a theme of ui.themes.
	TenantThemes map[string]map[string]string
	// Demo holds the tenants with demo: true (RFC §27.5): demo data, the
	// scenario clock offset (Reasonr-Time-Offset), test sign-in and fakes of
	// external systems.
	Demo map[string]bool
	// Training turns on the tours' training tenants outside test mode
	// (compiler plan 0059, R3): each person's own, filled by the tour's demo,
	// made new once a day; nil — none (a tour that acts plays where the
	// person is).
	Training *Training
	Logs     Logs
	Metrics  *Node // telemetry.metrics
	Traces   *Node // telemetry.traces
	// CallsOff turns the call journal off (telemetry.calls: off, compiler
	// plan 0051, G1); CallsRetention is how long it keeps a call
	// (telemetry.calls.retention, 90 days by default).
	CallsOff       bool
	CallsRetention time.Duration
	// UsageOff turns the usage bits off (telemetry.usage: off, plan 0051,
	// G6); UsageWindow is the window of the report (telemetry.usage.window,
	// 30 days by default). UsageSet: telemetry.usage is written — test mode
	// records no usage unless it is.
	UsageOff    bool
	UsageSet    bool
	UsageWindow time.Duration
	Limits      Limits
	// SLO are the environment's default objectives (compiler plan 0048,
	// §6): a command's and a query's p99, the availability; a call's @slo wins.
	SLO obs.Objectives
	// Egress is the policy of what goes to external models (compiler plan
	// 0054): the assistant's prompts, the agents' tool results; nil — not
	// configured (mask, but in test mode).
	Egress *Egress
	// Flags are the framework's run-time flags (framework.flags, compiler
	// plan 0056) by name; REASONR_FLAGS applies after them.
	Flags map[string]bool
	// FanoutRate is the rows a second each tenant's fan-outs run at
	// (fanout.rate, compiler plan 0049); 0 — as fast as the timers fire.
	FanoutRate float64
	// Gateway is the address of the api role a gateway process forwards
	// its writes to (gateway.api, compiler plan 0049); "" — none.
	Gateway string
	Crypto  Crypto
	// Root is the parsed file: line numbers for diagnostics (nil for Default).
	Root *Node
}

// Logs are the log settings.
type Logs struct {
	Format string // text, json
	Level  string // debug, info, warn, error
}

// Crypto configures personal data (RFC §20).
type Crypto struct {
	KMS       *Node         // crypto.kms; nil — not set (KMS memory in --test)
	Subjects  int           // crypto.cache.subjects: the size of the subject key cache; 0 — the default
	TTL       time.Duration // crypto.cache.ttl: how long a subject key stays in the cache; 0 — the default
	ForgetLog string        // crypto.forget_log: the store of the forget journal; "" — not kept
}

// Limits are the kernel limits.
type Limits struct {
	Retries         int
	ConsistencyWait time.Duration
	IdempotencyTTL  time.Duration
	// AnalyticsPage and AnalyticsStream are how long an aggregate search
	// may run, a page's and a stream's (compiler plan 0047): past it the
	// query stops with tooHeavy. 0 — 10 s and 10 min.
	AnalyticsPage, AnalyticsStream time.Duration
	// CallTimeout is how long one attempt of a command or a query waits on
	// the stores before it is unavailable for now (503, repeated by the
	// apps): a store that hangs rather than refuses. 0 — 15 s.
	CallTimeout time.Duration
}

// Retry is the retry strategy of external requests (integrations.retry);
// zero fields mean the defaults.
type Retry struct {
	Initial     time.Duration
	Multiplier  float64
	MaxInterval time.Duration
	MaxElapsed  time.Duration // only for requests without a deadline timer
}

// Default is the configuration without a file: everything in memory, HTTP
// on :8080, tenant default with the base model.
func Default() *Config {
	return &Config{
		Engine:      "stateless",
		Stores:      map[string]*Node{"main": typeNode("memory")},
		State:       "main",
		Features:    "main",
		Projections: map[string]string{"default": "main"},
		Hub:         typeNode("memory"),
		Delivery:    []string{"websocket"},
		Ingress:     []*Node{{Kind: Map, Keys: []string{"type", "listen"}, Values: []*Node{scalar("http"), scalar(":8080")}}},
		Tenants:     map[string]string{"default": "base"},
		SLO:         obs.DefaultObjectives,
	}
}

// HTTP returns the first type: http ingress or nil.
func (c *Config) HTTP() *Node {
	for _, n := range c.Ingress {
		if Type(n) == "http" {
			return n
		}
	}
	return nil
}

// Listen sets the http ingress address (reasonrd --listen): of the first
// type: http ingress.
func (c *Config) Listen(addr string) error {
	for _, n := range c.Ingress {
		if Type(n) == "http" {
			n.Set("listen", scalar(addr))
			return nil
		}
	}
	return errors.New("the ingress has no type: http entry")
}

// MetricsListen sets telemetry.metrics.listen (reasonrd serve
// --metrics-listen): the metrics of several processes on one host.
func (c *Config) MetricsListen(addr string) error {
	if c.Metrics == nil || Type(c.Metrics) != "prometheus" {
		return errors.New("telemetry.metrics is not type: prometheus")
	}
	c.Metrics.Set("listen", scalar(addr))
	return nil
}

func scalar(s string) *Node { return &Node{Kind: Scalar, Value: s} }

func typeNode(t string) *Node {
	return &Node{Kind: Map, Keys: []string{"type"}, Values: []*Node{scalar(t)}}
}

// Load reads the configuration from a file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Decode(data)
}

// Decode parses and checks the configuration: unknown keys, store
// references, required fields. Missing sections are as in Default.
func Decode(data []byte) (*Config, error) {
	root, err := Parse(data)
	if err != nil {
		return nil, err
	}
	if root.Kind != Map {
		return nil, errAt(root.Line, "expected a map of sections")
	}
	c := Default()
	c.Root = root
	if c.Engine, err = root.String("engine", "stateless"); err != nil {
		return nil, err
	}
	keys := []string{"engine", "stores", "state", "projections", "events", "files", "bus", "integrations", "notifications",
		"ingress", "auth", "impersonation", "tenants", "telemetry", "limits", "crypto", "ui", "features", "contexts", "plugins", "analytics", "main_stores", "context_stores", "slo", "fanout", "gateway", "egress", "framework", "training"}
	// The kind's own section, named after it (stateless: {timer_workers: 32}).
	if slices.Contains(keys, c.Engine) {
		return nil, errAt(root.Get("engine").Line, "engine %q: the name of a configuration section", c.Engine)
	}
	keys = append(keys, c.Engine)
	c.Settings = root.Get(c.Engine)
	if c.Settings == nil {
		c.Settings = &Node{Kind: Map}
	}
	if c.Settings.Kind != Map {
		return nil, errAt(c.Settings.Line, "%s: expected a map of settings", c.Engine)
	}
	if err := root.Only(keys...); err != nil {
		return nil, err
	}
	if n := root.Get("contexts"); n != nil && n.Kind == Map {
		// contexts: {Billing: {main: billing}, Dispatch: {serve: false}} —
		// every bounded context is served but those of serve: false.
		c.ContextMain, c.ContextPeerCA = map[string]string{}, map[string]string{}
		for i, name := range n.Keys {
			v := n.Values[i]
			if v.Kind != Map && v.Kind != Null {
				return nil, errAt(v.Line, "contexts.%s: expected {main, serve}", name)
			}
			if err := v.Only("main", "serve", "bus", "at", "ca"); err != nil {
				return nil, err
			}
			if store, err := v.String("main", ""); err != nil {
				return nil, err
			} else if store != "" {
				c.ContextMain[name] = store
			}
			serve, err := v.Bool("serve", true)
			if err != nil {
				return nil, err
			}
			if !serve {
				c.ContextsOff = append(c.ContextsOff, name)
			}
			at, err := v.String("at", "")
			if err != nil {
				return nil, err
			}
			if at != "" {
				if u, err := url.Parse(at); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || serve {
					return nil, errAt(v.Line, "contexts.%s.at %q: the address of the process that serves it, http://billing:8080, with serve: false", name, at)
				}
				if c.ContextPeers == nil {
					c.ContextPeers = map[string]string{}
				}
				c.ContextPeers[name] = at
			}
			// ca: the certificate authority of an https peer's certificate
			// (PEM); without it the system's.
			if c.ContextPeerCA[name], err = v.String("ca", ""); err != nil {
				return nil, err
			}
			if c.ContextPeerCA[name] != "" && !strings.HasPrefix(at, "https://") {
				return nil, errAt(v.Line, "contexts.%s.ca: the authority of an https peer (at: https://…)", name)
			}
			bus, err := v.Bool("bus", false)
			if err != nil {
				return nil, err
			}
			if bus {
				if serve {
					return nil, errAt(v.Line, "contexts.%s: bus: true is a context of another process — serve: false", name)
				}
				c.ContextsBus = append(c.ContextsBus, name)
			}
		}
	} else if c.Contexts, err = root.Strings("contexts"); err != nil {
		return nil, err
	}
	if c.Plugins, err = root.Strings("plugins"); err != nil {
		return nil, err
	}
	if s := root.Get("stores"); s != nil {
		if s.Kind != Map {
			return nil, errAt(s.Line, "stores: expected a map name → store")
		}
		c.Stores = map[string]*Node{}
		for i, name := range s.Keys {
			if err := needType(s.Values[i], "stores."+name); err != nil {
				return nil, err
			}
			c.Stores[name] = s.Values[i]
		}
		c.State = ""
	}
	if c.State, err = root.String("state", c.State); err != nil {
		return nil, err
	}
	if c.State == "" {
		if len(c.Stores) != 1 {
			return nil, errAt(root.Line, "state: set the main store")
		}
		for name := range c.Stores {
			c.State = name
		}
	}
	if err := c.store(root, "state", c.State); err != nil {
		return nil, err
	}
	c.Projections = map[string]string{"default": c.State}
	if p := root.Get("projections"); p != nil {
		if p.Kind != Map {
			return nil, errAt(p.Line, "projections: expected a map projection → store")
		}
		for i, name := range p.Keys {
			v := p.Values[i]
			if v.Kind != Scalar {
				return nil, errAt(v.Line, "projections.%s: expected a store name", name)
			}
			if err := c.store(p, name, v.Value); err != nil {
				return nil, err
			}
			c.Projections[name] = v.Value
		}
	}
	if c.Features, err = root.String("features", c.State); err != nil {
		return nil, err
	}
	if err := c.store(root, "features", c.Features); err != nil {
		return nil, err
	}
	if c.Events, err = root.String("events", ""); err != nil {
		return nil, err
	}
	if f := root.Get("files"); f != nil && f.Kind == Map {
		if c.FilesS3, err = filesS3(f); err != nil {
			return nil, err
		}
	} else if c.Files, err = root.String("files", ""); err != nil {
		return nil, err
	}
	if c.Events != "" {
		if err := c.store(root, "events", c.Events); err != nil {
			return nil, err
		}
	}
	if c.Analytics, err = root.String("analytics", ""); err != nil {
		return nil, err
	}
	if c.Analytics != "" {
		if err := c.store(root, "analytics", c.Analytics); err != nil {
			return nil, err
		}
	}
	if c.Bus = root.Get("bus"); c.Bus != nil {
		if p := c.Bus.Get("publish"); p != nil {
			return nil, errAt(p.Line, "bus.publish is no longer supported: every event from the event store (events) is published to the bus; remove bus.publish")
		}
		if c.BusNotifications, err = c.Bus.Bool("notifications", false); err != nil {
			return nil, err
		}
		// The codec of the message bodies is the engine's: the bus adapter
		// gets the messages encoded.
		if c.BusCodec, err = c.Bus.String("codec", "json"); err != nil {
			return nil, err
		}
		c.Bus.Delete("codec")
	}
	if err := c.crypto(root); err != nil {
		return nil, err
	}
	if in := root.Get("integrations"); in != nil {
		if in.Kind != Map {
			return nil, errAt(in.Line, "integrations: expected a map system → transport, and workers")
		}
		c.Integrations = map[string]*Node{}
		if c.RequestWorkers, err = in.Int("workers", 0); err != nil {
			return nil, err
		}
		if c.RequestWorkers < 0 {
			return nil, errAt(in.Get("workers").Line, "integrations.workers: expected a positive number")
		}
		if r := in.Get("retry"); r != nil {
			if err := c.retry(r); err != nil {
				return nil, err
			}
		}
		if a := in.Get("auth"); a != nil {
			if a.Kind != Map {
				return nil, errAt(a.Line, "integrations.auth: expected a map: key_file or key_env, kid, issuer, also")
			}
			if err := a.Only("key_file", "key_env", "kid", "issuer", "also"); err != nil {
				return nil, err
			}
			c.IntegrationsAuth = a
		}
		for i, name := range in.Keys {
			if name == "workers" || name == "auth" || name == "retry" {
				continue
			}
			if err := needType(in.Values[i], "integrations."+name); err != nil {
				return nil, err
			}
			c.Integrations[name] = in.Values[i]
		}
	}
	if n := root.Get("notifications"); n != nil {
		if err := n.Only("hub", "delivery"); err != nil {
			return nil, err
		}
		if h := n.Get("hub"); h != nil {
			if err := needType(h, "notifications.hub"); err != nil {
				return nil, err
			}
			c.Hub = h
		}
		if d, err := n.Strings("delivery"); err != nil {
			return nil, err
		} else if d != nil {
			c.Delivery = d
		}
		for _, d := range c.Delivery {
			if d != "websocket" && d != "longpoll" {
				return nil, errAt(n.Get("delivery").Line, "delivery %q is not supported (websocket, longpoll)", d)
			}
		}
	}
	if c.Ingress, err = items(root, "ingress", c.Ingress); err != nil {
		return nil, err
	}
	if c.Auth, err = items(root, "auth", nil); err != nil {
		return nil, err
	}
	if m := root.Get("impersonation"); m != nil {
		if err := m.Only("roles"); err != nil {
			return nil, err
		}
		if c.Impersonation, err = m.Strings("roles"); err != nil {
			return nil, err
		}
	}
	if t := root.Get("tenants"); t != nil {
		if t.Kind != Map {
			return nil, errAt(t.Line, "tenants: expected a map tenant → {extension: …, demo: true}")
		}
		c.Tenants = map[string]string{}
		for i, name := range t.Keys {
			v := t.Values[i]
			if err := v.Only("extension", "demo", "analytics", "main", "theme", "execution"); err != nil {
				return nil, err
			}
			if ex, err := v.String("execution", ""); err != nil {
				return nil, err
			} else if ex != "" {
				if ex != "interpreted" && ex != "compiled" && ex != "differential" {
					return nil, errAt(v.Line, "tenants.%s.execution: interpreted, compiled or differential, not %q", name, ex)
				}
				if c.TenantExecution == nil {
					c.TenantExecution = map[string]string{}
				}
				c.TenantExecution[name] = ex
			}
			ext, err := v.String("extension", "")
			if err != nil {
				return nil, err
			}
			an, err := v.String("analytics", "")
			if err != nil {
				return nil, err
			}
			if an != "" {
				if err := c.store(v, "tenants."+name+".analytics", an); err != nil {
					return nil, err
				}
				if c.TenantAnalytics == nil {
					c.TenantAnalytics = map[string]string{}
				}
				c.TenantAnalytics[name] = an
			}
			mainStore, err := v.String("main", "")
			if err != nil {
				return nil, err
			}
			if mainStore != "" && mainStore != c.State {
				if err := c.store(v, "tenants."+name+".main", mainStore); err != nil {
					return nil, err
				}
				if c.TenantMain == nil {
					c.TenantMain = map[string]string{}
				}
				c.TenantMain[name] = mainStore
			}
			if th := v.Get("theme"); th != nil {
				byApp, err := ThemeChoice(th, "tenants."+name+".theme")
				if err != nil {
					return nil, err
				}
				if c.TenantThemes == nil {
					c.TenantThemes = map[string]map[string]string{}
				}
				c.TenantThemes[name] = byApp
			}
			demo, err := v.Bool("demo", false)
			if err != nil {
				return nil, err
			}
			if demo {
				if c.Demo == nil {
					c.Demo = map[string]bool{}
				}
				c.Demo[name] = true
			}
			if ext == "base" {
				return nil, errAt(v.Line, "tenants.%s: base is not an extension; do not write extension for the base model", name)
			}
			c.Tenants[name] = cmp.Or(ext, "base")
		}
	}
	if n := root.Get("training"); n != nil {
		if c.Training, err = training(n); err != nil {
			return nil, err
		}
		for name := range c.Tenants {
			if strings.HasPrefix(name, TrainingPrefix) {
				return nil, errAt(root.Get("tenants").Line, "tenants.%s: a name beginning with %s is a training tenant's", name, TrainingPrefix)
			}
		}
	}
	if c.ContextStores, err = root.Strings("context_stores"); err != nil {
		return nil, err
	}
	for _, name := range c.ContextStores {
		if err := c.store(root, "context_stores", name); err != nil {
			return nil, err
		}
	}
	if c.MainStores, err = root.Strings("main_stores"); err != nil {
		return nil, err
	}
	for _, name := range c.MainStores {
		if err := c.store(root, "main_stores", name); err != nil {
			return nil, err
		}
	}
	if (len(c.TenantMain) > 0 || len(c.MainStores) > 0) && c.Events != "" && c.Events != c.State {
		// The positions of the event store are its main store's: each main
		// store keeps the events of its tenants.
		return nil, errAt(root.Get("events").Line, "events: tenants with main stores of their own keep their events there: events is the main store (%s) or none", c.State)
	}
	c.CallsRetention, c.UsageWindow = 90*24*time.Hour, 30*24*time.Hour
	if t := root.Get("telemetry"); t != nil {
		if err := t.Only("logs", "metrics", "traces", "calls", "usage"); err != nil {
			return nil, err
		}
		onOff := func(key, sub string, d *time.Duration) (bool, error) {
			n := t.Get(key)
			switch {
			case n == nil:
				return false, nil
			case n.Kind == Scalar && n.Value == "off":
				return true, nil
			case n.Kind != Map:
				return false, errAt(n.Line, "telemetry.%s: off, or {%s: 30d}", key, sub)
			}
			if err := n.Only(sub); err != nil {
				return false, err
			}
			raw, err := n.String(sub, "")
			if err != nil {
				return false, err
			}
			v := *d
			if raw != "" {
				if days, ok := strings.CutSuffix(raw, "d"); ok {
					n, perr := strconv.Atoi(days)
					v, err = time.Duration(n)*24*time.Hour, perr
				} else {
					v, err = time.ParseDuration(raw)
				}
			}
			if err != nil || v <= 0 {
				return false, errAt(n.Line, "telemetry.%s.%s: a duration over 0 (90d, 12h)", key, sub)
			}
			*d = v
			return false, nil
		}
		if c.CallsOff, err = onOff("calls", "retention", &c.CallsRetention); err != nil {
			return nil, err
		}
		if c.UsageOff, err = onOff("usage", "window", &c.UsageWindow); err != nil {
			return nil, err
		}
		c.UsageSet = t.Get("usage") != nil
		if l := t.Get("logs"); l != nil {
			if err := l.Only("format", "level"); err != nil {
				return nil, err
			}
			if c.Logs.Format, err = l.String("format", ""); err != nil {
				return nil, err
			}
			if c.Logs.Level, err = l.String("level", ""); err != nil {
				return nil, err
			}
		}
		c.Metrics, c.Traces = t.Get("metrics"), t.Get("traces")
	}
	if n := root.Get("gateway"); n != nil {
		if err := n.Only("api"); err != nil {
			return nil, err
		}
		if c.Gateway, err = n.String("api", ""); err != nil {
			return nil, err
		}
		if u, err := url.Parse(c.Gateway); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			return nil, errAt(n.Line, "gateway.api %q: the api role's address, http://engine-api:8080", c.Gateway)
		}
	}
	if n := root.Get("egress"); n != nil {
		if err := n.Only("mode", "kinds", "threshold", "recognizer"); err != nil {
			return nil, err
		}
		eg := &Egress{}
		if eg.Mode, err = n.String("mode", "mask"); err != nil {
			return nil, err
		}
		if eg.Mode != "mask" && eg.Mode != "block" && eg.Mode != "allow" {
			return nil, errAt(n.Line, "egress.mode %q: mask, block or allow", eg.Mode)
		}
		if eg.Kinds, err = n.Strings("kinds"); err != nil {
			return nil, err
		}
		th, err := n.String("threshold", "0.35")
		if err != nil {
			return nil, err
		}
		if eg.Threshold, err = strconv.ParseFloat(th, 64); err != nil || eg.Threshold < 0 || eg.Threshold > 1 {
			return nil, errAt(n.Line, "egress.threshold %q: a score from 0 to 1", th)
		}
		eg.Recognizer = n.Get("recognizer")
		c.Egress = eg
	}
	if n := root.Get("framework"); n != nil {
		if err := n.Only("flags"); err != nil {
			return nil, err
		}
		if f := n.Get("flags"); f != nil {
			if f.Kind != Map {
				return nil, errAt(f.Line, "framework.flags: expected a map of flags, {port.loadRows: true}")
			}
			c.Flags = map[string]bool{}
			for _, name := range f.Keys {
				on, err := f.Bool(name, false)
				if err != nil {
					return nil, err
				}
				c.Flags[name] = on
			}
		}
	}
	if n := root.Get("fanout"); n != nil {
		if err := n.Only("rate"); err != nil {
			return nil, err
		}
		rate, err := n.Int("rate", 0)
		if err != nil || rate < 0 {
			return nil, errAt(n.Line, "fanout.rate: the rows a second a tenant's fan-outs run at, a number over 0")
		}
		c.FanoutRate = float64(rate)
	}
	if n := root.Get("slo"); n != nil {
		if err := n.Only("command", "query", "availability"); err != nil {
			return nil, err
		}
		if c.SLO.Command, err = n.Duration("command", c.SLO.Command); err != nil {
			return nil, err
		}
		if c.SLO.Query, err = n.Duration("query", c.SLO.Query); err != nil {
			return nil, err
		}
		av, err := n.String("availability", "")
		if err != nil {
			return nil, err
		}
		if av != "" {
			f, err := strconv.ParseFloat(strings.TrimSuffix(av, "%"), 64)
			if err != nil || f <= 0 || f >= 100 {
				return nil, errAt(n.Get("availability").Line, "slo.availability %q: a share of the calls in percent, under 100: 99.9", av)
			}
			c.SLO.Availability = f
		}
	}
	if l := root.Get("limits"); l != nil {
		if err := l.Only("retries", "consistency_wait", "idempotency_ttl", "analytics_page", "analytics_stream", "call_timeout"); err != nil {
			return nil, err
		}
		if c.Limits.Retries, err = l.Int("retries", 0); err != nil {
			return nil, err
		}
		if c.Limits.ConsistencyWait, err = l.Duration("consistency_wait", 0); err != nil {
			return nil, err
		}
		if c.Limits.IdempotencyTTL, err = l.Duration("idempotency_ttl", 0); err != nil {
			return nil, err
		}
		if c.Limits.AnalyticsPage, err = l.Duration("analytics_page", 0); err != nil {
			return nil, err
		}
		if c.Limits.AnalyticsStream, err = l.Duration("analytics_stream", 0); err != nil {
			return nil, err
		}
		if c.Limits.CallTimeout, err = l.Duration("call_timeout", 0); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// retry reads integrations.retry: { initial, multiplier, max_interval,
// max_elapsed }.
func (c *Config) retry(r *Node) error {
	if r.Kind != Map {
		return errAt(r.Line, "integrations.retry: expected a map: initial, multiplier, max_interval, max_elapsed")
	}
	if err := r.Only("initial", "multiplier", "max_interval", "max_elapsed"); err != nil {
		return err
	}
	var err error
	rt := &c.RequestRetry
	for _, d := range []struct {
		key string
		to  *time.Duration
	}{{"initial", &rt.Initial}, {"max_interval", &rt.MaxInterval}, {"max_elapsed", &rt.MaxElapsed}} {
		if *d.to, err = r.Duration(d.key, 0); err != nil {
			return err
		}
		if *d.to < 0 {
			return errAt(r.Get(d.key).Line, "integrations.retry.%s: expected a positive duration", d.key)
		}
	}
	if m := r.Get("multiplier"); m != nil {
		if rt.Multiplier, err = strconv.ParseFloat(m.Value, 64); err != nil || rt.Multiplier < 1 {
			return errAt(m.Line, "integrations.retry.multiplier: expected a number of at least 1")
		}
	}
	return nil
}

// store checks a store reference.
func (c *Config) store(n *Node, key, name string) error {
	if _, ok := c.Stores[name]; !ok {
		line := 0
		if v := n.Get(key); v != nil {
			line = v.Line
		}
		return errAt(line, "%s: no store %q in stores", key, name)
	}
	return nil
}

func needType(n *Node, what string) error {
	if n.Kind != Map {
		return errAt(n.Line, "%s: expected a map with type", what)
	}
	if t, _ := n.String("type", ""); t == "" {
		return errAt(n.Line, "%s: no type", what)
	}
	return nil
}

// items reads a section that is a list of components (or one component).
func items(root *Node, key string, def []*Node) ([]*Node, error) {
	n := root.Get(key)
	switch {
	case n == nil:
		return def, nil
	case n.Kind == Map:
		return []*Node{n}, needType(n, key)
	case n.Kind != List:
		return nil, errAt(n.Line, "%s: expected a list of components", key)
	}
	for i, x := range n.Values {
		if err := needType(x, key+"["+strconv.Itoa(i)+"]"); err != nil {
			return nil, err
		}
	}
	return n.Values, nil
}

// Type returns the component type.
func Type(n *Node) string {
	t, _ := n.String("type", "")
	return t
}

// Line returns the line number of the node at the key path; 0 — no such node.
func (c *Config) Line(keys ...string) int {
	n := c.Root
	line := 0
	for _, k := range keys {
		if n = n.Get(k); n == nil {
			return line
		}
		line = n.Line
	}
	return line
}

func (c *Config) crypto(root *Node) error {
	n := root.Get("crypto")
	if n == nil {
		return nil
	}
	if err := n.Only("kms", "cache", "forget_log"); err != nil {
		return err
	}
	if k := n.Get("kms"); k != nil {
		if err := needType(k, "crypto.kms"); err != nil {
			return err
		}
		c.Crypto.KMS = k
	}
	if cache := n.Get("cache"); cache != nil {
		if err := cache.Only("subjects", "ttl"); err != nil {
			return err
		}
		var err error
		if c.Crypto.Subjects, err = cache.Int("subjects", 0); err != nil {
			return err
		}
		if c.Crypto.TTL, err = cache.Duration("ttl", 0); err != nil {
			return err
		}
	}
	var err error
	if c.Crypto.ForgetLog, err = n.String("forget_log", ""); err != nil || c.Crypto.ForgetLog == "" {
		return err
	}
	return c.store(n, "forget_log", c.Crypto.ForgetLog)
}

// Projection returns the store of the projection name (the model's full
// name: Ordering.OrderMart) and the projections key that set it: the full
// or the short name (OrderMart); explicit == false — the default store.
func (c *Config) Projection(name string) (store, key string, explicit bool) {
	short := name[strings.LastIndex(name, ".")+1:]
	for _, k := range []string{name, short} {
		if s, ok := c.Projections[k]; ok {
			return s, k, true
		}
	}
	return c.Projections["default"], "default", false
}

// KnownProjection reports whether a projections key names a projection of
// names: by the full or the short name.
func KnownProjection(key string, names map[string]bool) bool {
	if names[key] {
		return true
	}
	for n := range names {
		if n[strings.LastIndex(n, ".")+1:] == key {
			return true
		}
	}
	return false
}

// FilesS3 is the bucket of the uploaded files and how to reach it.
type FilesS3 struct {
	Endpoint, Region, Bucket string
	// AccessKeyEnv and SecretKeyEnv name the variables of the credentials.
	AccessKeyEnv, SecretKeyEnv string
	// PathStyle addresses the bucket in the path (a store on premises).
	PathStyle bool
}

func filesS3(n *Node) (*FilesS3, error) {
	if err := n.Only("type", "endpoint", "region", "bucket", "access_key_env", "secret_key_env", "path_style"); err != nil {
		return nil, err
	}
	typ, err := n.String("type", "")
	if err != nil {
		return nil, err
	}
	if typ != "s3" {
		return nil, errAt(n.Line, "files: a directory, or a map of type s3")
	}
	f := &FilesS3{}
	for _, kv := range []struct {
		key string
		to  *string
		def string
	}{
		{"endpoint", &f.Endpoint, ""}, {"region", &f.Region, "us-east-1"}, {"bucket", &f.Bucket, ""},
		{"access_key_env", &f.AccessKeyEnv, "REASONR_S3_ACCESS_KEY"}, {"secret_key_env", &f.SecretKeyEnv, "REASONR_S3_SECRET_KEY"},
	} {
		if *kv.to, err = n.String(kv.key, kv.def); err != nil {
			return nil, err
		}
	}
	if f.Endpoint == "" || f.Bucket == "" {
		return nil, errAt(n.Line, "files: type s3 needs endpoint and bucket")
	}
	if f.PathStyle, err = n.Bool("path_style", true); err != nil {
		return nil, err
	}
	return f, nil
}

// ThemeChoice reads a choice of themes: a theme's name for every app, or
// a map app → name with default for the others.
func ThemeChoice(n *Node, where string) (map[string]string, error) {
	switch n.Kind {
	case Scalar:
		return map[string]string{"": n.Value}, nil
	case Map:
		out := map[string]string{}
		for i, app := range n.Keys {
			v := n.Values[i]
			if v.Kind != Scalar {
				return nil, errAt(v.Line, "%s.%s: a theme's name", where, app)
			}
			if app == "default" {
				app = ""
			}
			out[app] = v.Value
		}
		return out, nil
	}
	return nil, errAt(n.Line, "%s: a theme's name, or a map app → theme with default", where)
}

// Egress is the policy of what goes to external models (compiler plan
// 0054): mask (the default), block or allow; the recognized kinds; the
// findings' threshold; the recognizer of free text ({type: presidio, url}).
type Egress struct {
	Mode       string
	Kinds      []string
	Threshold  float64
	Recognizer *Node
}

// TrainingPrefix begins the name of every training tenant.
const TrainingPrefix = "training-"

// Training is the training: section (compiler plan 0059, R3).
type Training struct {
	// Reset is the time of day each training tenant is made new from its
	// demo (04:00 by default), in Zone (UTC by default).
	Reset time.Duration
	Zone  *time.Location
}

// training reads training: {reset: "04:00", zone: Europe/Berlin}.
func training(n *Node) (*Training, error) {
	if n.Kind != Map {
		return nil, errAt(n.Line, "training: expected a map {reset: \"04:00\", zone: …}")
	}
	if err := n.Only("reset", "zone"); err != nil {
		return nil, err
	}
	t := &Training{Reset: 4 * time.Hour, Zone: time.UTC}
	reset, err := n.String("reset", "04:00")
	if err != nil {
		return nil, err
	}
	at, err := time.Parse("15:04", reset)
	if err != nil {
		return nil, errAt(n.Line, "training.reset: a time of day HH:MM, not %q", reset)
	}
	t.Reset = time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute
	zone, err := n.String("zone", "")
	if err != nil {
		return nil, err
	}
	if zone != "" {
		if t.Zone, err = time.LoadLocation(zone); err != nil {
			return nil, errAt(n.Line, "training.zone: %v", err)
		}
	}
	return t, nil
}
