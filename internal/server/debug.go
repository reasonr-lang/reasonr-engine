package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/host"
	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// debugCommand is reasonrd debug (compiler plan 0051, G5): the model's
// debugger over the Debug Adapter Protocol on stdin and stdout, as an
// editor starts it. Its launch runs a test on the memory driver
// ({"module": dir, "test": name}) or a replay ({"module": dir, "config":
// engine.yaml, "tenant": t, "position": p}), stopping at the breakpoints
// on the model's lines.
func debugCommand(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintln(stderr, "reasonrd debug: the debugger an editor starts, on stdin and stdout (Debug Adapter Protocol)")
		return 2
	}
	if err := reasonr.ServeDAP(ctx, stdin, stdout, launchDebug); err != nil {
		fmt.Fprintf(stderr, "reasonrd debug: %v\n", err)
		return 1
	}
	return 0
}

// launchDebug runs what the session debugs.
func launchDebug(ctx context.Context, args map[string]any, d reasonr.Debugger, out func(string)) error {
	str := func(k string) string { s, _ := args[k].(string); return s }
	module := str("module")
	if module == "" {
		return errors.New(`launch: "module", the model's directory`)
	}
	if pos, ok := args["position"].(float64); ok && pos > 0 {
		return debugReplay(ctx, module, str("config"), str("tenant"), port.Position(pos), d, out)
	}
	name := str("test")
	if name == "" {
		return errors.New(`launch: "test", the name of the test to debug, or "position", a unit to replay`)
	}
	mod, err := reasonr.Load(module)
	if err != nil {
		return err
	}
	m, err := mod.Build(reasonr.Options{Extension: str("extension"), Test: true})
	if err != nil {
		return err
	}
	rep, err := testrun.Run(ctx, m, testrun.Options{Run: regexp.MustCompile("^" + regexp.QuoteMeta(name) + "$"), Debugger: d})
	if err != nil {
		return err
	}
	rep.Module = module
	var b bytes.Buffer
	if err := testrun.WriteText(&b, rep, true); err != nil {
		return err
	}
	out(b.String())
	if len(rep.Tests) == 0 {
		return fmt.Errorf("no test %q in %s", name, module)
	}
	return nil
}

// debugReplay replays a unit of work with the debugger set.
func debugReplay(ctx context.Context, module, config, tenant string, pos port.Position, d reasonr.Debugger, out func(string)) error {
	if config == "" {
		config = "engine.yaml"
	}
	if tenant == "" {
		tenant = string(port.DefaultTenant)
	}
	var log bytes.Buffer
	t, _ := openTool(ctx, "debug", config, module, false, &log)
	if t == nil {
		return fmt.Errorf("the engine: %s", log.String())
	}
	defer t.Engine.Close()
	interp, err := t.Engine.Programs.Interpreter(port.Tenant(tenant))
	if err != nil {
		return err
	}
	dm, ok := interp.(interface{ SetDebugger(reasonr.Debugger) })
	if !ok {
		return errors.New("the tenant's interpreter takes no debugger")
	}
	dm.SetDebugger(d)
	defer dm.SetDebugger(nil)
	res, err := t.Engine.Replay(ctx, host.ReplayOptions{Tenant: port.Tenant(tenant), Position: pos, Keys: true})
	if err != nil {
		return err
	}
	switch {
	case res.Stopped != "":
		out("stopped: " + res.Stopped + "\n")
	case res.Exact:
		out(fmt.Sprintf("unit %d: %s — exact, %d events\n", res.Position, res.Call, len(res.Made)))
	default:
		out(fmt.Sprintf("unit %d: %s — differs: %s\n", res.Position, res.Call, res.Difference))
	}
	return nil
}
