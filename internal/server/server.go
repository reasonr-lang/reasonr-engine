// Package server is the ReasonR engine server (the reasonrd command) (RFC
// §30–31): it builds the kernel and adapters from engine.yaml, loads the
// models (the base one and with extensions), brings the store schema up to
// the models and runs the process roles.
//
//	reasonrd [serve] --model <module> [--config engine.yaml] [--roles api,timers,dispatch] [--test] [--listen <address>]
//	reasonrd dev [--config engine.yaml] [--integrations <System>=<url>,…] [--ui <dir>|<url>] [--listen <address>] [<module>]
//	reasonrd test [--driver memory,api,web] [--url <address> | --config engine.yaml] [--extension <extension>|base] [<module>|<file>[:<line>] ...]
//	reasonrd check [--config engine.yaml] [--test] [--format text|json] [<module>]
//	reasonrd openapi --integrations [--extension <extension>] [<module>]
//	reasonrd migrate --model <module> [--config engine.yaml] [--run <migration>] [--tenant <tenant>]
//	reasonrd topics --model <module> [--config engine.yaml] [--test] [--format text|json]
//	reasonrd timers retry --model <module> [--config engine.yaml] [--tenant <tenant>]
//	reasonrd dispatch retry --model <module> [--config engine.yaml] [--consumer <consumer>]
//	reasonrd sensitive rotate --model <module> [--config engine.yaml] [--from <engine.yaml with the previous crypto.kms>]
//	reasonrd sensitive replay --model <module> [--config engine.yaml] --since <backup time>
//	reasonrd feature list|on|off|log [<flag>] --model <module> [--config engine.yaml] [level]
//
// The package imports no adapters with external drivers: the binary
// chooses their set — the standard reasonrd of the distribution or one
// built from a manifest with reasonr-build.
package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/telemetry"
	_ "github.com/reasonr-lang/reasonr-engine/internal/builtin"
	"github.com/reasonr-lang/reasonr-engine/internal/check"
	"github.com/reasonr-lang/reasonr-engine/internal/config"
	"github.com/reasonr-lang/reasonr-engine/internal/host"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/internal/plugins"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/registry"
	"github.com/reasonr-lang/reasonr-engine/internal/servertest"
	"github.com/reasonr-lang/reasonr-engine/port"
	"github.com/reasonr-lang/reasonr-engine/port/flags"
)

// Main is the binary's entry point: the subcommand from args, stopping on
// SIGINT and SIGTERM; it returns the exit code. The binary plugins of
// --plugin and of plugins: in the configuration load first (plan 0024):
// their kinds, adapters and commands are the binary's as linked ones are.
func Main(args []string) int {
	args, err := plugins.Args(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reasonrd: %v\n", err)
		return 1
	}
	if err := applyEnvFlags(os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "reasonrd: %v\n", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return Run(ctx, args, os.Stdout, os.Stderr)
}

// Run chooses the subcommand: its output goes to stdout (reasonrd
// topics), messages and the log to stderr; it returns the exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runWith(ctx, args, stdout, stderr, nil)
}

// The test servers start through runWith: ready gets the built engine
// before the roles start; tests build engines from loadPrograms.
func init() { servertest.Serve, servertest.LoadPrograms = runWith, loadPrograms }

func runWith(ctx context.Context, args []string, stdout, stderr io.Writer, ready func(*host.Engine)) int {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		return serve(ctx, args, stderr, ready)
	case "dev":
		return dev(ctx, args, stderr, ready)
	case "migrate":
		return migrate(ctx, args, stdout, stderr)
	case "topics":
		return topics(args, stdout, stderr)
	case "sensitive":
		return sensitiveCommand(ctx, args, stderr)
	case "pii":
		fmt.Fprintln(stderr, "reasonrd: pii is now reasonrd sensitive (rotate, replay)")
		return 2
	case "feature":
		return featureCommand(ctx, args, stdout, stderr)
	case "test":
		return testCommand(args, stdout, stderr)
	case "check":
		return checkCommand(args, stdout, stderr)
	case "openapi":
		return openapiCommand(args, stdout, stderr)
	case "api":
		return apiCommand(ctx, args, stdout, stderr)
	case "mcp":
		return mcpCommand(ctx, args, os.Stdin, stdout, stderr)
	case "demo":
		return demoCommand(ctx, args, stdout, stderr)
	case "perf":
		return perfCommand(ctx, args, stdout, stderr)
	case "test-worker":
		return workerCommand(args, stdout, stderr)
	case "export":
		// An engine kind's own export (a plugin's, --from one engine --to
		// another) moves the data between engines; without --from it is
		// the tenant's logical backup.
		if run := registry.Commands()["export"]; run != nil {
			if moves(args) {
				return run(ctx, args, stdout, stderr)
			}
			if len(args) == 0 {
				fmt.Fprintln(stderr, "reasonrd export --from <engine.yaml> --to <engine.yaml> --model <dir>: the data moved between engines (the engine kind's)")
			}
		}
		return exportCommand(ctx, args, stdout, stderr)
	case "import":
		return importCommand(ctx, args, stdout, stderr)
	case "upgrade":
		return upgradeCommand(ctx, args, stdout, stderr)
	case "verify":
		return verifyCommand(ctx, args, stdout, stderr)
	case "analytics":
		return analyticsCommand(ctx, args, stdout, stderr)
	case "tenant":
		return tenantCommand(ctx, args, stdout, stderr)
	case "context":
		return contextCommand(ctx, args, stdout, stderr)
	case "replay":
		return replayCommand(ctx, args, stdout, stderr)
	case "entity":
		return entityCommand(ctx, args, stdout, stderr)
	case "query":
		return queryCommand(ctx, args, stdout, stderr)
	case "call":
		return callCommand(ctx, args, stdout, stderr)
	case "debug":
		return debugCommand(ctx, args, os.Stdin, stdout, stderr)
	case "usage":
		return usageCommand(ctx, args, stdout, stderr)
	case "telemetry":
		return telemetryCommand(ctx, args, stdout, stderr)
	case "push":
		return pushCommand(args, stdout, stderr)
	case "flags":
		return flagsCommand(args, stdout, stderr)
	}
	if run := registry.Commands()[cmd]; run != nil {
		return run(ctx, args, stdout, stderr)
	}
	names := append([]string{"serve", "dev", "migrate", "test", "check", "openapi", "topics",
		"sensitive rotate", "sensitive replay", "feature", "api usage", "mcp", "demo", "perf", "test-worker", "export", "import", "upgrade trial", "verify", "analytics rebuild", "tenant move", "context move", "replay", "entity correct", "query", "call", "debug", "usage report", "push keys", "flags"}, commandNames()...)
	fmt.Fprintf(stderr, "reasonrd: unknown command %q (%s)\n", cmd, strings.Join(names, ", "))
	return 2
}

// moves tells an export between engines (--from) from a backup.
func moves(args []string) bool {
	for _, a := range args {
		if a == "-from" || a == "--from" || strings.HasPrefix(a, "-from=") || strings.HasPrefix(a, "--from=") {
			return true
		}
	}
	return false
}

// common holds the shared flags and the built engine.
type common struct {
	fs       *flag.FlagSet
	cfgPath  *string
	modelDir *string
	listen   *string // the http ingress address instead of the configuration's; nil — no flag
	// metricsListen is telemetry.metrics.listen instead of the
	// configuration's: several processes on one host each have their own.
	metricsListen *string
	// adjust changes the configuration after reading it (reasonrd dev); nil — none.
	adjust   func(*config.Config) error
	cfg      *config.Config
	log      *slog.Logger
	switches *obs.Switches // the logs' run-time switches the logger follows
	// models only: the configuration's checks against the deployment
	// (reasonrd telemetry rules, dashboards) are not run.
	modelsOnly bool
	models     []*modelInfo
	module     *reasonr.Module
	programs   *kernel.Programs
	engine     *host.Engine
	// snap is the snapshot of the model files the engine was built from
	// (reasonrd dev).
	snap string
	// plan prints what the schemas' change would do instead of doing it
	// (reasonrd migrate --plan).
	plan bool
	// refuseRows refuses a plan whose locks make writes wait on a table
	// of more rows (reasonrd migrate --plan --refuse-rows); nil or < 0 —
	// none refused.
	refuseRows *int64
	// stopped: migrate --stopped — no process of the previous release runs,
	// so the two-step changes (E1109) are made at once.
	stopped bool
	stdout  io.Writer
}

func newCommon(name string, stderr io.Writer) *common {
	fs := flag.NewFlagSet("reasonrd "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return &common{fs: fs,
		cfgPath:  fs.String("config", "", "the engine configuration engine.yaml (by default everything is in memory, HTTP on :8080)"),
		modelDir: fs.String("model", "", "the model module directory, a model file (reasonr build -o), or model files comma-separated: the base's and its customers' extensions', one per model the tenants name"),
	}
}

// prepare reads the configuration and models, builds the engine and brings
// the store schema up to the models. An exit code != 0 — the message is
// already printed.
func (c *common) prepare(ctx context.Context, args []string, stderr io.Writer, test bool) int {
	if code := c.load(args, stderr, test); code != 0 {
		return code
	}
	return c.build(ctx, stderr, test)
}

// load reads the configuration and models and checks them (reasonrd check).
func (c *common) load(args []string, stderr io.Writer, test bool) int {
	if err := c.fs.Parse(args); err != nil {
		return 2
	}
	if *c.modelDir == "" {
		fmt.Fprintln(stderr, "reasonrd: set --model <module directory>")
		return 2
	}
	c.cfg = config.Default()
	if *c.cfgPath != "" {
		var err error
		if c.cfg, err = loadConfig(*c.cfgPath); err != nil {
			fmt.Fprintf(stderr, "reasonrd: %v\n", err)
			return 2
		}
	}
	if c.adjust != nil {
		if err := c.adjust(c.cfg); err != nil {
			fmt.Fprintf(stderr, "reasonrd: %v\n", err)
			return 2
		}
	}
	if c.listen != nil && *c.listen != "" {
		if err := c.cfg.Listen(*c.listen); err != nil {
			fmt.Fprintf(stderr, "reasonrd: --listen: %v\n", err)
			return 2
		}
	}
	if c.metricsListen != nil && *c.metricsListen != "" {
		if err := c.cfg.MetricsListen(*c.metricsListen); err != nil {
			fmt.Fprintf(stderr, "reasonrd: --metrics-listen: %v\n", err)
			return 2
		}
	}
	var err error
	level := c.cfg.Logs.Level
	if level == "" && test {
		level = "info" // a model's author reads the engine's work in dev
	}
	if level != "" {
		if _, err := obs.ParseLevel(level); err != nil {
			fmt.Fprintf(stderr, "reasonrd: telemetry.logs.level: %v\n", err)
			return 2
		}
	}
	sample, err := host.TraceSample(c.cfg)
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 2
	}
	c.switches = obs.NewSwitches(nil, level, sample)
	if c.log, err = obs.NewLogger(stderr, c.cfg.Logs.Format, c.switches); err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 2
	}
	c.log = c.log.With("process", telemetry.Process())
	if c.module, c.programs, c.models, err = loadModels(*c.modelDir, c.cfg.Tenants, test, realSystems(c.cfg), stderr); err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 1
	}
	if err := setExecutions(c.models, c.cfg.TenantExecution, c.log); err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 1
	}
	models := map[string]*reasonr.Model{}
	for _, mi := range c.models {
		models[mi.name] = mi.model
	}
	if c.modelsOnly {
		return 0
	}
	problems := check.Check(c.cfg, models, check.Options{Test: test})
	for _, p := range problems {
		if p.Severity == "error" {
			fmt.Fprintln(stderr, p.Text(c.configName()))
		} else {
			c.log.Warn(p.Text(c.configName()))
		}
	}
	if check.HasErrors(problems) {
		fmt.Fprintln(stderr, "reasonrd: the configuration does not fit the models (reasonrd check)")
		return 2
	}
	return 0
}

// build builds the engine and brings the store schema up to the models.
func (c *common) build(ctx context.Context, stderr io.Writer, test bool) int {
	if test {
		c.log.Warn("TEST MODE: Test authentication accepts any caller")
	}
	models := map[string]reasonr.Interpreter{}
	for _, mi := range c.models {
		models[mi.name] = mi.model
	}
	if test {
		c.addTestModels(models, stderr)
	}
	var err error
	if c.engine, err = host.Build(c.cfg, c.programs, host.Options{Logger: c.log, Test: test, Models: models, Demos: c.demos(), UI: c.uiCatalog(), Switches: c.switches}); err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 2
	}
	ensure := c.ensureSchemas
	if c.plan {
		ensure = c.planSchemas
	}
	if code := ensure(ctx, stderr); code != 0 {
		_ = c.engine.Close()
		return code
	}
	return 0
}

// planSchemas prints, for each store that needs a schema and each model,
// what bringing it to the model would do (reasonrd migrate --plan, compiler
// plan 0042 §6): the statements with their time in a transaction rolled
// back, the rows rewritten after; an incompatible model is reported as the
// migration would refuse it.
func (c *common) planSchemas(ctx context.Context, stderr io.Writer) int {
	names := make([]string, 0, len(c.engine.Stores))
	for name := range c.engine.Stores {
		names = append(names, name)
	}
	sort.Strings(names)
	out := c.stdout
	var refused []string
	for _, name := range names {
		ss, ok := c.engine.Stores[name].(ports.SchemaStore)
		if !ok {
			continue
		}
		for _, mi := range c.models {
			fmt.Fprintf(out, "store %s, model %s:\n", name, mi.name)
			prev, err := ss.LastSchema(ctx, mi.name)
			if err != nil {
				fmt.Fprintf(stderr, "reasonrd: schema %s: %v\n", mi.name, err)
				return 1
			}
			if prev != nil {
				if errs := c.compatible(mi.model, prev); errs != nil {
					out.Write(errs.Text)
					fmt.Fprintf(out, "  incompatible with the stored data: a manual migration is needed (RFC §32)\n")
					continue
				}
			}
			sp, ok := ss.(ports.SchemaPlanner)
			if !ok {
				fmt.Fprintln(out, "  the store cannot plan its change")
				continue
			}
			plan, err := sp.PlanSchema(ctx, mi.name, mi.model.Schema(), mi.tenants)
			if err != nil {
				fmt.Fprintf(stderr, "reasonrd: plan %s: %v\n", mi.name, err)
				return 1
			}
			if plan == nil {
				fmt.Fprintln(out, "  the store cannot plan its change")
				continue
			}
			var total time.Duration
			var blocked []string
			for _, st := range plan.Steps {
				total += st.Took
				times := ""
				if st.Times > 1 {
					times = fmt.Sprintf(" ×%d", st.Times)
				}
				fmt.Fprintf(out, "  %s%s (%s)\n", st.Statement, times, st.Took.Round(time.Millisecond))
				// The locks writes wait on, held until the migration commits
				// (compiler plan 0046).
				for _, lk := range st.Blocks {
					waits := "writes"
					if lk.Reads {
						waits = "reads and writes"
					}
					fmt.Fprintf(out, "    ! %s to %s (about %d rows) wait from here until the commit (%s)\n", waits, lk.Table, lk.Rows, lk.Mode)
					blocked = append(blocked, lk.Table)
					if c.refuseRows != nil && *c.refuseRows >= 0 && lk.Rows > *c.refuseRows {
						refused = append(refused, fmt.Sprintf("%s (about %d rows)", lk.Table, lk.Rows))
					}
				}
			}
			tables := make([]string, 0, len(plan.Rewrite))
			for t := range plan.Rewrite {
				tables = append(tables, t)
			}
			sort.Strings(tables)
			for _, t := range tables {
				fmt.Fprintf(out, "  then %s: %d rows rewritten\n", t, plan.Rewrite[t])
			}
			if len(plan.Later) > 0 {
				fmt.Fprintln(out, "  after the transaction, taking no lock writes wait on:")
				for _, st := range plan.Later {
					fmt.Fprintf(out, "    %s\n", st.Statement)
				}
			}
			if len(plan.Steps) == 0 && len(tables) == 0 && len(plan.Later) == 0 {
				fmt.Fprintln(out, "  nothing to change")
			} else {
				fmt.Fprintf(out, "  %d statements, %s in a transaction rolled back\n", len(plan.Steps), total.Round(time.Millisecond))
			}
			if len(blocked) > 0 {
				fmt.Fprintf(out, "  writes wait on %s for the transaction's time\n", strings.Join(blocked, ", "))
			}
		}
	}
	if len(refused) > 0 {
		fmt.Fprintf(stderr, "reasonrd: the migration makes writes wait on %s: above --refuse-rows %d; split the change (compiler plan 0046)\n", strings.Join(refused, ", "), *c.refuseRows)
		return 1
	}
	return 0
}

// addTestModels adds the models of every extension of the module: in test
// mode an ephemeral tenant may take any of them.
func (c *common) addTestModels(models map[string]reasonr.Interpreter, stderr io.Writer) {
	if c.module == nil {
		return // a model file holds one model
	}
	for _, ext := range c.module.Extensions() {
		if models[ext] != nil {
			continue
		}
		m, err := c.module.Build(reasonr.Options{Extension: ext, Test: true, Real: realSystems(c.cfg)})
		if err != nil {
			fmt.Fprintf(stderr, "reasonrd: model %s is not loaded for test mode: %v\n", ext, err)
			continue
		}
		models[ext] = m
		// The store schema — for models that have no tenants yet too.
		c.models = append(c.models, &modelInfo{name: ext, model: m})
	}
}

// demos gives the test program of a model by name, built once: its demo
// scenarios fill the training tenants (compiler plan 0059, R3).
func (c *common) demos() func(string) (*reasonr.Model, error) {
	var mu sync.Mutex
	built := map[string]*reasonr.Model{}
	return func(name string) (*reasonr.Model, error) {
		mu.Lock()
		defer mu.Unlock()
		if m := built[name]; m != nil {
			return m, nil
		}
		ext := name
		if name == "base" {
			ext = ""
		}
		var m *reasonr.Model
		var err error
		if c.module != nil {
			m, err = c.module.Build(reasonr.Options{Extension: ext, Test: true, Real: realSystems(c.cfg)})
		} else {
			m, err = reasonr.Build(*c.modelDir, reasonr.Options{Extension: ext, Test: true})
		}
		if err != nil {
			return nil, err
		}
		built[name] = m
		return m, nil
	}
}

func (c *common) configName() string {
	if *c.cfgPath == "" {
		return "engine.yaml"
	}
	return *c.cfgPath
}

// ensureSchemas checks each model's compatibility with its previous
// version in each store that needs a schema (RFC §32), and creates the
// missing tables and indexes.
func (c *common) ensureSchemas(ctx context.Context, stderr io.Writer) int {
	names := make([]string, 0, len(c.engine.Stores))
	for name := range c.engine.Stores {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ss, ok := c.engine.Stores[name].(ports.SchemaStore)
		if !ok {
			continue
		}
		if code := c.ensureStore(ctx, ss, stderr); code != 0 {
			return code
		}
	}
	return 0
}

// compatible checks the model against the stored schema: with --stopped,
// without the changes only a rollout makes unsafe.
func (c *common) compatible(m *reasonr.Model, prev *reasonr.Schema) *reasonr.Errors {
	if c.stopped {
		return m.CompatibleStopped(prev)
	}
	return m.Compatible(prev)
}

func (c *common) ensureStore(ctx context.Context, ss ports.SchemaStore, stderr io.Writer) int {
	for _, mi := range c.models {
		prev, err := ss.LastSchema(ctx, mi.name)
		if err != nil {
			fmt.Fprintf(stderr, "reasonrd: schema %s: %v\n", mi.name, err)
			return 1
		}
		if prev != nil {
			if errs := c.compatible(mi.model, prev); errs != nil {
				stderr.Write(errs.Text)
				fmt.Fprintf(stderr, "reasonrd: model %s is incompatible with the stored data: a manual migration is needed (RFC §32)\n", mi.name)
				return 1
			}
		}
		if err := ss.EnsureSchema(ctx, mi.name, mi.model.Schema(), mi.tenants); err != nil {
			fmt.Fprintf(stderr, "reasonrd: schema %s: %v\n", mi.name, err)
			return 1
		}
	}
	return 0
}

func serve(ctx context.Context, args []string, stderr io.Writer, ready func(*host.Engine)) int {
	c := newCommon("serve", stderr)
	roles := c.fs.String("roles", "", "process roles: api, dispatch and the engine kind's (stateless: timers, dispatch); by default — all")
	test := c.fs.Bool("test", false, "test mode: Test authentication (never in production)")
	c.listen = c.fs.String("listen", "", "the http ingress address instead of the configuration's, for example 127.0.0.1:8081")
	c.metricsListen = c.fs.String("metrics-listen", "", "the metrics listener's address instead of telemetry.metrics.listen, for example :9101 (several processes on one host)")
	ui := c.fs.String("ui", "", "an own web runtime build: a directory (ui.dir) or a dev server address (ui.proxy)")
	c.adjust = func(cfg *config.Config) error { return uiConfig(cfg, *ui) }
	if code := c.prepare(ctx, args, stderr, *test || hasFlag(args, "test")); code != 0 {
		return code
	}
	defer c.engine.Close()
	if err := c.engine.EnsureTopics(ctx, false); err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 2
	}
	if ready != nil {
		ready(c.engine)
	}
	run := c.engine.Roles()
	if *roles != "" {
		run = strings.Split(*roles, ",")
	}
	c.log.Info("engine starting", "roles", run, "config", c.configHash())
	if err := c.engine.Run(ctx, run); err != nil && !errors.Is(err, context.Canceled) {
		obs.Fatal(ctx, c.log, "the engine stopped with an error", "error", err)
		return 1
	}
	c.log.Info("engine stopped")
	return 0
}

// hasFlag reports whether a boolean flag is set before parsing (test mode
// is needed already when the engine is built).
func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == "-"+name || a == "--"+name || a == "--"+name+"=true" || a == "-"+name+"=true" {
			return true
		}
	}
	return false
}

// migrate brings the store schema up to the models and, with --run, runs
// the manual migration for the tenants whose model has it.
func migrate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommon("migrate", stderr)
	name := c.fs.String("run", "", "a manual migration of the model")
	plan := c.fs.Bool("plan", false, "print what bringing the stores to the models would do, without doing it: the statements and their time in a transaction rolled back, the rows rewritten (run it on a copy, a drill's restore)")
	c.plan = hasFlag(args, "plan")
	c.refuseRows = c.fs.Int64("refuse-rows", -1, "with --plan: exit 1 when a statement makes writes wait, until the migration commits, on a table of more rows than this (the pipeline's limit, compiler plan 0046)")
	c.stdout = stdout
	tenant := c.fs.String("tenant", "", "a data tenant; by default — all with this migration")
	c.fs.BoolVar(&c.stopped, "stopped", false, "every process of the previous release is stopped (an update with downtime, no rollout): a renamed field, a field that became or stopped being @sensitive, is changed at once (E1109)")
	finish := c.fs.Bool("finish", false, "after a rollout: fill again the key columns the migration added on tables with rows, which the previous release did not write while it ran (compiler plan 0046)")
	// An engine that runs elsewhere (another process): migrate works through
	// it as a tool process, a manual migration goes through the kind; when the
	// configuration does not say how to reach it, only the store schema.
	c.adjust = func(cfg *config.Config) error {
		if host.HasTool(cfg) && host.Tool(cfg) != nil {
			cfg.Engine = "stateless"
		}
		return nil
	}
	if code := c.prepare(ctx, args, stderr, false); code != 0 {
		return code
	}
	defer c.engine.Close()
	if *plan {
		return 0
	}
	if err := c.engine.EnsureTopics(ctx, true); err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 2
	}
	if *finish {
		names := make([]string, 0, len(c.engine.Stores))
		for name := range c.engine.Stores {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			kf, ok := c.engine.Stores[name].(ports.KeyFinisher)
			if !ok {
				continue
			}
			for _, mi := range c.models {
				n, err := kf.FinishKeys(ctx, mi.name, mi.model.Schema(), mi.tenants)
				if err != nil {
					fmt.Fprintf(stderr, "reasonrd: store %s, model %s: %v\n", name, mi.name, err)
					return 1
				}
				c.log.Info("the keys are filled again after the rollout", "store", name, "model", mi.name, "rows", n)
			}
		}
	}
	if *name == "" {
		c.log.Info("the store schema is brought up to the models", "models", len(c.models))
		return 0
	}
	ran := 0
	for _, t := range c.programs.Tenants() {
		if *tenant != "" && string(t) != *tenant {
			continue
		}
		sc, _ := c.programs.Schema(t)
		if !hasMigration(sc.Migrations, *name) {
			continue
		}
		m, ok := c.engine.Executor.(kind.Maintainer)
		if !ok {
			fmt.Fprintf(stderr, "reasonrd: the engine kind runs no data migrations\n")
			return 2
		}
		if err := m.Migrate(ctx, t, *name); err != nil {
			fmt.Fprintf(stderr, "reasonrd: tenant %s: %v\n", t, err)
			return 1
		}
		c.log.Info("migration done", "migration", *name, "tenant", string(t))
		ran++
	}
	if ran == 0 {
		fmt.Fprintf(stderr, "reasonrd: the models of the chosen tenants have no migration %q\n", *name)
		return 1
	}
	return 0
}

// topics prints the broker topics the bus and the request transports need,
// to create them outside the engine (Terraform, GitOps). It does not
// connect to the stores or the broker.
func topics(args []string, stdout, stderr io.Writer) int {
	c := newCommon("topics", stderr)
	test := c.fs.Bool("test", false, "the topics of test mode (models with fakes)")
	format := c.fs.String("format", "text", "format: text — a name per line, json — with the component and the create_topics settings")
	if code := c.load(args, stderr, hasFlag(args, "test")); code != 0 {
		return code
	}
	if *format != "text" && *format != "json" {
		fmt.Fprintf(stderr, "reasonrd: unknown format %q (text, json)\n", *format)
		return 2
	}
	ts, err := host.Topics(c.cfg, c.programs, host.Options{Logger: c.log, Test: *test})
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 2
	}
	if *format == "text" {
		for _, t := range ts {
			fmt.Fprintln(stdout, t.Name)
		}
		return 0
	}
	type topic struct {
		Name        string            `json:"name"`
		Component   string            `json:"component"`
		Partitions  int               `json:"partitions,omitempty"`
		Replication int               `json:"replication,omitempty"`
		Config      map[string]string `json:"config,omitempty"`
	}
	out := struct {
		Version int     `json:"version"`
		Topics  []topic `json:"topics"`
	}{Version: 1, Topics: []topic{}}
	for _, t := range ts {
		tp := topic{Name: t.Name, Component: t.Component}
		if s := t.Settings; s != nil {
			tp.Partitions, tp.Replication, tp.Config = s.Partitions, s.Replication, s.Config
		}
		out.Topics = append(out.Topics, tp)
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 2
	}
	return 0
}

func hasMigration(list []string, name string) bool {
	for _, m := range list {
		if m == name {
			return true
		}
	}
	return false
}

// modelInfo is a compiled model and the data tenants that use it.
type modelInfo struct {
	name    string
	model   *reasonr.Model
	tenants []port.Tenant
}

// realSystems are the external systems the configuration gives a
// transport of their own, other than a fake (reasonrd dev --integrations):
// in test mode their fakes are left out, so their queries reach the
// integration too.
func realSystems(cfg *config.Config) []string {
	var out []string
	for name, n := range cfg.Integrations {
		if t, _ := n.String("type", ""); name != "default" && t != "fake" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// loadModels compiles the models of data tenants: base is the base model,
// otherwise the extension with that name. A model several data tenants
// need is compiled once. In test mode (test) — the test program with fakes
// of external systems but those of the real systems, otherwise the
// production one.
func loadModels(dir string, tenants map[string]string, test bool, real []string, stderr io.Writer) (*reasonr.Module, *kernel.Programs, []*modelInfo, error) {
	if strings.Contains(dir, ",") {
		// Several model files (compiler plan 0068): the base's and its
		// customers' extensions' — each built against the base's package —,
		// a program per tenant by the model it names.
		programs, models, err := openModels(strings.Split(dir, ","), tenants, test)
		return nil, programs, models, err
	}
	if info, err := os.Stat(dir); err == nil && !info.IsDir() {
		programs, models, err := openModel(dir, tenants, test)
		return nil, programs, models, err
	}
	mod, err := reasonr.Load(dir)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("model %s: %w", dir, err)
	}
	byName := map[string]*modelInfo{}
	programs := kernel.NewPrograms()
	names := make([]string, 0, len(tenants))
	for t := range tenants {
		names = append(names, t)
	}
	sort.Strings(names)
	var models []*modelInfo
	for _, tenant := range names {
		model := tenants[tenant]
		mi := byName[model]
		if mi == nil {
			ext := model
			if model == "base" {
				ext = ""
			}
			m, err := mod.Build(reasonr.Options{Extension: ext, Test: test, Real: real})
			var errs *reasonr.Errors
			if errors.As(err, &errs) {
				stderr.Write(errs.Text)
				return nil, nil, nil, fmt.Errorf("model %s has errors", model)
			}
			if err != nil {
				return nil, nil, nil, fmt.Errorf("model %s: %w", model, err)
			}
			if err := linkedNatives(m.Schema()); err != nil {
				return nil, nil, nil, fmt.Errorf("model %s: %w", model, err)
			}
			mi = &modelInfo{name: model, model: m}
			byName[model] = mi
			models = append(models, mi)
		}
		mi.tenants = append(mi.tenants, port.Tenant(tenant))
		programs.Set(port.Tenant(tenant), mi.model)
	}
	return mod, programs, models, nil
}

// setExecutions sets how each model's program runs (tenants.<t>.execution,
// compiler plan 0055). The tenants of a model ask for one; a program whose
// compiled code this binary does not link runs on the interpreter.
func setExecutions(models []*modelInfo, by map[string]string, log *slog.Logger) error {
	for _, mi := range models {
		want, from := "", ""
		for _, t := range mi.tenants {
			e := by[string(t)]
			if e == "" {
				continue
			}
			if want != "" && e != want {
				return fmt.Errorf("tenants %s and %s run model %s and ask for different executions (%s, %s)", from, t, mi.name, want, e)
			}
			want, from = e, string(t)
		}
		if want == "" {
			continue
		}
		e, err := reasonr.ParseExecution(want)
		if err != nil {
			return err
		}
		if err := mi.model.SetExecution(e); err != nil {
			log.Warn("the model runs on the interpreter", "model", mi.name, "execution", want, "error", err.Error())
			continue
		}
		log.Info("the model runs "+want, "model", mi.name)
	}
	return nil
}

// loadConfig reads engine.yaml and checks that its engine kind is linked
// into this binary.
// configHash is the first bytes of the configuration file's SHA-256, so
// the logs tell which configuration a process runs; "" — none.
func (c *common) configHash() string {
	if *c.cfgPath == "" {
		return ""
	}
	b, err := os.ReadFile(*c.cfgPath)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}

func loadConfig(path string) (*config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	if _, err := registry.Kind(cfg.Engine); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(cfg.Flags) > 0 {
		// The configuration's flags, then REASONR_FLAGS over them.
		for _, name := range flags.Apply(cfg.Flags) {
			fmt.Fprintf(os.Stderr, "reasonrd: %s: framework.flags: no flag %s in this binary (removed, or a typo)\n", path, name)
		}
		if err := applyEnvFlags(os.Stderr); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

// loadPrograms compiles the models of the data tenants like the server does
// at start (base is the base model, other names are extensions; test: the
// test program with fakes). Tools and tests built on the server use it.
func loadPrograms(dir string, tenants map[string]string, test bool) (*kernel.Programs, error) {
	_, programs, _, err := loadModels(dir, tenants, test, nil, io.Discard)
	return programs, err
}

// openModel opens a model file (reasonr build -o): one model, base or an
// extension, for every data tenant.
func openModel(path string, tenants map[string]string, test bool) (*kernel.Programs, []*modelInfo, error) {
	m, err := reasonr.Open(path)
	if err != nil {
		return nil, nil, err
	}
	if m.Test() != test {
		want := "a production model (reasonr build -o)"
		if test {
			want = "a test model (reasonr build --test -o)"
		}
		return nil, nil, fmt.Errorf("%s: the engine needs %s", path, want)
	}
	name := cmp.Or(m.Extension(), "base")
	if err := linkedNatives(m.Schema()); err != nil {
		return nil, nil, err
	}
	mi := &modelInfo{name: name, model: m}
	programs := kernel.NewPrograms()
	for tenant, model := range tenants {
		if model != name {
			return nil, nil, fmt.Errorf("%s holds model %s, tenant %s needs %s", path, name, tenant, model)
		}
		mi.tenants = append(mi.tenants, port.Tenant(tenant))
		programs.Set(port.Tenant(tenant), m)
	}
	sort.Slice(mi.tenants, func(i, j int) bool { return mi.tenants[i] < mi.tenants[j] })
	return programs, []*modelInfo{mi}, nil
}

// openModels opens model files, each one model, and gives each data tenant
// the one it names.
func openModels(paths []string, tenants map[string]string, test bool) (*kernel.Programs, []*modelInfo, error) {
	byName := map[string]*modelInfo{}
	var models []*modelInfo
	for _, path := range paths {
		path = strings.TrimSpace(path)
		m, err := reasonr.Open(path)
		if err != nil {
			return nil, nil, err
		}
		if m.Test() != test {
			return nil, nil, fmt.Errorf("%s: the engine needs a %s model", path, map[bool]string{true: "test", false: "production"}[test])
		}
		name := cmp.Or(m.Extension(), "base")
		if byName[name] != nil {
			return nil, nil, fmt.Errorf("%s: model %s is given twice", path, name)
		}
		if err := linkedNatives(m.Schema()); err != nil {
			return nil, nil, err
		}
		mi := &modelInfo{name: name, model: m}
		byName[name] = mi
		models = append(models, mi)
	}
	programs := kernel.NewPrograms()
	for tenant, model := range tenants {
		mi := byName[model]
		if mi == nil {
			return nil, nil, fmt.Errorf("tenant %s needs model %s, which no model file holds", tenant, model)
		}
		mi.tenants = append(mi.tenants, port.Tenant(tenant))
		programs.Set(port.Tenant(tenant), mi.model)
	}
	for _, mi := range models {
		sort.Slice(mi.tenants, func(i, j int) bool { return mi.tenants[i] < mi.tenants[j] })
	}
	return programs, models, nil
}

// linkedNatives checks at start that every native function the model
// declares is linked into this binary (compiler plan 0030).
func linkedNatives(s *reasonr.Schema) error {
	linked := map[string]bool{}
	for _, n := range reasonr.LinkedNatives() {
		linked[n] = true
	}
	var missing []string
	for _, n := range s.Natives {
		if !linked[n] {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("native functions not linked into this reasonrd: %s (link the module's native package)", strings.Join(missing, ", "))
	}
	return nil
}
