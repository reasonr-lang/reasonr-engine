package server

import (
	"context"
	"flag"
	"fmt"
	"io"
)

// contextCommand is reasonrd context move (compiler plan 0050, C5): a
// bounded context moved to another main store — one of its own — while
// the engine serves it, its units held for the moments its last ones
// take; then, once engine.yaml names the new store, --drop-old drops its
// rows from the store it left.
func contextCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	usage := func() {
		fmt.Fprintln(stderr, "reasonrd context move --config engine.yaml --model <dir> --context C --main store: the bounded context moved to another main store while it works")
		fmt.Fprintln(stderr, "reasonrd context move --config engine.yaml --model <dir> --context C --drop-old store: its rows dropped from the store it left")
	}
	if len(args) == 0 || args[0] != "move" {
		usage()
		return 2
	}
	fs := flag.NewFlagSet("reasonrd context move", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var config, model, cx, to, drop string
	fs.StringVar(&config, "config", "engine.yaml", "the engine configuration")
	fs.StringVar(&model, "model", "", "the model module directory")
	fs.StringVar(&cx, "context", "", "the bounded context")
	fs.StringVar(&to, "main", "", "the main store it moves to: one context_stores or contexts.<C>.main names, or state:'s")
	fs.StringVar(&drop, "drop-old", "", "after the switch: drop the context's rows from this store it left")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if model == "" && fs.NArg() > 0 {
		model = fs.Arg(0)
	}
	if model == "" || cx == "" || (to == "") == (drop == "") {
		usage()
		return 2
	}
	t, code := openTool(ctx, "context move", config, model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	if drop != "" {
		if err := t.Engine.DropMovedContext(ctx, cx, drop); err != nil {
			fmt.Fprintf(stderr, "reasonrd context move: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "reasonrd context move: %s's rows dropped from %s; it stays refused there\n", cx, drop)
		return 0
	}
	say := func(format string, args ...any) { fmt.Fprintf(stdout, "reasonrd context move: "+format+"\n", args...) }
	if err := t.Engine.MoveContext(ctx, cx, to, say); err != nil {
		fmt.Fprintf(stderr, "reasonrd context move: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "reasonrd context move: name it in engine.yaml (contexts.%s.main: %s), roll the engine, then drop its rows from the store it left (--drop-old)\n", cx, to)
	return 0
}
