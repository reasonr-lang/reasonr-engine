package server

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// tenantCommand is reasonrd tenant move (compiler plan 0047, A8): a tenant
// moved to a main store of its own — a large client's cluster — while the
// engine serves it, its commits held for the seconds its last units take;
// then, once engine.yaml names the new store, --drop-old drops its rows
// from the store it left.
func tenantCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "move" {
		fmt.Fprintln(stderr, "reasonrd tenant move --config engine.yaml --model <dir> --tenant t --main store: the tenant moved to another main store while it works")
		fmt.Fprintln(stderr, "reasonrd tenant move --config engine.yaml --model <dir> --tenant t --drop-old store: its rows dropped from the store it left")
		return 2
	}
	fs := flag.NewFlagSet("reasonrd tenant move", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var config, model, tenant, to, drop string
	fs.StringVar(&config, "config", "engine.yaml", "the engine configuration")
	fs.StringVar(&model, "model", "", "the model module directory")
	fs.StringVar(&tenant, "tenant", "", "the tenant")
	fs.StringVar(&to, "main", "", "the main store it moves to: one main_stores names, whose effect stream the engine runs")
	fs.StringVar(&drop, "drop-old", "", "after the switch: drop the tenant's rows from this store it left")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if model == "" && fs.NArg() > 0 {
		model = fs.Arg(0)
	}
	if model == "" || tenant == "" || (to == "") == (drop == "") {
		fmt.Fprintln(stderr, "reasonrd tenant move --config engine.yaml --model <dir> --tenant t (--main store | --drop-old store)")
		return 2
	}
	t, code := openTool(ctx, "tenant move", config, model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	if drop != "" {
		if err := t.Engine.DropMoved(ctx, port.Tenant(tenant), drop); err != nil {
			fmt.Fprintf(stderr, "reasonrd tenant move: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "reasonrd tenant move: tenant %s's rows dropped from %s; it stays refused there\n", tenant, drop)
		return 0
	}
	say := func(format string, args ...any) { fmt.Fprintf(stdout, "reasonrd tenant move: "+format+"\n", args...) }
	if err := t.Engine.MoveTenant(ctx, port.Tenant(tenant), to, say); err != nil {
		fmt.Fprintf(stderr, "reasonrd tenant move: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "reasonrd tenant move: name it in engine.yaml (tenants.%s.main: %s), roll the engine, then drop its rows from the store it left (--drop-old)\n", tenant, to)
	return 0
}
