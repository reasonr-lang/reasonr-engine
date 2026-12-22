package server

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/host"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The operator's commands (compiler plan 0051, G3): reasonrd entity
// correct, reasonrd query and reasonrd call — each by a named operator
// (--operator, $USER by default), in the record's history or the log.

// multi is a repeated flag.
type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// operatorFlags are the flags every operator's command takes.
type operatorFlags struct {
	fs                              *flag.FlagSet
	config, model, tenant, operator string
}

func newOperatorFlags(name string, stderr io.Writer) *operatorFlags {
	o := &operatorFlags{fs: flag.NewFlagSet(name, flag.ContinueOnError)}
	o.fs.SetOutput(stderr)
	o.fs.StringVar(&o.config, "config", "engine.yaml", "the engine configuration")
	o.fs.StringVar(&o.model, "model", "", "the model module directory")
	o.fs.StringVar(&o.tenant, "tenant", string(port.DefaultTenant), "the tenant")
	o.fs.StringVar(&o.operator, "operator", "", "the operator, named in the history and the log ($USER by default)")
	return o
}

// operatorName is --operator, else the user running the command.
func (o *operatorFlags) operatorName() string {
	if o.operator != "" {
		return o.operator
	}
	return os.Getenv("USER")
}

// entityCommand is reasonrd entity correct Type id --set field=value
// --reason "…".
func entityCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	usage := `reasonrd entity correct --config engine.yaml --model <dir> [--tenant t] Type id --set field=value… --reason "…"`
	if len(args) == 0 || args[0] != "correct" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	o := newOperatorFlags("reasonrd entity correct", stderr)
	var set multi
	var reason string
	o.fs.Var(&set, "set", "a field and its value (canonical JSON, or a string's text); repeated")
	o.fs.StringVar(&reason, "reason", "", "why: kept in the history")
	rest, err := parseInterleaved(o.fs, args[1:])
	if err != nil {
		return 2
	}
	if o.model == "" || len(rest) != 2 || len(set) == 0 || reason == "" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	fields := map[string]string{}
	for _, kv := range set {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			fmt.Fprintf(stderr, "reasonrd entity correct: --set %q: field=value\n", kv)
			return 2
		}
		fields[k] = v
	}
	t, code := openTool(ctx, "entity correct", o.config, o.model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	pos, err := t.Engine.Correct(ctx, host.CorrectOptions{Tenant: port.Tenant(o.tenant), Type: rest[0], ID: rest[1], Set: fields, Reason: reason, Operator: o.operatorName()})
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd entity correct: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "reasonrd entity correct: %s:%s corrected at %d by %s\n", rest[0], rest[1], pos, o.operatorName())
	return 0
}

// queryCommand is reasonrd query '[Type].where(…).sort(…).limit(n)'.
func queryCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	usage := `reasonrd query --config engine.yaml --model <dir> [--tenant t] '[Type].where(field == value && …).sort(field, -field).limit(n)'`
	o := newOperatorFlags("reasonrd query", stderr)
	rest, err := parseInterleaved(o.fs, args)
	if err != nil {
		return 2
	}
	if o.model == "" || len(rest) != 1 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	t, code := openTool(ctx, "query", o.config, o.model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	rows, err := t.Engine.QueryRows(ctx, port.Tenant(o.tenant), rest[0], o.operatorName())
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd query: %v\n", err)
		return 1
	}
	for _, r := range rows {
		fmt.Fprintln(stdout, r)
	}
	return 0
}

// callCommand is reasonrd call --as Type:id | --role r Target 'args'.
func callCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	usage := `reasonrd call --config engine.yaml --model <dir> [--tenant t] (--as Type:id | --role r…) Type:id.Command|Type.Query '{"arg": …}'`
	o := newOperatorFlags("reasonrd call", stderr)
	var as string
	var roles multi
	o.fs.StringVar(&as, "as", "", "the actor the call is sent as: Type:id")
	o.fs.Var(&roles, "role", "a role the caller holds; repeated")
	rest, err := parseInterleaved(o.fs, args)
	if err != nil {
		return 2
	}
	if o.model == "" || len(rest) < 1 || len(rest) > 2 || as == "" && len(roles) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	body := ""
	if len(rest) == 2 {
		body = rest[1]
	}
	t, code := openTool(ctx, "call", o.config, o.model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	out, err := t.Engine.CallAs(ctx, host.CallOptions{Tenant: port.Tenant(o.tenant), As: as, Roles: roles, Target: rest[0], Args: body, Operator: o.operatorName()})
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd call: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, out)
	return 0
}

// parseInterleaved parses flags that may follow the positional arguments.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var rest []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return rest, nil
		}
		rest = append(rest, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// usageCommand is reasonrd usage report (compiler plan 0051, G6): the
// parts of the program that never ran in the window, by bounded context,
// file and line; those younger than the window and those marked @rarely
// apart.
func usageCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	usage := `reasonrd usage report --config engine.yaml --model <dir> [--tenant t] [--window 30d] [--format text|json]`
	if len(args) == 0 || args[0] != "report" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	o := newOperatorFlags("reasonrd usage report", stderr)
	var window, format string
	o.fs.StringVar(&window, "window", "", "the window: units that ran in none of it are unused (telemetry.usage.window by default)")
	o.fs.StringVar(&format, "format", "text", "text or json")
	rest, err := parseInterleaved(o.fs, args[1:])
	if err != nil || o.model == "" || len(rest) > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	var w time.Duration
	if window != "" {
		if days, ok := strings.CutSuffix(window, "d"); ok {
			n, err := strconv.Atoi(days)
			if err != nil || n <= 0 {
				fmt.Fprintln(stderr, "reasonrd usage report: --window: 30d, 12h")
				return 2
			}
			w = time.Duration(n) * 24 * time.Hour
		} else if w, err = time.ParseDuration(window); err != nil {
			fmt.Fprintln(stderr, "reasonrd usage report: --window: 30d, 12h")
			return 2
		}
	}
	t, code := openTool(ctx, "usage report", o.config, o.model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	rep, err := t.Engine.Usage(ctx, port.Tenant(o.tenant), w)
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd usage report: %v\n", err)
		return 1
	}
	if format == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return 0
	}
	fmt.Fprintf(stdout, "Never ran in the last %s (%d):\n", rep.Window, len(rep.Unused))
	for _, u := range rep.Unused {
		if u.File == "" {
			// An enumeration value, a screen, a place: no line of code.
			fmt.Fprintf(stdout, "  %s %s\n", u.Kind, u.Name)
			continue
		}
		fmt.Fprintf(stdout, "  %s:%d %s %s\n", u.File, u.Line, u.Kind, u.Name)
	}
	if len(rep.Young) > 0 {
		fmt.Fprintf(stdout, "Too young to tell (%d): newer than the window\n", len(rep.Young))
	}
	for _, u := range rep.Rarely {
		fmt.Fprintf(stdout, "  rarely %s %s — %s (ran: %v)\n", u.Kind, u.Name, u.Reason, u.Used)
	}
	return 0
}
