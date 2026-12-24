// Package stateless is the topology of the stateless engine (RFC §30–31):
// building the kernel and adapters from engine.yaml through the registry
// and running the process roles — api (incoming transports), timers (fired
// timers), dispatch (the effect stream and sending external requests).
// There may be many instances: leases in the main store share the work.
package host

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/files"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/telemetry"
	"github.com/reasonr-lang/reasonr-engine/internal/bus"
	"github.com/reasonr-lang/reasonr-engine/internal/config"
	"github.com/reasonr-lang/reasonr-engine/internal/dispatch"
	"github.com/reasonr-lang/reasonr-engine/internal/egress"
	"github.com/reasonr-lang/reasonr-engine/internal/features"
	"github.com/reasonr-lang/reasonr-engine/internal/filelink"
	"github.com/reasonr-lang/reasonr-engine/internal/hub"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/internal/pii"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/registry"
	"github.com/reasonr-lang/reasonr-engine/internal/rows"
	"github.com/reasonr-lang/reasonr-engine/internal/streams"
	"github.com/reasonr-lang/reasonr-engine/internal/testapi"
	"github.com/reasonr-lang/reasonr-engine/internal/testhold"
	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
	"github.com/reasonr-lang/reasonr-engine/internal/testwatch"
	"github.com/reasonr-lang/reasonr-engine/internal/training"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Roles are the host's process roles: api (the ingress), gateway (the
// ingress of reads, live queries and WebSockets, its writes forwarded to
// the api role, compiler plan 0049) and dispatch (the bus from the event
// store); the engine kind adds its own (Engine.Roles).
var Roles = []string{"api", "gateway", "dispatch"}

// Engine is a built engine.
type Engine struct {
	// training are the training tenants outside test mode (compiler plan
	// 0059, R3), filled with trainingKey; nil — none.
	training    *training.Tenants
	trainingKey string
	// Analytics is the store of the analytics rows (compiler plan 0047):
	// analytics in engine.yaml, or a main store in memory; nil — none.
	// With tenants placed apart it routes by tenant (ForTenant).
	Analytics kind.Analytics
	// AnalyticsStores are the stores that can keep analytics rows, by
	// name: a tenant's analytics move to one of them.
	AnalyticsStores map[string]kind.Analytics
	kind            kind.Engine // the engine kind opened on this host
	// served are the bounded contexts this process serves (nil — all): the
	// ACL consumer's name.
	served []string
	events bool // the effect streams write an event store (events:)
	// calls is the call journal beside the event store (compiler plan
	// 0051, G1), kept for callsRetention; nil — none.
	calls          callJournal
	callsRetention time.Duration
	// usageOff and usageWindow are telemetry.usage (plan 0051, G6).
	usageOff    bool
	usageWindow time.Duration
	// remote are the bounded contexts of other processes whose events come
	// from the bus (contexts.<C>.bus); busIn reads it, by busTemplate
	// (plan 0050, C2). contextMain is contexts.<C>.main.
	remote      []string
	keyring     *pii.Keyring // opens the personal values other processes' events carry (aclbus.go)
	cryptos     sync.Map     // *reasonr.Schema → *storekit.Crypto, for them
	busIn       port.Subscriber
	busTemplate string
	contextMain map[string]string
	peers       []string // the contexts of other processes this one forwards to
	// GatewayAPI is the api role's address a gateway forwards its writes to
	// (gateway.api); nil — none set.
	GatewayAPI *url.URL
	// CallTimeout bounds one attempt of a call on the stores (limits.call_timeout).
	CallTimeout time.Duration
	// projections are the stores of the projections kept apart from the
	// main store, by name: the census of files reads them.
	projections map[string]kind.ProjectionStore
	kindName    string
	host        *hostOf
	Programs    *kernel.Programs
	// Store is the main store as the kernel sees it: state:'s, or with
	// tenants placed apart the store of each tenant (MainStores).
	Store kind.UnitStore
	// state is the store of state:; mainStores every main store (state's
	// first), router routes by tenant (nil — one main store).
	state      kind.UnitStore
	mainStores []kind.MainStore
	router     *tenantMain
	contexts   *contextMain // routes by bounded context (nil — one main store for all)
	coords     map[kind.UnitStore]port.Coordinator
	Timers     kind.TimerSource // nil — the main store cannot keep timers
	Listeners  []ports.Listener
	Edge       ports.EdgeDeps
	Log        *slog.Logger
	// Files keeps uploaded files; the api role sweeps the uploads no
	// command took (compiler plan 0028).
	Files kind.FileStore
	// History is the store entity histories are read from: the event store
	// (events:), else the main store; reasonrd import archives the
	// imported history there (kind.HistoryImporter).
	History any
	// MetricsAddr is a separate /metrics address; "" — on the HTTP transport.
	MetricsAddr string
	// HealthAddr is the HTTP ingress's address: a process without the api
	// role serves its health there (/healthz, /readyz, /metrics) for the
	// probes of an orchestrator; "" — no HTTP ingress.
	HealthAddr string
	Prometheus *telemetry.Prometheus
	process    *obs.Process // nil — no metrics
	// Switches are the run-time switches of the logs and the traces; nil — none.
	Switches *obs.Switches
	// Tracer makes the spans of the calls (telemetry.traces); nil — none.
	Tracer *obs.Tracer
	otlp   *obs.OTLP
	// Requests are the transports of external requests and the send
	// settings: the effect stream of a kind sends with them (Host.Effects);
	// nil — the main store does not keep external requests.
	Requests *dispatch.Sender
	// wakers wake the request senders of the kind after a unit of work
	// with external requests (Host.OnRequests); coord is the coordinator
	// of a main store without one of its own, made once: the roles and
	// the kind ask for it from different goroutines.
	wakers    []func()
	coord     port.Coordinator
	coordOnce sync.Once
	// busWake wakes the bus after the event store appends (nil — no bus).
	busWake func()
	// Bus publishes events from the event store (the dispatch role); nil —
	// no bus.
	Bus *dispatch.Bus
	// buses are the buses of the main stores of tenants placed apart, each
	// from its own events, and their wakes.
	buses    []*dispatch.Bus
	busWakes map[kind.UnitStore]func()
	// Notifier publishes notifications to the bus without guarantees
	// (bus.notifications; it works with any roles: notifications appear
	// where commands run); nil — not published.
	Notifier *dispatch.Notifier
	// Topics are the broker topics of the bus and request transports:
	// EnsureTopics checks and creates them.
	Topics []Topic
	// Stores are the stores by name from engine.yaml.
	Stores map[string]any
	// pings are the main stores' adapters that tell whether they can be
	// reached (port.Pinger), by store name: /readyz asks them.
	pings   map[string]port.Pinger
	readyMu sync.Mutex
	readyAt time.Time
	readyOK error
	// KMS is the personal data master key (crypto.kms); nil — not set.
	KMS port.KMS
	// Features is the feature flag rollout (the features store, RFC §23.4).
	Features *features.Resolver
	// Hub is the notification hub (in test mode — with the journal of
	// ephemeral tenants).
	Hub kind.NotificationHub
	// Executor is the executor of the engine kind: the transports' calls
	// run on it (stateless: a kernel over the main store; a kind that runs
	// elsewhere: its client); nil — the process serves no API.
	Executor kind.Executor
	closers  []port.Closer
	test     *testapi.API // test mode; nil — production
}

// SetTestEngine sets the engine of the test API (/_test/*): the test engine
// of a kind that runs elsewhere instead of the kernel.
func (e *Engine) SetTestEngine(x testapi.Engine) {
	if e.test != nil {
		e.test.Engine = x
	}
}

// Kind is the engine the kind opened on this host.
func (e *Engine) Kind() kind.Engine { return e.kind }

// Host is the shared part of the engine its kind got (port.Host).
func (e *Engine) Host() kind.Host { return e.host }

// AddCloser adds a component that Close closes.
func (e *Engine) AddCloser(c port.Closer) { e.closers = append(e.closers, c) }

// Close closes the components (database connections, hub listeners).
func (e *Engine) Close() error {
	var errs []error
	for i := len(e.closers) - 1; i >= 0; i-- {
		errs = append(errs, e.closers[i].Close())
	}
	e.closers = nil
	return errors.Join(errs...)
}

func (e *Engine) closer(x any) {
	if c, ok := x.(port.Closer); ok {
		e.closers = append(e.closers, c)
	}
}

// Options are what the server sets, not engine.yaml.
type Options struct {
	Logger *slog.Logger
	// Test is test mode: Test authentication, the /_test/* API with
	// ephemeral tenants (engine/testapi); the timers role runs the timers of
	// ordinary tenants only — those of ephemeral ones fire through
	// /_test/{tenant}/clock.
	Test  bool
	Clock port.Clock
	// Models are the model interpreters by name (base, extensions): test
	// mode creates ephemeral tenants from them.
	Models map[string]reasonr.Interpreter
	// Demos gives the test program of a model by name, whose demo scenarios
	// fill the training tenants outside test mode (compiler plan 0059, R3):
	// the production program has no scenarios. nil — none.
	Demos func(model string) (*reasonr.Model, error)
	// UI holds the model interfaces for the app API; nil — none.
	UI ports.UICatalog
	// Switches are the logs' and traces' run-time switches the logger
	// follows (compiler plan 0048, §5): Build gives them the main store;
	// nil — none.
	Switches *obs.Switches
}

// Build builds the engine from the configuration for the tenant programs.
func Build(cfg *config.Config, programs *kernel.Programs, opts Options) (*Engine, error) {
	log := opts.Logger
	if log == nil {
		log = telemetry.Discard()
	}
	e := &Engine{Programs: programs, Log: log}
	var test, demo *testapi.API
	if opts.Test {
		test = &testapi.API{Programs: programs, Models: opts.Models, Clock: testapi.NewClock(), Demo: cfg.Demo}
		// Another process's test tenants on the same stores run with this
		// process's base model (shared test tenants, compiler plan 0046):
		// two releases serving one database run each other's units.
		if base := opts.Models["base"]; base != nil && programs.Adopt == nil {
			programs.Adopt = func(t port.Tenant) reasonr.Interpreter {
				if strings.HasPrefix(string(t), testapi.TenantPrefix) {
					return base
				}
				return nil
			}
		}
		e.test = test
		if opts.Clock == nil {
			opts.Clock = test.Clock
		}
	} else if len(cfg.Demo) > 0 || cfg.Training != nil {
		// A production server with demo tenants: the scenario clock and
		// issuing numbers for reasonrd demo load (RFC §27.5); the training
		// tenants are filled the same way (compiler plan 0059, R3).
		demo = &testapi.API{Programs: programs, Clock: testapi.NewClock(), Demo: cfg.Demo}
	}
	if cfg.Training != nil && !opts.Test {
		if err := e.buildTraining(cfg, programs, opts, demo); err != nil {
			return nil, err
		}
	}
	var metrics port.Metrics = ports.Nop{}
	if cfg.Metrics != nil {
		switch t := config.Type(cfg.Metrics); t {
		case "prometheus":
			if err := cfg.Metrics.Only("type", "listen", "tenants"); err != nil {
				return nil, err
			}
			e.Prometheus = telemetry.NewPrometheus()
			e.MetricsAddr, _ = cfg.Metrics.String("listen", "")
			metrics = e.Prometheus
			if tenants, err := cfg.Metrics.Bool("tenants", false); err != nil {
				return nil, err
			} else if tenants {
				metrics = obs.WithTenants(metrics) // D5: opt-in per environment
			}
			e.process = obs.NewProcess(metrics, e.ready)
			e.Prometheus.OnScrape(e.process.Collect)
		default:
			return nil, fmt.Errorf("metrics %q are not in the build (prometheus); OTLP is the adapters/otel module", t)
		}
	}
	deps := registry.Deps{Catalog: programs, Logger: log, Metrics: metrics, Delivery: cfg.Delivery, Test: opts.Test, Demo: cfg.Demo, TenantThemes: cfg.TenantThemes, Issuers: issuers(cfg),
		Workers: cfg.RequestWorkers, UI: opts.UI, Ready: e.ready}
	switch {
	case test != nil:
		deps.Training = func(ctx context.Context, home port.Tenant, _, scenario string) (port.Tenant, error) {
			return test.TrainingOf(ctx, home, scenario)
		}
	case e.training != nil:
		deps.Training, deps.TrainingTenants = e.training.Ensure, true
	}
	switch {
	case cfg.Crypto.KMS != nil:
		var err error
		if deps.KMS, err = BuildKMS(cfg.Crypto.KMS, deps); err != nil {
			return nil, err
		}
	case opts.Test:
		deps.KMS = pii.NewMemoryKMS()
	}
	e.KMS = deps.KMS
	if g, err := BuildEgress(cfg.Egress, deps, opts.Test); err != nil {
		return nil, err
	} else {
		deps.Egress = g
	}
	if signer, err := BuildSigner(cfg.IntegrationsAuth, opts.Test); err != nil {
		return nil, err
	} else if signer != nil {
		deps.Signer = signer
		// The links to files are signed with a key of the signing key: the
		// processes of a deployment share it.
		secret, err := signer.Key.Bytes()
		if err != nil {
			return nil, err
		}
		deps.FileLinks = filelink.New(secret)
	}
	if deps.FileLinks == nil {
		deps.FileLinks = filelink.Random() // without integrations.auth: links of this process only
	}
	if e.MetricsAddr == "" {
		deps.MetricsHandler = e.Prometheus.Handler()
	}
	if test != nil {
		deps.Fakes = test.Fakes(log)
	}
	stores := map[string]any{}
	for name, n := range cfg.Stores {
		f, err := registry.Store(config.Type(n))
		if err != nil {
			return nil, fmt.Errorf("stores.%s: %w", name, err)
		}
		raw, err := f(n, deps)
		if err != nil {
			_ = e.Close()
			return nil, fmt.Errorf("stores.%s: %w", name, err)
		}
		if p, ok := raw.(port.Pinger); ok && isMainName(cfg, name) {
			if e.pings == nil {
				e.pings = map[string]port.Pinger{}
			}
			e.pings[name] = p
		}
		// A row store of another repository is seen as model values (plan 0021).
		stores[name] = rows.Wrap(raw, programs, rows.Options{KMS: deps.KMS, Keys: pii.Options{Subjects: cfg.Crypto.Subjects, SubjectTTL: cfg.Crypto.TTL}})
		e.closer(stores[name])
	}
	e.Stores = stores
	main, ok := stores[cfg.State].(kind.UnitStore)
	if !ok {
		return nil, fmt.Errorf("state: store %q cannot be the main store (no UnitStore)", cfg.State)
	}
	e.Store, e.state = main, main
	e.mainStores = []kind.MainStore{{Name: cfg.State, Store: main}}
	isMain := map[string]bool{cfg.State: true}
	if len(cfg.TenantMain) > 0 || len(cfg.MainStores) > 0 {
		// Tenants placed apart (compiler plan 0047, A8): their own main
		// stores, a call routed by its tenant.
		byName := map[string]kind.UnitStore{cfg.State: main}
		for _, name := range mainStoreNames(cfg) {
			st, ok := stores[name].(kind.UnitStore)
			if !ok {
				_ = e.Close()
				return nil, fmt.Errorf("tenants: store %q cannot be a main store (no UnitStore)", name)
			}
			byName[name], isMain[name] = st, true
			e.mainStores = append(e.mainStores, kind.MainStore{Name: name, Store: st})
		}
		e.router = newTenantMain(cfg.State, byName, cfg.TenantMain, log)
		e.closer(e.router)
		e.Store = e.router
	}
	if len(cfg.ContextMain) > 0 || len(cfg.ContextStores) > 0 {
		// Bounded contexts with main stores of their own (compiler plan
		// 0050): a call routed by its type's context, each store with its
		// own effect stream, timers and keys; context_stores are those a
		// context moves to.
		named := map[string]kind.UnitStore{}
		var own []string
		for cx, name := range cfg.ContextMain {
			if name != cfg.State {
				own = append(own, cx)
			}
		}
		slices.Sort(own)
		add := func(what, name string) error {
			if _, ok := named[name]; ok || name == cfg.State {
				return nil
			}
			st, ok := stores[name].(kind.UnitStore)
			if !ok {
				return fmt.Errorf("%s: store %q cannot be a main store (no UnitStore)", what, name)
			}
			named[name] = st
			if !isMain[name] {
				isMain[name] = true
				e.mainStores = append(e.mainStores, kind.MainStore{Name: name, Store: st})
			}
			return nil
		}
		for _, cx := range own {
			if err := add("contexts."+cx+".main", cfg.ContextMain[cx]); err != nil {
				_ = e.Close()
				return nil, err
			}
			if err := ownStoreContext(programs, cx); err != nil {
				_ = e.Close()
				return nil, err
			}
		}
		for _, name := range cfg.ContextStores {
			if err := add("context_stores", name); err != nil {
				_ = e.Close()
				return nil, err
			}
		}
		if len(named) > 0 {
			e.contexts = newContextMain(e.Store, cfg.State, named, cfg.ContextMain, programs, log)
			e.closer(e.contexts)
			e.Store = e.contexts
			logSplitReactions(log, programs, cfg.ContextMain)
		}
	}
	if len(cfg.ContextsOff) > 0 {
		// contexts as a map: every context but those of serve: false.
		cfg.Contexts = servedContexts(programs, cfg.ContextMain, cfg.ContextsOff)
	}
	e.served, e.events = cfg.Contexts, cfg.Events != ""
	// Test mode records no usage unless telemetry.usage asks for it: the
	// bits cost a model's tests time and say nothing of production.
	e.usageOff, e.usageWindow = cfg.UsageOff || opts.Test && !cfg.UsageSet, cfg.UsageWindow
	if j, ok := stores[cfg.Events].(callJournal); ok && cfg.Events != "" && !cfg.CallsOff {
		e.calls, e.callsRetention = j, cfg.CallsRetention
	}
	e.remote, e.contextMain = cfg.ContextsBus, cfg.ContextMain
	for cx, at := range cfg.ContextPeers {
		u, _ := url.Parse(at) // checked by the configuration
		if e.Edge.Peers == nil {
			e.Edge.Peers = map[string]*url.URL{}
		}
		e.Edge.Peers[cx] = u
		e.peers = append(e.peers, cx)
	}
	for i := range e.mainStores {
		e.mainStores[i].Coordinator = e.coordinatorOf(e.mainStores[i].Store)
	}
	if sw := opts.Switches; sw != nil {
		// The switches live in the environment's main store: a restart keeps them.
		if ts, ok := rows.As[port.TelemetryStore](stores[cfg.State]); ok {
			sw.Store, sw.Log = ts, log
			if err := sw.Load(context.Background()); err != nil {
				log.Warn("telemetry switches not read", "error", err)
			}
		}
		e.Switches = sw
	}
	if err := e.buildTracer(cfg, log); err != nil {
		_ = e.Close()
		return nil, err
	}
	var keyring *pii.Keyring
	if sh, ok := main.(pii.Shared); ok { // RFC §31.2: one set of keys for every store
		ring := sh.Keyring()
		if e.router != nil && deps.KMS != nil {
			// Each main store keeps its tenants' keys; the effect stream's
			// stores read a tenant's from its store.
			ring = pii.NewKeyring(deps.KMS, e.router.keys(), pii.Options{Subjects: cfg.Crypto.Subjects, SubjectTTL: cfg.Crypto.TTL})
		}
		for name, st := range stores {
			if o, ok := st.(pii.Shared); ok && !isMain[name] {
				o.UseKeyring(ring)
			}
		}
		keyring = ring
	}
	e.keyring = keyring
	e.Timers, _ = e.Store.(kind.TimerSource)
	deps.State = main
	switch {
	case cfg.FilesS3 != nil:
		f := cfg.FilesS3
		ak, sk := os.Getenv(f.AccessKeyEnv), os.Getenv(f.SecretKeyEnv)
		if ak == "" || sk == "" {
			return nil, fmt.Errorf("files: the S3 credentials are not in %s and %s", f.AccessKeyEnv, f.SecretKeyEnv)
		}
		st := &files.S3{Endpoint: f.Endpoint, Region: f.Region, Bucket: f.Bucket, AccessKey: ak, SecretKey: sk, PathStyle: f.PathStyle}
		// The engine makes its bucket: a deployment places the store only.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := st.MakeBucket(ctx)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("files: the bucket %s: %w", f.Bucket, err)
		}
		deps.Files = st
	case cfg.Files != "":
		deps.Files = &files.Dir{Root: cfg.Files}
	default:
		deps.Files = files.NewMemory()
	}
	if keyring != nil {
		// The files of sensitive fields sealed with their subject's key (plan 0049).
		deps.Files = files.Sealing{FileStore: deps.Files, Ring: keyring}
	}
	if opts.Test {
		deps.Files = files.Test{FileStore: deps.Files} // the tests' files pass without content
	}
	e.Files = deps.Files
	switch {
	case cfg.Gateway != "":
		e.GatewayAPI, _ = url.Parse(cfg.Gateway) // checked by the configuration
	case os.Getenv("REASONR_GATEWAY_API") != "":
		// The deployment's: every process reads one engine.yaml.
		if u, err := url.Parse(os.Getenv("REASONR_GATEWAY_API")); err == nil && u.Host != "" {
			e.GatewayAPI = u
		}
	}
	async, byStore, err := placeProjections(cfg, programs, stores)
	if err != nil {
		return nil, err
	}
	e.projections = async
	for name := range async {
		// A context's own store keeps its projections in its units of work:
		// an asynchronous one's applied positions would mix two streams.
		if cx, _, ok := strings.Cut(name, "."); ok && cfg.ContextMain[cx] != "" && cfg.ContextMain[cx] != cfg.State {
			_ = e.Close()
			return nil, fmt.Errorf("projections.%s: %s has a main store of its own (contexts.%s.main), whose projections stay in it", name, cx, cx)
		}
	}
	if err := e.buildDispatcher(cfg, programs, stores, byStore, deps, opts.Clock); err != nil {
		_ = e.Close()
		return nil, err
	}
	e.CallTimeout = cfg.Limits.CallTimeout
	hf, err := registry.Hub(config.Type(cfg.Hub))
	if err != nil {
		return nil, fmt.Errorf("notifications.hub: %w", err)
	}
	link, err := hf(cfg.Hub, deps)
	if err != nil {
		return nil, fmt.Errorf("notifications.hub: %w", err)
	}
	var nhub kind.NotificationHub = memory.NewHub(false)
	if link != nil {
		h := hub.New(link, e.Log)
		e.closer(h)
		nhub = h
	}
	hub := nhub
	changes, _ := nhub.(port.ChangeFeed) // the change feed of every instance (plans 0027, 0029)
	deps.Changes = changes
	// The kernel caches what other instances' commits change (the grants,
	// the entity cache of compiler plan 0058) only when the feed brings
	// them: a hub between the instances, or the one process of test mode.
	kernelChanges := changes
	if link == nil && !opts.Test {
		kernelChanges = nil
	}
	featureHub, _ := hub.(ports.FeatureHub)  // before the test mode wrapper
	if fh, ok := hub.(ports.ForgetHub); ok { // drop cached keys on messages of other instances
		for _, st := range stores {
			if kc, ok := rows.As[ports.KeyCache](st); ok {
				fh.OnForgotten(kc.DropKeys)
			}
		}
	}
	if test != nil {
		test.Hub = testapi.NewHub(hub)
		hub = test.Hub
		test.Timers = e.Timers
		test.Effects, _ = main.(kind.EffectSource)
		if cm, ok := e.Store.(*contextMain); ok {
			test.Effects = cm // every store's outbox (plan 0050)
		}
		for _, at := range cfg.ContextPeers {
			if !slices.Contains(test.Peers, at) {
				test.Peers = append(test.Peers, at)
			}
		}
		slices.Sort(test.Peers)
		if _, ok := e.Store.(*contextMain); ok || cfg.Contexts != nil {
			// Reactions in other units of work: across stores, or of the
			// contexts of other processes on one store (plan 0050).
			test.Settle = e.settle
		}
		test.Store = e.Store
		for _, st := range stores {
			if d, ok := st.(testapi.Dropper); ok {
				test.Stores = append(test.Stores, d)
			}
		}
		test.Holds = testhold.New()
		test.Watch = testwatch.New()
		test.Training = func(ctx context.Context, model, scenario string) (port.Tenant, error) {
			m, ok := opts.Models[model].(*reasonr.Model)
			if !ok {
				return "", fmt.Errorf("no model %q here to train in", model)
			}
			return trainingTenant(ctx, "http://"+ownAddr(e.HealthAddr), model, m, scenario)
		}
		deps.TestAPI = test.Handler()
		deps.Holds = test.Holds
		deps.Watch = test.Watch
	}
	if demo != nil {
		demo.Timers = e.Timers
		deps.TestAPI = demo.DemoHandler()
	}
	e.closer(hub)
	e.Hub = hub
	if e.Features, err = buildFeatures(cfg, programs, stores, featureHub, log); err != nil {
		return nil, err
	}
	if test != nil {
		test.Features = e.Features
	}
	chain := auth.Chain{}
	for _, n := range cfg.Auth {
		f, err := registry.Auth(config.Type(n))
		if err != nil {
			return nil, fmt.Errorf("auth: %w", err)
		}
		scheme, a, err := f(n, deps)
		if err != nil {
			return nil, fmt.Errorf("auth %s: %w", config.Type(n), err)
		}
		switch prev := chain[scheme].(type) { // jwt and oidc both take Bearer
		case nil:
			chain[scheme] = a
		case auth.Either:
			chain[scheme] = append(prev, a)
		default:
			chain[scheme] = auth.Either{prev, a}
		}
	}
	switch {
	case opts.Test:
		chain["Test"] = auth.Test{Catalog: programs}
	case len(cfg.Demo) > 0 || e.training != nil:
		// Demo tenants: test sign-in for reasonrd demo load (RFC §27.5); a
		// training tenant's for its fill alone, with this process's key.
		t := auth.Test{Catalog: programs, Tenants: cfg.Demo}
		if t.Tenants == nil {
			t.Tenants = map[string]bool{}
		}
		if e.training != nil {
			t.Keyed, t.Key = training.Is, e.trainingKey
		}
		chain["Test"] = t
	}
	for _, n := range cfg.Ingress {
		f, err := registry.Listener(config.Type(n))
		if err != nil {
			return nil, fmt.Errorf("ingress: %w", err)
		}
		l, err := f(n, deps)
		if err != nil {
			return nil, fmt.Errorf("ingress %s: %w", config.Type(n), err)
		}
		e.Listeners = append(e.Listeners, l)
		if config.Type(n) == "http" && e.HealthAddr == "" {
			e.HealthAddr, _ = n.String("listen", ":8080")
		}
	}
	onRequests := func() {
		for _, f := range e.wakers {
			f()
		}
	}
	kc := kernel.Config{
		Programs: programs, Store: e.Store, Async: async, Timers: e.Timers, Hub: hub, Clock: opts.Clock,
		Retries: cfg.Limits.Retries, ConsistencyWait: cfg.Limits.ConsistencyWait, IdempotencyTTL: cfg.Limits.IdempotencyTTL,
		AnalyticsPage: cfg.Limits.AnalyticsPage, AnalyticsStream: cfg.Limits.AnalyticsStream,
		Logger: log, Metrics: metrics, Tracer: e.Tracer, SLO: cfg.SLO, FanoutRate: cfg.FanoutRate, ContextMain: cfg.ContextMain, ContextPlace: e.contextPlace(), JournalCalls: e.calls != nil, OnRequests: onRequests, Features: e.Features, Contexts: cfg.Contexts,
		Files: deps.Files, FileLinks: deps.FileLinks, Changes: kernelChanges,
	}
	if e.Requests != nil {
		kc.External = newExternals(e.Requests.Default, e.Requests.Systems)
	}
	// analyticsIn is a store as the keeper of the analytics rows.
	analyticsIn := func(name string) (kind.Analytics, error) {
		an, isAn := stores[name].(kind.Analytics)
		if _, wrapped := stores[name].(*rows.Store); wrapped { // a row store keeps them if its store does
			_, isAn = rows.As[port.AnalyticsStore](stores[name])
		}
		if !isAn {
			return nil, fmt.Errorf("analytics: store %q cannot keep the analytics rows", name)
		}
		return an, nil
	}
	e.AnalyticsStores = map[string]kind.Analytics{}
	for name := range stores {
		if an, err := analyticsIn(name); err == nil {
			e.AnalyticsStores[name] = an
		}
	}
	switch {
	case cfg.Analytics != "":
		an, err := analyticsIn(cfg.Analytics)
		if err != nil {
			_ = e.Close()
			return nil, err
		}
		e.Analytics = an
	default:
		// A main store in memory keeps the analytics rows too (tests).
		if an, ok := main.(*memory.Store); ok {
			e.Analytics = an
		}
	}
	if e.Analytics == nil {
		// A model that searches aggregates of events does not start without
		// a store for its analytics rows: each such query would fail.
		for _, m := range opts.Models {
			if rm, ok := m.(*reasonr.Model); ok {
				if fs := rm.AggregateSearches(); len(fs) > 0 {
					_ = e.Close()
					return nil, fmt.Errorf("analytics: the model searches aggregates of events (%s), so a store must keep the analytics rows: set analytics: <store> in engine.yaml (a postgres or clickhouse store of stores:)", strings.Join(firstN(fs, 3), ", "))
				}
			}
		}
	}
	if len(cfg.TenantAnalytics) > 0 {
		// The tenants placed apart (compiler plan 0047, A8).
		ta := &tenantAnalytics{def: e.Analytics, by: map[port.Tenant]kind.Analytics{}}
		for tenant, name := range cfg.TenantAnalytics {
			an, err := analyticsIn(name)
			if err != nil {
				_ = e.Close()
				return nil, fmt.Errorf("tenants.%s.analytics: %w", tenant, err)
			}
			ta.by[port.Tenant(tenant)] = an
		}
		e.Analytics = ta
	}
	if e.Analytics != nil {
		// The entities' current fields the scopes read come from the main store.
		if u, ok := e.Analytics.(interface{ UseReader(kind.Reader) }); ok {
			u.UseReader(e.Store)
		}
		kc.Analytics = analyticsLog{store: e.Analytics, coord: e.positionCoordinator}
	}
	if h, ok := stores[cfg.Events].(kind.History); ok && cfg.Events != "" {
		if e.router != nil {
			h = e.router // the events are in each tenant's main store
		}
		if cm, ok := e.Store.(*contextMain); ok && cfg.Events == cfg.State {
			h = cm // a context's own store keeps its events (plan 0050)
		}
		kc.Events = eventLog{store: h, coord: e.positionCoordinator}
		e.History = h
	} else {
		e.History = e.Store
	}
	if e.Notifier != nil {
		kc.Notify = e.Notifier.Notify
	}
	// The engine kind (engine: in engine.yaml) opens on this host: the
	// executor (stateless: a kernel over the main store) and its roles.
	k, err := registry.Kind(cfg.Engine)
	if err != nil {
		_ = e.Close()
		return nil, err
	}
	h := &hostOf{e: e, cfg: cfg, opts: opts, metrics: metrics, kc: kc}
	eng, err := k.Open(context.Background(), h)
	if err != nil {
		_ = e.Close()
		return nil, err
	}
	e.kind, e.host, e.kindName = eng, h, cmp.Or(cfg.Engine, "stateless")
	e.closer(eng)
	e.Executor = eng.Executor()
	// The test and demo APIs run on a kernel the kind gives; a kind of its
	// own sets its test engine (Host.SetTestEngine).
	if k, ok := e.Executor.(kind.Kernel); ok {
		if test != nil {
			test.Kernel = k
		}
		if demo != nil {
			demo.Kernel = k
		}
	}
	actAs := &auth.Impersonation{Catalog: programs, Roles: cfg.Impersonation, Any: opts.Test}
	var authn ports.Authenticator = chain
	if e.training != nil {
		authn = training.Auth{Next: chain, Catalog: programs}
	}
	e.Edge = ports.EdgeDeps{Auth: auth.Counted{Authenticator: authn, Meter: obs.New(metrics, obs.Options{})}, ActAs: actAs, Logger: log, Metrics: metrics, Streams: streams.New(),
		Tracer: e.Tracer, Switches: e.Switches}
	for cx, at := range cfg.ContextPeers {
		u, _ := url.Parse(at) // checked by the configuration
		if e.Edge.Peers == nil {
			e.Edge.Peers = map[string]*url.URL{}
		}
		e.Edge.Peers[cx] = u
		if u.Scheme == "http" && !loopback(u.Hostname()) {
			log.Warn("the calls of a bounded context go to its process over plain HTTP: what they carry, sensitive values too, crosses the network unencrypted; give its process's ingress tls and the address https://, or a mesh's mTLS",
				"context", cx, "at", at)
		}
	}
	if e.Edge.PeerTLS, err = peerTLS(cfg.ContextPeerCA); err != nil {
		return nil, err
	}
	e.sweepTraining()
	return e, nil
}

// buildFeatures builds the feature flag rollout on the features store and
// the notification hub; Run reads the rules.
func buildFeatures(cfg *config.Config, programs *kernel.Programs, stores map[string]any, hub ports.FeatureHub, log *slog.Logger) (*features.Resolver, error) {
	fs, ok := rows.As[port.FeatureStore](stores[cfg.Features])
	if !ok {
		for _, t := range programs.Tenants() {
			if s, err := programs.Schema(t); err == nil && len(s.Features) > 0 {
				return nil, fmt.Errorf("features: store %q does not keep feature flags", cfg.Features)
			}
		}
	}
	return features.New(fs, hub, log), nil
}

// BuildKMS creates the KMS from the crypto.kms node; reasonrd sensitive rotate
// builds the previous master key the same way.
func BuildKMS(n *config.Node, deps registry.Deps) (port.KMS, error) {
	f, err := registry.KMS(config.Type(n))
	if err != nil {
		return nil, fmt.Errorf("crypto.kms: %w", err)
	}
	kms, err := f(n, deps)
	if err != nil {
		return nil, fmt.Errorf("crypto.kms: %w", err)
	}
	return kms, nil
}

// placeProjections returns the stores of asynchronous projections by name
// and checks the placement: a projection with a unique index cannot be
// asynchronous; the projection name must be in the model.
func placeProjections(cfg *config.Config, programs *kernel.Programs, stores map[string]any) (map[string]kind.ProjectionStore, map[string]map[string]bool, error) {
	projections := map[string]*reasonr.TypeInfo{}
	for _, t := range programs.Tenants() {
		s, err := programs.Schema(t)
		if err != nil {
			return nil, nil, err
		}
		for i := range s.Types {
			if s.Types[i].Kind == reasonr.TypeProjection {
				projections[s.Types[i].Name] = &s.Types[i]
			}
		}
	}
	known := map[string]bool{}
	for name := range projections {
		known[name] = true
	}
	for name := range cfg.Projections {
		if !config.KnownProjection(name, known) && name != "default" {
			return nil, nil, fmt.Errorf("projections.%s: no such projection in the tenant models", name)
		}
	}
	async := map[string]kind.ProjectionStore{}
	byStore := map[string]map[string]bool{}
	for name, ti := range projections {
		store, _, _ := cfg.Projection(name)
		if store == cfg.State {
			continue
		}
		ps, ok := stores[store].(kind.ProjectionStore)
		if !ok {
			return nil, nil, fmt.Errorf("projections.%s: store %q does not keep projections", name, store)
		}
		for _, in := range ti.Indexes {
			if in.Unique {
				return nil, nil, fmt.Errorf("projections.%s: a projection with unique index %s can only be synchronous (in %q)",
					name, in.Name, cfg.State)
			}
		}
		async[name] = ps
		if byStore[store] == nil {
			byStore[store] = map[string]bool{}
		}
		byStore[store][name] = true
	}
	return async, byStore, nil
}

// buildDispatcher builds the effect stream consumers (asynchronous
// projections by store, the event store, the forget journal), the external
// request sender and the bus.
func (e *Engine) buildDispatcher(cfg *config.Config, programs *kernel.Programs, stores map[string]any, byStore map[string]map[string]bool, deps registry.Deps, clock port.Clock) error {
	var events ports.EventStore
	if cfg.Events != "" {
		sink, ok := stores[cfg.Events].(ports.EventStore)
		if !ok {
			return fmt.Errorf("events: store %q cannot be the event store", cfg.Events)
		}
		events = sink
	}
	if cfg.Crypto.ForgetLog != "" {
		if _, ok := rows.As[port.ForgetLog](stores[cfg.Crypto.ForgetLog]); !ok {
			return fmt.Errorf("crypto.forget_log: store %q does not keep the forget journal", cfg.Crypto.ForgetLog)
		}
	}
	transports := map[string]ports.Transport{}
	if queue, ok := e.state.(kind.RequestQueue); ok {
		// Without integrations the sender works too: it drops the requests
		// of systems without a transport (C0004 warns about it).
		e.Requests = &dispatch.Sender{Queue: queue, Systems: map[string]ports.Transport{}, Catalog: programs, Clock: clock,
			Workers: cfg.RequestWorkers, Retry: dispatch.RetryPolicy(cfg.RequestRetry), Log: e.Log, Metrics: deps.Metrics, Tracer: e.Tracer}
		if cfg.Training != nil {
			e.Requests.Home = training.Is // a training tenant charges no card, sends no push
		}
		for name, n := range cfg.Integrations {
			f, err := registry.Integration(config.Type(n))
			if err != nil {
				return fmt.Errorf("integrations.%s: %w", name, err)
			}
			t, err := f(n, deps)
			if err != nil {
				return fmt.Errorf("integrations.%s: %w", name, err)
			}
			transports[name] = t
			if name == "default" {
				e.Requests.Default = t
			} else {
				e.Requests.Systems[name] = t
			}
		}
	} else if len(cfg.Integrations) > 0 {
		return fmt.Errorf("integrations: the main store %q does not keep external requests (port.RequestQueue)", cfg.State)
	}
	var pub, broker port.Publisher
	if cfg.Bus != nil {
		f, err := registry.Publisher(config.Type(cfg.Bus))
		if err != nil {
			return fmt.Errorf("bus: %w", err)
		}
		if pub, err = f(cfg.Bus, deps); err != nil {
			return fmt.Errorf("bus: %w", err)
		}
		e.closer(pub)
		// The adapter gets ready messages: the topic and the CloudEvents attributes.
		broker = pub
		e.busIn, _ = pub.(port.Subscriber)
		ready := &bus.Ready{Publisher: pub}
		if tb, ok := pub.(port.TopicBroker); ok {
			ready.Template = tb.TopicTemplate()
			e.busTemplate = ready.Template
		}
		pub = ready
		if cfg.BusCodec != "" && cfg.BusCodec != "json" {
			c, err := registry.Codec(cfg.BusCodec)
			if err != nil {
				return fmt.Errorf("bus.codec: %w", err)
			}
			pub = &bus.Recoder{Publisher: pub, Catalog: programs, Codec: c}
		}
		if events == nil { // C0013
			return fmt.Errorf("bus: the bus reads events from the event store: set events")
		}
		if cfg.BusNotifications {
			e.Notifier = &dispatch.Notifier{Publisher: pub, Catalog: programs, Log: e.Log, Metrics: deps.Metrics}
		}
	}
	e.Topics = topicsOf(cfg, programs, broker, transports)
	if pub == nil {
		return nil
	}
	feed, ok := rows.As[port.EventFeed](events)
	if !ok {
		return fmt.Errorf("bus: event store %q cannot give events to the bus (port.EventFeed)", cfg.Events)
	}
	e.Bus = &dispatch.Bus{Feed: feed, Publisher: pub, Coord: e.coordinator(), Log: e.Log, Metrics: deps.Metrics, Keys: ringOf(events)}
	e.busWake = e.Bus.Wake
	cm, contexts := e.Store.(*contextMain)
	if e.router != nil || contexts {
		// Each main store's own events, by its own positions and cursor.
		e.busWakes = map[kind.UnitStore]func(){e.state: e.Bus.Wake}
		for _, ms := range e.mainStores[1:] {
			feed, ok := rows.As[port.EventFeed](ms.Store)
			if !ok {
				return fmt.Errorf("bus: the main store %q cannot give events to the bus (port.EventFeed)", ms.Name)
			}
			b := &dispatch.Bus{Feed: feed, Publisher: pub, Coord: ms.Coordinator, Log: e.Log, Metrics: deps.Metrics, Keys: ringOf(ms.Store)}
			if contexts {
				b.Store = cm.index[ms.Store] // a context's own store: its positions name it
			}
			e.buses = append(e.buses, b)
			e.busWakes[ms.Store] = b.Wake
		}
	}
	return nil
}

// loopback reports whether a host is this machine's.
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// peerTLS is the verification of the https peers' certificates by their
// authorities (contexts.<C>.ca); nil — none named, the system's.
func peerTLS(cas map[string]string) (*tls.Config, error) {
	var pool *x509.CertPool
	for cx, file := range cas {
		if file == "" {
			continue
		}
		pem, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("contexts.%s.ca: %w", cx, err)
		}
		if pool == nil {
			if pool, err = x509.SystemCertPool(); err != nil {
				pool = x509.NewCertPool()
			}
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("contexts.%s.ca: %s holds no PEM certificate", cx, file)
		}
	}
	if pool == nil {
		return nil, nil
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}

// ringOf returns the keys a store encrypts with; nil — it keeps none.
func ringOf(store any) *pii.Keyring {
	if sh, ok := rows.As[pii.Shared](store); ok {
		return sh.Keyring()
	}
	return nil
}

// Run runs the process roles until ctx is cancelled; the first role error
// stops the others.
func (e *Engine) Run(ctx context.Context, roles []string) error {
	known := e.Roles()
	for _, r := range roles {
		if !slices.Contains(known, r) {
			return fmt.Errorf("unknown role %q (%s)", r, strings.Join(known, ", "))
		}
	}
	if e.Features != nil {
		if err := e.Features.Load(ctx); err != nil {
			return fmt.Errorf("features: %w", err)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, len(e.Listeners)+5)
	run := 0
	start := func(name string, f func(context.Context) error) {
		run++
		go func() {
			err := f(ctx)
			if err != nil {
				err = fmt.Errorf("%s: %w", name, err)
			}
			errs <- err
		}()
	}
	if slices.Contains(roles, "api") {
		x := e.Executor
		if x == nil && len(e.Listeners) > 0 {
			return fmt.Errorf("the api role: the engine kind %q gives no executor", e.kindName)
		}
		if x != nil {
			x = unavailableRetry{Executor: x, Timeout: e.CallTimeout}
		}
		for _, l := range e.Listeners {
			start("api", func(ctx context.Context) error { return l.Serve(ctx, x, e.Edge) })
		}
		if e.Files != nil {
			start("files", e.sweepFiles)
		}
	} else if slices.Contains(roles, "gateway") {
		if e.GatewayAPI == nil {
			return errors.New("the gateway role: set gateway.api (or REASONR_GATEWAY_API) — the address of the api role its writes go to")
		}
		x := e.Executor
		if x == nil {
			return fmt.Errorf("the gateway role: the engine kind %q gives no executor", e.kindName)
		}
		edge := e.Edge
		edge.Forward = e.GatewayAPI
		for _, l := range e.Listeners {
			start("gateway", func(ctx context.Context) error {
				return l.Serve(ctx, unavailableRetry{Executor: x, Timeout: e.CallTimeout}, edge)
			})
		}
	} else if e.HealthAddr != "" {
		start("health", e.serveHealth)
	}
	// The metrics' own address serves every process, whatever its roles:
	// the monitoring scrapes the dispatch's and the timers' too (compiler plan 0048).
	if e.MetricsAddr != "" && e.Prometheus != nil {
		start("metrics", e.serveMetrics)
	}
	if e.kind != nil {
		for _, kr := range e.kind.Roles() {
			if kr.Name == "" || slices.Contains(roles, kr.Name) {
				start(cmp.Or(kr.Name, "engine"), kr.Run)
			}
		}
	}
	if slices.Contains(roles, "dispatch") && e.calls != nil {
		start("calls", e.sweepCalls)
	}
	if e.usageStore() != nil && (slices.Contains(roles, "api") || slices.Contains(roles, "dispatch") || slices.Contains(roles, "timers")) {
		start("usage", e.flushUsage)
	}
	if slices.Contains(roles, "dispatch") && e.Bus != nil {
		start("bus", e.Bus.Run)
		for _, b := range e.buses {
			start("bus", b.Run)
		}
		if len(e.remote) > 0 {
			// The ACL reactions to the events of contexts of other
			// processes, from the bus (compiler plan 0050, C2).
			k, ok := e.Executor.(kind.Kernel)
			switch {
			case e.busIn == nil:
				return fmt.Errorf("contexts: the events of %s come from the bus, which this bus cannot read", strings.Join(e.remote, ", "))
			case !ok:
				return fmt.Errorf("contexts: the engine kind %q runs no ACL reactions from the bus", e.kindName)
			}
			start("acl-bus", func(ctx context.Context) error { return e.receiveACL(ctx, k) })
		}
	}
	if e.Notifier != nil {
		start("notifications", e.Notifier.Run)
	}
	if e.Features != nil && e.Features.Store != nil {
		start("features", e.Features.Run)
	}
	if e.Switches != nil && e.Switches.Store != nil {
		start("telemetry", e.Switches.Run)
	}
	if e.otlp != nil {
		start("traces", e.otlp.Run)
	}
	if e.process != nil {
		e.process.Up(roles)
	}
	e.Log.Info("engine started", "roles", roles, "tenants", len(e.Programs.Tenants()))
	var first error
	for range run {
		err := <-errs
		if err != nil && first == nil {
			first = err
			cancel()
		}
	}
	return first
}

// eventLog is the event store (events:) histories are read from: its events
// are written by the effect stream, up to the cursor of its consumer — of
// the tenant's main store's stream.
type eventLog struct {
	store kind.History
	coord func(port.Tenant, port.Position) (port.Coordinator, port.Position)
}

func (l eventLog) History(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value, size int, cursor string) ([]reasonr.HistoryEntry, string, error) {
	return l.store.History(ctx, tenant, a, t, id, size, cursor)
}

func (l eventLog) Reached(ctx context.Context, t port.Tenant, after port.Position) (bool, error) {
	coord, at := l.coord(t, after)
	pos, err := coord.Cursor(ctx, dispatch.EventsConsumer)
	return pos >= at, err
}

// analyticsLog is the analytics store a kernel reads, its rows reached by
// the analytics consumer's cursor (compiler plan 0047).
type analyticsLog struct {
	store kind.Analytics
	coord func(port.Tenant, port.Position) (port.Coordinator, port.Position)
}

func (l analyticsLog) Aggregate(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, s *reasonr.AggSpec) (reasonr.AggRows, error) {
	return l.store.Aggregate(ctx, tenant, a, s)
}

func (l analyticsLog) AggregateStream(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, s *reasonr.AggSpec, fn func(ga *reasonr.Arena, group reasonr.Value) error) error {
	return l.store.AggregateStream(ctx, tenant, a, s, fn)
}

func (l analyticsLog) Reached(ctx context.Context, t port.Tenant, after port.Position) (bool, error) {
	coord, at := l.coord(t, after)
	pos, err := coord.Cursor(ctx, kind.AnalyticsConsumer)
	return pos >= at, err
}

// coordinator is the coordinator of the main store's effect stream and the
// bus: the store's own, or one in memory for a store of one process.
func (e *Engine) coordinator() port.Coordinator {
	if coord, ok := rows.As[port.Coordinator](e.state); ok {
		return coord
	}
	e.coordOnce.Do(func() { e.coord = memory.NewCoordinator() })
	return e.coord
}

// coordinatorOf is a main store's coordinator: state:'s, or a tenant's own
// store's (one in memory for a store of one process).
func (e *Engine) coordinatorOf(st kind.UnitStore) port.Coordinator {
	if st == e.state {
		return e.coordinator()
	}
	if coord, ok := rows.As[port.Coordinator](st); ok {
		return coord
	}
	if e.coords == nil {
		e.coords = map[kind.UnitStore]port.Coordinator{}
	}
	if e.coords[st] == nil {
		e.coords[st] = memory.NewCoordinator()
	}
	return e.coords[st]
}

// positionCoordinator is the coordinator of the stream a position is of:
// a bounded context's own store's by its number (compiler plan 0050),
// else the tenant's main store's; and the stream's own position.
func (e *Engine) positionCoordinator(t port.Tenant, after port.Position) (port.Coordinator, port.Position) {
	if cm, ok := e.Store.(*contextMain); ok {
		if i, raw := kind.SplitPosition(after); i > 0 {
			st := cm.storeAt(i)
			for _, ms := range e.mainStores {
				if ms.Store == st {
					return ms.Coordinator, raw
				}
			}
		}
	}
	return e.tenantCoordinator(t), after
}

// tenantCoordinator is the coordinator of a tenant's main store's stream:
// its cursors tell what its consumers wrote.
func (e *Engine) tenantCoordinator(t port.Tenant) port.Coordinator {
	if e.router == nil {
		return e.coordinator()
	}
	for _, ms := range e.mainStores {
		if ms.Store == e.router.For(t) {
			return ms.Coordinator
		}
	}
	return e.coordinator()
}

// MainStores are the main stores (state:'s first) with their coordinators.
func (e *Engine) MainStores() []kind.MainStore { return e.mainStores }

// Router places tenants in main stores; nil — one main store.
func (e *Engine) Router() interface {
	Place(port.Tenant) string
	For(port.Tenant) kind.UnitStore
} {
	if e.router == nil {
		return nil
	}
	return e.router
}

// mainStoreNames are the main stores of tenants placed apart: those
// tenants.<t>.main and main_stores name, but state:.
func mainStoreNames(cfg *config.Config) []string {
	var out []string
	for _, v := range cfg.TenantMain {
		if !slices.Contains(out, v) && v != cfg.State {
			out = append(out, v)
		}
	}
	for _, v := range cfg.MainStores {
		if !slices.Contains(out, v) && v != cfg.State {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

// Roles are the roles of this process: the host's and the kind's.
func (e *Engine) Roles() []string {
	out := slices.Clone(Roles)
	if e.kind != nil {
		for _, kr := range e.kind.Roles() {
			if kr.Name != "" && !slices.Contains(out, kr.Name) {
				out = append(out, kr.Name)
			}
		}
	}
	return out
}

// sweepFiles deletes, every hour, the uploads no command took within a
// day of the upload (compiler plan 0028), and the files no row has
// referenced for a day: a census counts the rows' references every
// CensusEvery (plan 0049).
func (e *Engine) sweepFiles(ctx context.Context) error {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	var counted time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if time.Since(counted) >= CensusEvery {
				counted = time.Now()
				switch n, err := e.censusFiles(ctx); {
				case err != nil:
					e.Log.Warn("files: counting the files the rows reference", "err", err)
				case n > 0:
					e.Log.Info("files: released the files no row references", "files", n)
				}
			}
			n, err := e.Files.Sweep(ctx, time.Now().Add(-FileKeep))
			switch {
			case err != nil:
				e.Log.Warn("files: sweeping the uploads no command took", "err", err)
			case n > 0:
				e.Log.Info("files: swept the uploads no command took", "files", n)
			}
		}
	}
}

// callJournal is an event store that keeps the call journal.
type callJournal interface {
	kind.CallJournal
	DropCalls(ctx context.Context, before time.Time) (int64, error)
}

// CallJournal is the call journal (compiler plan 0051, G1); nil — none.
func (e *Engine) CallJournal() kind.CallJournal {
	if e.calls == nil {
		return nil
	}
	return e.calls
}

// sweepCalls deletes, every hour, the journaled calls older than the
// journal's retention (telemetry.calls.retention).
func (e *Engine) sweepCalls(ctx context.Context) error {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			n, err := e.calls.DropCalls(ctx, time.Now().Add(-e.callsRetention))
			switch {
			case err != nil:
				e.Log.Warn("calls: dropping the calls past the journal's retention", "err", err)
			case n > 0:
				e.Log.Info("calls: dropped the calls past the journal's retention", "calls", n)
			}
		}
	}
}

// FileKeep is how long an upload no command took is kept, and a file no
// row references any more.
const FileKeep = 24 * time.Hour

func (e *Engine) serveMetrics(ctx context.Context) error {
	srv := &http.Server{Addr: e.MetricsAddr, Handler: e.Prometheus.Handler(), ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ready is the process's readiness: the kind's (kind.Readiness), and every
// main store reached (port.Pinger) — a main store down makes every call
// fail, so a balancer should send them elsewhere. The answer is kept a
// second: probes come often, and each asks the stores.
func (e *Engine) ready(ctx context.Context) error {
	if r, ok := e.kind.(kind.Readiness); ok {
		if err := r.Ready(ctx); err != nil {
			return err
		}
	}
	if len(e.pings) == 0 {
		return nil
	}
	e.readyMu.Lock()
	defer e.readyMu.Unlock()
	if time.Since(e.readyAt) < time.Second {
		return e.readyOK
	}
	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	e.readyOK = nil
	names := make([]string, 0, len(e.pings))
	for name := range e.pings {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := e.pings[name].Ping(pctx); err != nil {
			e.readyOK = fmt.Errorf("the main store %s cannot be reached: %w", name, err)
			break
		}
	}
	e.readyAt = time.Now()
	return e.readyOK
}

// isMainName: the store keeps calls' state — the main store, a tenant's or
// a bounded context's own.
func isMainName(cfg *config.Config, name string) bool {
	if name == cfg.State || slices.Contains(mainStoreNames(cfg), name) {
		return true
	}
	for _, v := range cfg.ContextMain {
		if v == name {
			return true
		}
	}
	return false
}

// serveHealth serves, in a process without the api role, its health at the
// HTTP ingress's address: /healthz and /readyz for the probes, /metrics
// (unless the metrics have their own address). No requests are served.
func (e *Engine) serveHealth(ctx context.Context) error {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) }
	mux.HandleFunc("GET /healthz", ok)
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := e.ready(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		ok(w, r)
	})
	if e.MetricsAddr == "" && e.Prometheus != nil {
		mux.Handle("GET /metrics", e.Prometheus.Handler())
	}
	srv := &http.Server{Addr: e.HealthAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	// The address taken (the api role's process on the same host, a test's
	// engines in one process) leaves the process without probes, not
	// stopped.
	l, err := net.Listen("tcp", e.HealthAddr)
	if err != nil {
		e.Log.Warn("health: no probes", "addr", e.HealthAddr, "err", err)
		return nil
	}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// issuers are the token issuers from auth (issuer of jwt).
func issuers(cfg *config.Config) []string {
	var out []string
	for _, n := range cfg.Auth {
		if v, _ := n.String("issuer", ""); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// TraceSample is the share of calls traced by default, telemetry.traces.sample
// ("5%", 0.05; 0 — off, D8).
func TraceSample(cfg *config.Config) (float64, error) {
	if cfg.Traces == nil {
		return 0, nil
	}
	v, err := cfg.Traces.String("sample", "0")
	if err != nil {
		return 0, err
	}
	f, err := obs.ParseSample(v)
	if err != nil {
		return 0, fmt.Errorf("telemetry.traces: %w", err)
	}
	return f, nil
}

// buildTracer builds the tracer by telemetry.traces: OTLP over HTTP to a
// collector; without it, none.
func (e *Engine) buildTracer(cfg *config.Config, log *slog.Logger) error {
	n := cfg.Traces
	if n == nil {
		return nil
	}
	if err := n.Only("type", "endpoint", "endpoint_env", "sample", "service"); err != nil {
		return err
	}
	if t := config.Type(n); t != "otlp" {
		return fmt.Errorf("telemetry.traces: type %q (otlp)", t)
	}
	if _, err := TraceSample(cfg); err != nil {
		return err
	}
	endpoint, err := n.String("endpoint", "")
	if err != nil {
		return err
	}
	if env, _ := n.String("endpoint_env", ""); env != "" {
		endpoint = os.Getenv(env)
	}
	if endpoint == "" {
		return errors.New("telemetry.traces: endpoint (http://collector:4318) or endpoint_env is required")
	}
	service, _ := n.String("service", "reasonrd")
	e.otlp = &obs.OTLP{Endpoint: endpoint, Service: service, Log: log}
	e.Tracer = &obs.Tracer{Switches: e.Switches, Export: e.otlp.Export, Service: service}
	return nil
}

// ownStoreContext checks that a bounded context may have a main store of
// its own: it keeps no sensitive data, whose subjects' keys stay in the
// tenant's store for now (compiler plan 0050).
func ownStoreContext(programs *kernel.Programs, cx string) error {
	for _, t := range programs.Tenants() {
		s, err := programs.Schema(t)
		if err != nil {
			return err
		}
		for i := range s.Types {
			ti := &s.Types[i]
			if !strings.HasPrefix(ti.Name, cx+".") {
				continue
			}
			sensitive := false
			for j := range ti.Fields {
				sensitive = sensitive || ti.Fields[j].Personal != nil
			}
			for j := range ti.Methods {
				for k := range ti.Methods[j].Params {
					sensitive = sensitive || ti.Methods[j].Params[k].Personal != nil
				}
			}
			if sensitive {
				return fmt.Errorf("contexts.%s.main: %s keeps sensitive data, whose keys stay in the tenant's main store: a context with a store of its own keeps none yet", cx, ti.Name)
			}
		}
	}
	return nil
}

// servedContexts are the models' bounded contexts but those off.
func servedContexts(programs *kernel.Programs, named map[string]string, off []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(c string) {
		if c != "" && !seen[c] && !slices.Contains(off, c) {
			seen[c] = true
			out = append(out, c)
		}
	}
	for _, t := range programs.Tenants() {
		s, err := programs.Schema(t)
		if err != nil {
			continue
		}
		for i := range s.Types {
			if cx, _, ok := strings.Cut(s.Types[i].Name, "."); ok {
				add(cx)
			}
		}
	}
	for c := range named {
		add(c)
	}
	slices.Sort(out)
	if out == nil {
		out = []string{}
	}
	return out
}

// settle waits until the ACL consumer of every main store's effect stream
// has delivered every unit (bounded contexts with stores of their own,
// compiler plan 0050): a test's next step sees the reactions that crossed
// between stores. moved — some were waited for.
func (e *Engine) settle(ctx context.Context) (moved bool, err error) {
	// The ACL reactions, and what their units write in another store's
	// stream: its events and analytics rows.
	names := []string{(&dispatch.ACL{Contexts: e.served}).Name()}
	// And the other processes' on a store they share: each serves the
	// contexts that name its address.
	byAt := map[string][]string{}
	for _, cx := range e.peers {
		at := e.Edge.Peers[cx].String()
		byAt[at] = append(byAt[at], cx)
	}
	for _, cs := range byAt {
		slices.Sort(cs)
		names = append(names, (&dispatch.ACL{Contexts: cs}).Name())
	}
	if e.events {
		names = append(names, dispatch.EventsConsumer)
	}
	if e.Analytics != nil {
		names = append(names, kind.AnalyticsConsumer)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		pending := false
		for _, ms := range e.mainStores {
			src, ok := ms.Store.(kind.EffectSource)
			if !ok || ms.Coordinator == nil {
				continue
			}
			for _, name := range names {
				cursor, err := ms.Coordinator.Cursor(ctx, name)
				if err != nil {
					return moved, err
				}
				units, err := src.Read(ctx, cursor, 1)
				if err != nil {
					return moved, err
				}
				pending = pending || len(units) > 0
			}
		}
		if !pending {
			return moved, nil
		}
		moved = true
		if time.Now().After(deadline) {
			return moved, errors.New("the ACL reactions across the stores are not delivered within 10s")
		}
		select {
		case <-ctx.Done():
			return moved, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// logSplitReactions logs the ACL reactions that a bounded context's own
// store makes asynchronous (compiler plan 0050): they ran in the unit of
// work of the event and now run in their own, delivered from the effect
// stream — the model must withstand the moment between.
func logSplitReactions(log *slog.Logger, programs *kernel.Programs, stores map[string]string) {
	seen := map[string]bool{}
	for _, t := range programs.Tenants() {
		s, err := programs.Schema(t)
		if err != nil {
			continue
		}
		for i := range s.Types {
			ti := &s.Types[i]
			from, _, ok := strings.Cut(ti.Name, ".")
			if !ok {
				continue
			}
			for j := range ti.Methods {
				for _, to := range ti.Methods[j].ACL {
					key := ti.Name + "." + ti.Methods[j].Name + "→" + to
					if stores[from] != stores[to] && !seen[key] {
						seen[key] = true
						log.Info("an ACL reaction runs in its own unit of work: the contexts' main stores differ",
							"event", ti.Name+"."+ti.Methods[j].Name, "reaction", to, "from", cmp.Or(stores[from], "state"), "to", cmp.Or(stores[to], "state"))
					}
				}
			}
		}
	}
}

// BuildEgress is the guard of what goes to external models (compiler plan
// 0054): the policy of egress, its recognizer; without egress, mask — but
// in test mode, where the tests read what the agents read.
func BuildEgress(eg *config.Egress, deps registry.Deps, test bool) (*egress.Guard, error) {
	if eg == nil {
		if test {
			return nil, nil
		}
		eg = &config.Egress{Mode: egress.Mask, Threshold: 0.35}
	}
	g := &egress.Guard{Mode: eg.Mode, Kinds: eg.Kinds, Threshold: eg.Threshold, Log: deps.Logger}
	if deps.Metrics != nil {
		c := deps.Metrics.Counter("reasonr_egress_masked_total", "values masked on their way to external models, by way and kind (compiler plan 0054)", "via", "kind")
		g.Count = func(via, kind string, n int) { c.Add(float64(n), via, kind) }
	}
	if n := eg.Recognizer; n != nil {
		typ := config.Type(n)
		f, err := registry.Recognizer(typ)
		if err != nil {
			return nil, fmt.Errorf("egress.recognizer: %w", err)
		}
		if g.Recognizer, err = f(n, deps); err != nil {
			return nil, fmt.Errorf("egress.recognizer: %w", err)
		}
	}
	return g, nil
}

// buildTraining makes the training tenants outside test mode (training:
// in engine.yaml, compiler plan 0059, R3): each person's own of their
// home's model, run by the home's program, filled through this process's
// HTTP API by the demo driver with a key that never leaves it.
func (e *Engine) buildTraining(cfg *config.Config, programs *kernel.Programs, opts Options, demo *testapi.API) error {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	e.trainingKey = hex.EncodeToString(b[:])
	host, _ := os.Hostname()
	prev := programs.Adopt
	programs.Adopt = func(t port.Tenant) reasonr.Interpreter {
		if home, _, _, ok := training.Parse(t); ok {
			if in, err := programs.Interpreter(home); err == nil {
				return in
			}
			return nil
		}
		if prev != nil {
			return prev(t)
		}
		return nil
	}
	if demo != nil {
		demo.Keyed = training.Is
	}
	e.training = &training.Tenants{
		Reset:  cfg.Training.Reset,
		Zone:   cfg.Training.Zone,
		Coord:  e.coordinator,
		Holder: fmt.Sprintf("%s/%d/%s", host, os.Getpid(), e.trainingKey[:8]),
		Fill: func(ctx context.Context, home, t port.Tenant, scenario string) error {
			name := cmp.Or(cfg.Tenants[string(home)], "base")
			if opts.Demos == nil {
				return fmt.Errorf("the demos of model %s are not here to fill a training tenant", name)
			}
			m, err := opts.Demos(name)
			if err != nil {
				return fmt.Errorf("the demos of model %s: %w", name, err)
			}
			d := testrun.NewDemoDriver("http://"+ownAddr(e.HealthAddr), string(t), m.Schema())
			d.Key = e.trainingKey
			return runDemo(ctx, m, d, scenario)
		},
		Drop: e.dropTenant,
	}
	return nil
}

// sweepTraining drops the training tenants of the days before, a person's
// who did not come back too, after the reset: each process looks every
// quarter of an hour, one sweeps (its lease). It starts once the stores
// are, whose coordinator keeps the days.
func (e *Engine) sweepTraining() {
	if e.training == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	go e.training.Sweeping(ctx, SweepPeriod, func(n int, err error) {
		if err != nil {
			e.Log.Warn("the training tenants' sweep", "error", err.Error())
			return
		}
		e.Log.Info("the training tenants of the days before dropped", "tenants", n)
	})
	e.closer(closeFunc(func() error { cancel(); return nil }))
}

// SweepPeriod is how often a process looks for the training tenants of
// the days before.
var SweepPeriod = 15 * time.Minute

// closeFunc is a function as a port.Closer.
type closeFunc func() error

func (f closeFunc) Close() error { return f() }

// dropTenant drops a tenant's data from every store.
func (e *Engine) dropTenant(ctx context.Context, t port.Tenant) error {
	seen := map[any]bool{}
	drop := func(st any) error {
		d, ok := st.(testapi.Dropper)
		if !ok || seen[st] {
			return nil
		}
		seen[st] = true
		return d.DropTenant(ctx, t)
	}
	if err := drop(e.Store); err != nil {
		return err
	}
	for _, st := range e.Stores {
		if err := drop(st); err != nil {
			return err
		}
	}
	return nil
}

// trainingTenant is a tour's training tenant (compiler plan 0059, R3): an
// ephemeral one of the model model (base or an extension) the api driver
// makes on the server base, filled by the demo scenario — the one named,
// else the model's first; a model with none leaves it empty.
func trainingTenant(ctx context.Context, base, model string, m *reasonr.Model, scenario string) (port.Tenant, error) {
	d, err := testrun.NewHTTPDriver(ctx, base, model, m.Schema())
	if err != nil {
		return "", err
	}
	if err := runDemo(ctx, m, d, scenario); err != nil {
		return "", err
	}
	return port.Tenant(d.Tenant()), nil
}

// runDemo runs the demo scenario with the driver d: the one named, else
// the model's first; a model with none leaves the tenant empty.
func runDemo(ctx context.Context, m *reasonr.Model, d *testrun.HTTPDriver, scenario string) error {
	if scenario == "" {
		var demos []string
		for _, sc := range m.Scenarios() {
			if sc.Kind == reasonr.ScenarioDemo {
				demos = append(demos, sc.Name)
			}
		}
		slices.Sort(demos)
		if len(demos) > 0 {
			scenario = demos[0]
		}
	}
	if scenario != "" {
		res, err := m.RunScenario(ctx, scenario, d, reasonr.TestOptions{})
		if err != nil {
			return fmt.Errorf("the demo %q: %w", scenario, err)
		}
		if len(res.Failures) > 0 {
			f := res.Failures[0]
			return fmt.Errorf("the demo %q: %s:%d: %s", scenario, f.File, f.Line, testrun.Message(&f))
		}
	}
	return nil
}

// ownAddr is the address this process reaches its own listener at.
func ownAddr(addr string) string {
	host, p, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, p)
}

// firstN is the first n of a list, with "…" when there are more.
func firstN(xs []string, n int) []string {
	if len(xs) <= n {
		return xs
	}
	return append(slices.Clone(xs[:n]), "…")
}
