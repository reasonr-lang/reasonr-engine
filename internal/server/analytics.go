package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/rows"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// analyticsCommand is reasonrd analytics rebuild (compiler plan 0047): the
// analytics rows of a tenant, or of every tenant, taken anew from the
// event store — its own events and the archived history of an import.
func analyticsCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "bi" {
		return biCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "check" {
		return checkAnalyticsCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "move" {
		return moveAnalyticsCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) == 0 || args[0] != "rebuild" {
		fmt.Fprintln(stderr, "reasonrd analytics rebuild --config engine.yaml --model <dir> [--tenant t]: the analytics rows taken anew from the event store")
		fmt.Fprintln(stderr, "reasonrd analytics bi --config engine.yaml --model <dir> --tenant t [--out file]: a read-only user of the tenant's analytics for its BI")
		fmt.Fprintln(stderr, "reasonrd analytics check --config engine.yaml --model <dir> [--tenant t]: the rollups compared with their searches over the rows")
		fmt.Fprintln(stderr, "reasonrd analytics move --config engine.yaml --model <dir> --tenant t --to store: the tenant's analytics built in another store")
		return 2
	}
	f, ok := parseBackup("analytics rebuild", args[1:], stderr, "")
	if !ok {
		return 2
	}
	t, code := openTool(ctx, "analytics rebuild", f.config, f.model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	tenants := []port.Tenant{port.Tenant(f.tenant)}
	if f.tenant == "" {
		tenants = t.Programs.Tenants()
	}
	for _, tenant := range tenants {
		n, err := rebuildAnalytics(ctx, t, tenant)
		if err != nil {
			fmt.Fprintf(stderr, "reasonrd analytics rebuild: tenant %s: %v\n", tenant, err)
			return 1
		}
		fmt.Fprintf(stdout, "reasonrd analytics rebuild: tenant %s: %d rows\n", tenant, n)
	}
	return 0
}

// rebuildAnalytics takes a tenant's analytics rows anew from its history
// and returns their number.
func rebuildAnalytics(ctx context.Context, t *tool, tenant port.Tenant) (int, error) {
	return rebuildInto(ctx, t, tenant, analyticsOf(t, tenant))
}

// analyticsOf is the store of a tenant's analytics: its own
// (tenants.<t>.analytics) or the shared one; nil — none.
func analyticsOf(t *tool, tenant port.Tenant) kind.Analytics {
	if r, ok := t.Engine.Analytics.(interface {
		ForTenant(port.Tenant) kind.Analytics
	}); ok {
		return r.ForTenant(tenant)
	}
	return t.Engine.Analytics
}

// rebuildInto takes a tenant's analytics rows anew in the store an from
// its history and returns their number.
func rebuildInto(ctx context.Context, t *tool, tenant port.Tenant, an kind.Analytics) (int, error) {
	if an == nil {
		return 0, errors.New("no analytics store: set analytics in engine.yaml")
	}
	rb, ok := an.(kind.AnalyticsRebuilder)
	if !ok {
		return 0, errors.New("the analytics store cannot be rebuilt")
	}
	hist, ok := t.Engine.History.(kind.HistoryImporter)
	if !ok {
		return 0, errors.New("the store of the events keeps no history to rebuild from: set events in engine.yaml")
	}
	sc, err := t.Programs.Schema(tenant)
	if err != nil {
		return 0, err
	}
	vals := codecOf(sc)
	a := reasonr.NewArena()
	var events []kind.AnalyticsEvent
	var upto port.Position
	err = hist.ExportHistory(ctx, tenant, func(r port.EventRecord) error {
		ti := sc.Lookup(r.Type)
		if ti == nil {
			return nil // a type the model no longer has: its events have no columns
		}
		mi := ti.Method(r.Name)
		if mi == nil {
			return nil
		}
		id, err := vals.Decode(a, idType(ti.Ref), r.ID)
		if err != nil {
			return fmt.Errorf("%s: the id: %w", ti.Name, err)
		}
		args, err := vals.DecodeArgs(a, mi.Params, r.Args)
		if err != nil {
			return fmt.Errorf("%s.%s: %w", ti.Name, mi.Name, err)
		}
		events = append(events, kind.AnalyticsEvent{Type: ti.Ref, ID: id, Event: mi.Ref, Args: args, At: r.At, Position: r.Position, Seq: r.Seq, By: r.By})
		upto = max(upto, r.Position)
		return nil
	})
	if err != nil {
		return 0, err
	}
	if err := rb.ReplaceRows(ctx, tenant, a, events, upto); err != nil {
		return 0, err
	}
	return len(events), nil
}

// biCommand is reasonrd analytics bi (compiler plan 0047, D11): a tenant's
// BI user, its password made anew and written to --out (or printed), for
// the deployment to keep it in Vault.
func biCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	f, ok := parseBackup("analytics bi", args, stderr, "out")
	if !ok {
		return 2
	}
	t, code := openTool(ctx, "analytics bi", f.config, f.model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	bi, ok := rows.As[port.AnalyticsBI](analyticsOf(t, port.Tenant(f.tenant)))
	if !ok {
		fmt.Fprintln(stderr, "reasonrd analytics bi: the analytics store gives no BI users (PostgreSQL and ClickHouse do)")
		return 1
	}
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		fmt.Fprintf(stderr, "reasonrd analytics bi: %v\n", err)
		return 1
	}
	password := hex.EncodeToString(b[:])
	user, err := bi.EnsureBIUser(ctx, port.Tenant(f.tenant), password)
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd analytics bi: %v\n", err)
		return 1
	}
	out := "user: " + user + "\npassword: " + password + "\n"
	if f.file != "" && f.file != "-" {
		if err := os.WriteFile(f.file, []byte(out), 0o600); err != nil {
			fmt.Fprintf(stderr, "reasonrd analytics bi: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "reasonrd analytics bi: tenant %s: user %s, its password in %s\n", f.tenant, user, f.file)
		return 0
	}
	fmt.Fprint(stdout, out)
	return 0
}

// checkAnalyticsCommand is reasonrd analytics check (A7): each rollup the
// store keeps compared with the same search over the rows.
func checkAnalyticsCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	f, ok := parseBackup("analytics check", args, stderr, "")
	if !ok {
		return 2
	}
	t, code := openTool(ctx, "analytics check", f.config, f.model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	ck, ok := analyticsOf(t, port.Tenant(f.tenant)).(interface {
		CheckRollups(ctx context.Context, tenant port.Tenant) ([]string, error)
	})
	if !ok {
		fmt.Fprintln(stderr, "reasonrd analytics check: the analytics store keeps no rollups to check")
		return 1
	}
	diffs, err := ck.CheckRollups(ctx, port.Tenant(f.tenant))
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd analytics check: %v\n", err)
		return 1
	}
	for _, d := range diffs {
		fmt.Fprintln(stdout, d)
	}
	if len(diffs) > 0 {
		fmt.Fprintf(stderr, "reasonrd analytics check: tenant %s: %d groups differ — reasonrd analytics rebuild takes the rollups anew\n", f.tenant, len(diffs))
		return 1
	}
	fmt.Fprintf(stdout, "reasonrd analytics check: tenant %s: the rollups equal the rows\n", f.tenant)
	return 0
}

// moveAnalyticsCommand is reasonrd analytics move (compiler plan 0047, A8):
// a tenant's analytics built in another store — a large client's own
// cluster — from the event store, and its rollups checked there. The
// engine keeps writing the old store until engine.yaml names the new one
// (tenants.<t>.analytics) and its processes restart; a rebuild then takes
// the units committed meanwhile, and the old store's rows are dropped.
func moveAnalyticsCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reasonrd analytics move", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var config, model, tenant, to string
	var drop bool
	fs.StringVar(&config, "config", "engine.yaml", "the engine configuration")
	fs.StringVar(&model, "model", "", "the model module directory")
	fs.StringVar(&tenant, "tenant", "", "the tenant")
	fs.StringVar(&to, "to", "", "the store of stores: that takes the tenant's analytics")
	fs.BoolVar(&drop, "drop-old", false, "after the switch: drop the tenant's rows in the store it left")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if model == "" && fs.NArg() > 0 {
		model = fs.Arg(0)
	}
	if model == "" || tenant == "" || to == "" {
		fmt.Fprintln(stderr, "reasonrd analytics move --config engine.yaml --model <dir> --tenant t --to store [--drop-old store]")
		return 2
	}
	t, code := openTool(ctx, "analytics move", config, model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	target, ok := t.Engine.AnalyticsStores[to]
	if !ok {
		fmt.Fprintf(stderr, "reasonrd analytics move: no store %q in stores keeps analytics rows (postgres, clickhouse)\n", to)
		return 1
	}
	ten := port.Tenant(tenant)
	if drop {
		// The switch is done: engine.yaml names the new store, so the old
		// one is --to here.
		if cur := analyticsOf(t, ten); cur == target {
			fmt.Fprintf(stderr, "reasonrd analytics move: tenant %s's analytics are in %s: name the store it left\n", tenant, to)
			return 1
		}
		d, ok := target.(interface {
			DropTenant(ctx context.Context, tenant port.Tenant) error
		})
		if !ok {
			fmt.Fprintf(stderr, "reasonrd analytics move: store %s cannot drop a tenant's rows\n", to)
			return 1
		}
		if err := d.DropTenant(ctx, ten); err != nil {
			fmt.Fprintf(stderr, "reasonrd analytics move: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "reasonrd analytics move: tenant %s: its rows in %s dropped\n", tenant, to)
		return 0
	}
	n, err := rebuildInto(ctx, t, ten, target)
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd analytics move: tenant %s: %v\n", tenant, err)
		return 1
	}
	if ck, ok := target.(interface {
		CheckRollups(ctx context.Context, tenant port.Tenant) ([]string, error)
	}); ok {
		diffs, err := ck.CheckRollups(ctx, ten)
		if err != nil {
			fmt.Fprintf(stderr, "reasonrd analytics move: tenant %s: the rollups: %v\n", tenant, err)
			return 1
		}
		if len(diffs) > 0 {
			fmt.Fprintf(stderr, "reasonrd analytics move: tenant %s: %d rollup groups differ from the rows\n", tenant, len(diffs))
			return 1
		}
	}
	fmt.Fprintf(stdout, "reasonrd analytics move: tenant %s: %d rows in %s; now name it in engine.yaml (tenants.%s.analytics: %s), restart, run reasonrd analytics rebuild --tenant %s for the units committed meanwhile, then reasonrd analytics move --tenant %s --to <the old store> --drop-old\n",
		tenant, n, to, tenant, to, tenant, tenant)
	return 0
}
