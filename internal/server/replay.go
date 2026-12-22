package server

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/reasonr-lang/reasonr-engine/internal/host"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// replayCommand is reasonrd replay (compiler plan 0051, G2): a unit of
// work's call from the journal run again on the state of its entities
// before it, its events compared with the ones kept.
func replayCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	usage := "reasonrd replay --config engine.yaml --model <dir> [--tenant t] (--position p | --entity Type:id [--event name]) [--no-keys] [--format json]"
	fs := flag.NewFlagSet("reasonrd replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var config, model, tenant, entity, event, format string
	var pos int64
	var noKeys bool
	fs.StringVar(&config, "config", "engine.yaml", "the engine configuration")
	fs.StringVar(&model, "model", "", "the model module directory")
	fs.StringVar(&tenant, "tenant", string(port.DefaultTenant), "the tenant")
	fs.Int64Var(&pos, "position", 0, "the unit of work's position")
	fs.StringVar(&entity, "entity", "", "the entity whose last event's unit is replayed: Type:id")
	fs.StringVar(&event, "event", "", "with --entity: the event, its last one")
	fs.BoolVar(&noKeys, "no-keys", false, "the personal values stay sealed, as a package without the keys has them")
	fs.StringVar(&format, "format", "text", "text or json")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if model == "" && fs.NArg() > 0 {
		model = fs.Arg(0)
	}
	typ, id, _ := strings.Cut(entity, ":")
	if model == "" || (pos == 0) == (entity == "") || entity != "" && id == "" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	t, code := openTool(ctx, "replay", config, model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	res, err := t.Engine.Replay(ctx, host.ReplayOptions{Tenant: port.Tenant(tenant), Position: port.Position(pos), Type: typ, ID: id, Event: event, Keys: !noKeys})
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd replay: %v\n", err)
		return 1
	}
	if format == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else {
		fmt.Fprintf(stdout, "unit %d: %s, by %s\n", res.Position, res.Call, res.By)
		if !res.Same {
			fmt.Fprintf(stdout, "the program differs from the one it ran on (%s): replayed on this one\n", res.Program)
		}
		switch {
		case res.Stopped != "":
			fmt.Fprintf(stdout, "stopped: %s\n", res.Stopped)
		case res.Exact:
			fmt.Fprintf(stdout, "exact: the same %d events\n", len(res.Made))
		default:
			fmt.Fprintf(stdout, "differs: %s\n", res.Difference)
		}
		for _, e := range res.Errors {
			fmt.Fprintf(stdout, "  error %s\n", e)
		}
		for _, e := range res.Made {
			fmt.Fprintf(stdout, "  made %s\n", e)
		}
		if !res.Exact {
			for _, e := range res.Kept {
				fmt.Fprintf(stdout, "  kept %s\n", e)
			}
		}
	}
	if res.Stopped != "" || !res.Exact {
		return 3
	}
	return 0
}
