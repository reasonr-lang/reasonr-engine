package server

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
	"github.com/reasonr-lang/reasonr-engine/internal/testrun/manual"
)

// toolsCommand is reasonrd mcp --dev [--config file] [--ui dir] [module]:
// the tools of a model's authors as an MCP server on stdio (plan 0040), for
// an agent with no terminal. It checks, formats, explains and tests the
// model, runs it on this computer with its demo data, and starts a manual
// test run. It works on the one module given at the start and writes only
// its files (format); the dev server listens on localhost; the
// configuration is the one of the start, never a tool's argument; there is
// no deploy, migration or release. A platform's engine built from this one
// serves the same tools for its own plugins.
func toolsCommand(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("reasonrd mcp --dev", flag.ContinueOnError)
	fl.SetOutput(stderr)
	cfg := fl.String("config", "", "the engine configuration of the dev server and the tests; by default everything is in memory")
	ui := fl.String("ui", "", "an own web runtime build for the dev server and manual tests: a directory or a dev server address")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() > 1 {
		fmt.Fprintln(stderr, "reasonrd mcp --dev [--config file] [--ui dir] [module]")
		return 2
	}
	dir := "."
	if fl.NArg() == 1 {
		dir = fl.Arg(0)
	}
	module, err := moduleDir(dir)
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd mcp: %v\n", err)
		return 2
	}
	t := &tools{ctx: ctx, module: module, config: *cfg, ui: *ui, stderr: stderr}
	defer t.stopAll()
	in := bufio.NewScanner(stdin)
	in.Buffer(make([]byte, 1<<20), 16<<20)
	enc := json.NewEncoder(stdout)
	for in.Scan() {
		line := bytes.TrimSpace(in.Bytes())
		if len(line) == 0 {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpcError(nil, -32700, "not JSON"))
			continue
		}
		if req.ID == nil {
			continue // a notification: no response
		}
		_ = enc.Encode(t.handle(req.ID, req.Method, req.Params))
	}
	return 0
}

// moduleDir is the module of a directory: the sources of a project with
// reasonr.yaml (src, or its src: key), else the directory itself.
func moduleDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if data, err := os.ReadFile(filepath.Join(abs, "reasonr.yaml")); err == nil {
		src := "src"
		if m := regexp.MustCompile(`(?m)^src:\s*(\S+)`).FindSubmatch(data); m != nil {
			src = strings.Trim(string(m[1]), `"'`)
		}
		abs = filepath.Join(abs, src)
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return "", fmt.Errorf("%s is not a model directory", dir)
	}
	return abs, nil
}

// tools is the state of the tools server: the model, and the dev server
// and the manual run it started.
type tools struct {
	ctx                 context.Context
	module, config, ui  string
	stderr              io.Writer
	mu                  sync.Mutex
	devURL              string
	devStop             context.CancelFunc
	devDone             chan int
	manualURL           string
	manualOut           *syncBuffer
	manualDone          chan int
	manualCode          int
	manualStop          context.CancelFunc
	manualRun, manualAt string
}

func (t *tools) stopAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopDev()
	if t.manualStop != nil {
		t.manualStop()
		<-t.manualDone
	}
}

func rpcError(id json.RawMessage, code int, msg string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}}
}

func (t *tools) handle(id json.RawMessage, method string, params json.RawMessage) map[string]any {
	reply := func(result any) map[string]any { return map[string]any{"jsonrpc": "2.0", "id": id, "result": result} }
	switch method {
	case "initialize":
		version := "devel"
		if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
			version = bi.Main.Version
		}
		return reply(map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "reasonrd-tools", "version": version},
			"instructions": "The tools of a ReasonR model's authors for the model in " + t.module + ". " +
				"After editing *.rr files: format, then check until it reports no errors, then test. " +
				"explain_code explains a diagnostic code with an example and its fix; docs gives the language guide for agents. " +
				"dev_start runs the model on this computer and gives the addresses of its apps; demo_load fills it with demo data.",
		})
	case "ping":
		return reply(map[string]any{})
	case "tools/list":
		return reply(map[string]any{"tools": toolList})
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return rpcError(id, -32602, "wrong tools/call parameters")
		}
		run := t.tool(p.Name)
		if run == nil {
			return rpcError(id, -32602, "no tool "+p.Name)
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		text, structured, failed := run(args(p.Arguments))
		res := map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": failed}
		if structured != nil {
			res["structuredContent"] = structured
		}
		return reply(res)
	}
	return rpcError(id, -32601, "no method "+method)
}

// args are a tool call's arguments.
type args map[string]any

func (a args) str(name string) string {
	s, _ := a[name].(string)
	return strings.TrimSpace(s)
}

func (a args) flag(name string) bool {
	b, _ := a[name].(bool)
	return b
}

// toolFunc runs a tool: its text, its result as data (nil when the text is
// all), and whether it failed.
type toolFunc func(a args) (text string, structured any, failed bool)

func (t *tools) tool(name string) toolFunc {
	switch name {
	case "check":
		return func(a args) (string, any, bool) {
			return t.compilerJSON("check", []string{"check", "--format", "json"}, a.str("extension"))
		}
	case "format":
		return func(a args) (string, any, bool) {
			text, code := t.compiler("fmt", "-l", t.module)
			if code == 2 {
				return text, nil, true
			}
			if _, code := t.compiler("fmt", "-w", t.module); code == 2 {
				return "the files did not format: run check for the syntax errors", nil, true
			}
			if strings.TrimSpace(text) == "" {
				return "every file is already formatted", nil, false
			}
			return "formatted:\n" + text, nil, false
		}
	case "explain_code":
		return func(a args) (string, any, bool) {
			text, code := t.compiler("diag", "explain", a.str("code"))
			return text, nil, code != 0
		}
	case "explain":
		return func(a args) (string, any, bool) {
			cmd := []string{"explain"}
			if ext := a.str("extension"); ext != "" {
				cmd = append(cmd, "--extension", ext)
			}
			text, code := t.compiler(append(cmd, a.str("name"), t.module)...)
			return text, nil, code != 0
		}
	case "docs":
		return func(a args) (string, any, bool) {
			cmd := []string{"docs"}
			if topic := a.str("topic"); topic != "" {
				cmd = append(cmd, topic)
			}
			text, code := t.compiler(cmd...)
			return text, nil, code != 0
		}
	case "sensitive":
		return func(a args) (string, any, bool) {
			return t.compilerJSON("sensitive", []string{"sensitive", "--format", "json"}, a.str("extension"))
		}
	case "impact":
		return func(a args) (string, any, bool) {
			cmd := []string{"impact", "--format", "json"}
			if base := a.str("base"); base != "" {
				cmd = append(cmd, "--base", base)
			}
			return t.compilerJSON("impact", cmd, "")
		}
	case "states":
		return func(a args) (string, any, bool) {
			cmd := []string{"states"}
			if typ := a.str("type"); typ != "" {
				cmd = append(cmd, typ)
			}
			text, code := t.compiler(append(cmd, t.module)...)
			return text, nil, code != 0
		}
	case "graph":
		return func(a args) (string, any, bool) {
			cmd := []string{"graph"}
			switch {
			case a.flag("contexts"):
				cmd = append(cmd, "--contexts")
			case a.str("app") != "":
				cmd = append(cmd, "--app", a.str("app"))
			case a.str("type") != "":
				cmd = append(cmd, "--entity", a.str("type"))
			}
			text, code := t.compiler(append(cmd, t.module)...)
			return text, nil, code != 0
		}
	case "test":
		return t.test
	case "dev_start":
		return t.devStart
	case "dev_status":
		return func(args) (string, any, bool) { return t.devStatus(), nil, false }
	case "dev_stop":
		return func(args) (string, any, bool) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.devStop == nil {
				return "the model is not running", nil, false
			}
			t.stopDev()
			return "stopped", nil, false
		}
	case "demo_list":
		return func(args) (string, any, bool) {
			var out, errOut bytes.Buffer
			code := demoCommand(t.ctx, []string{"list", t.module}, &out, &errOut)
			return out.String() + errOut.String(), nil, code != 0
		}
	case "demo_load":
		return t.demoLoad
	case "manual_test":
		return t.manualTest
	}
	return nil
}

// compiler runs a reasonr command in this process; its output and code.
func (t *tools) compiler(cmd ...string) (string, int) {
	var out bytes.Buffer
	code := reasonr.Command(cmd, &out, &out)
	return out.String(), code
}

// compilerJSON runs a reasonr command with --format json on the model: the
// report as data, and a summary as text.
func (t *tools) compilerJSON(name string, cmd []string, ext string) (string, any, bool) {
	if ext != "" {
		cmd = append(cmd, "--extension", ext)
	}
	var out, errOut bytes.Buffer
	code := reasonr.Command(append(cmd, t.module), &out, &errOut)
	var report map[string]any
	if json.Unmarshal(out.Bytes(), &report) != nil {
		return out.String() + errOut.String(), nil, true
	}
	text := out.String()
	if name == "check" {
		text = checkSummary(report) + "\n" + text
	}
	return text, report, code == 2
}

// checkSummary counts a check's errors and warnings.
func checkSummary(report map[string]any) string {
	errs, warns := 0, 0
	list, _ := report["diagnostics"].([]any)
	for _, d := range list {
		if d, _ := d.(map[string]any); d["severity"] == "error" {
			errs++
		} else {
			warns++
		}
	}
	if errs == 0 && warns == 0 {
		return "no errors, no warnings"
	}
	return fmt.Sprintf("%d errors, %d warnings: apply each fix's edits as they are, or read explain_code for its code", errs, warns)
}

// test is reasonrd test --format json on the model.
func (t *tools) test(a args) (string, any, bool) {
	cmd := []string{"--format", "json"}
	if d := a.str("driver"); d != "" {
		if d == "manual" {
			return "a manual run is manual_test", nil, true
		}
		cmd = append(cmd, "--driver", d)
	}
	for _, f := range []string{"run", "coverage", "extension"} {
		if v := a.str(f); v != "" {
			cmd = append(cmd, "--"+f, v)
		}
	}
	if a.flag("affected") {
		cmd = append(cmd, "--affected")
	}
	if t.config != "" {
		cmd = append(cmd, "--config", t.config)
	}
	if t.ui != "" {
		cmd = append(cmd, "--ui", t.ui)
	}
	var out, errOut bytes.Buffer
	code := testCommand(append(cmd, t.module), &out, &errOut)
	var report map[string]any
	if json.Unmarshal(out.Bytes(), &report) != nil {
		return out.String() + errOut.String(), nil, true
	}
	summary := "every test passed"
	if code == 1 {
		summary = "some tests failed: each failure's message says what differed; a failure is a mistake in the model or a wrong expectation of the test"
	}
	return summary + "\n" + out.String(), report, code == 2
}

// devStart runs the model on this computer, as reasonrd dev on localhost:
// in memory, reloaded when a *.rr file changes.
func (t *tools) devStart(args) (string, any, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.devStop != nil {
		return t.devStatusLocked(), nil, false
	}
	addr, err := testrun.FreeAddr()
	if err != nil {
		return err.Error(), nil, true
	}
	devArgs := []string{"--listen", addr}
	if t.config != "" {
		devArgs = append(devArgs, "--config", t.config)
	}
	if t.ui != "" {
		devArgs = append(devArgs, "--ui", t.ui)
	}
	ctx, cancel := context.WithCancel(t.ctx)
	done, exited := make(chan int, 1), make(chan struct{})
	log := &syncBuffer{}
	go func() {
		defer close(exited)
		done <- dev(ctx, append(devArgs, t.module), log, nil)
	}()
	base := "http://" + addr
	if err := testrun.WaitReady(ctx, base, exited); err != nil {
		cancel()
		return "the model did not start: " + err.Error() + "\n" + log.String(), nil, true
	}
	t.devURL, t.devStop, t.devDone = base, cancel, done
	return t.devStatusLocked(), nil, false
}

func (t *tools) devStatus() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.devStatusLocked()
}

func (t *tools) devStatusLocked() string {
	if t.devStop == nil {
		return "the model is not running: dev_start runs it"
	}
	select {
	case <-t.devDone:
		t.devStop, t.devURL = nil, ""
		return "the model stopped: dev_start runs it again"
	default:
	}
	var b strings.Builder
	fmt.Fprintf(&b, "the model runs at %s, in memory, reloaded when a *.rr file changes\n", t.devURL)
	fmt.Fprintf(&b, "the apps: %s/ui/\n", t.devURL)
	if m, err := reasonr.Build(t.module, reasonr.Options{}); err == nil && m.UI() != nil {
		for _, app := range m.UI().Apps {
			fmt.Fprintf(&b, "- %s: %s/ui/%s/\n", app.Name, t.devURL, url.PathEscape(app.Name))
		}
	}
	return b.String()
}

func (t *tools) stopDev() {
	if t.devStop != nil {
		t.devStop()
		<-t.devDone
		t.devStop, t.devURL = nil, ""
	}
}

// demoLoad loads a demo scenario into the running model's default tenant.
func (t *tools) demoLoad(a args) (string, any, bool) {
	t.mu.Lock()
	base := t.devURL
	t.mu.Unlock()
	if base == "" {
		return "the model is not running: dev_start runs it first", nil, true
	}
	name := a.str("name")
	if name == "" {
		return "name the scenario: demo_list lists them", nil, true
	}
	var out, errOut bytes.Buffer
	code := demoCommand(t.ctx, []string{"load", name, "--tenant", "default", "--url", base, t.module}, &out, &errOut)
	return out.String() + errOut.String(), nil, code != 0
}

// manualTest starts a manual run of chosen tests (reasonrd test --driver
// manual) and gives the address of its checklist; while it runs, it gives
// the address again, and once a person finished it, its report.
func (t *tools) manualTest(a args) (string, any, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.manualDone != nil {
		select {
		case code := <-t.manualDone:
			t.manualCode, t.manualDone, t.manualStop = code, nil, nil
			return fmt.Sprintf("the manual run of %s, started %s, is finished:\n%s", t.manualRun, t.manualAt, t.manualOut.String()), nil, false
		default:
			return "a manual run is going on: the checklist is " + t.manualURL, nil, false
		}
	}
	run := a.str("run")
	cmd := []string{"--driver", "manual"}
	if run != "" {
		cmd = append(cmd, "--run", run)
	}
	if t.config != "" {
		cmd = append(cmd, "--config", t.config)
	}
	if t.ui != "" {
		cmd = append(cmd, "--ui", t.ui)
	}
	ctx, cancel := context.WithCancel(t.ctx)
	out := &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		env := testEnv()
		env.Manual = manual.NewTo(out)
		done <- testrun.CommandContext(ctx, append(cmd, t.module), out, out, env)
	}()
	re := regexp.MustCompile(`the checklist: (http://\S+)`)
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if m := re.FindStringSubmatch(out.String()); m != nil {
			t.manualURL, t.manualOut, t.manualDone, t.manualStop = strings.Replace(m[1], "127.0.0.1", "localhost", 1), out, done, cancel
			t.manualRun, t.manualAt = cmp.Or(run, "every test"), time.Now().Format("15:04")
			return "a manual run started: give the tester the checklist " + t.manualURL +
				"; call manual_test again for the report once they finish", nil, false
		}
		select {
		case code := <-done:
			cancel()
			return out.String(), nil, code != 0
		default:
		}
	}
	cancel()
	<-done
	return "the manual run did not start:\n" + out.String(), nil, true
}

// syncBuffer is a buffer written by one goroutine and read by another.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// toolList describes the tools for tools/list.
var toolList = func() []map[string]any {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	tool := func(name, title, desc string, readOnly bool, props map[string]any, required ...string) map[string]any {
		input := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			input["required"] = required
		}
		return map[string]any{"name": name, "title": title, "description": desc, "inputSchema": input,
			"annotations": map[string]any{"readOnlyHint": readOnly, "destructiveHint": false, "openWorldHint": false}}
	}
	none := map[string]any{}
	ext := map[string]any{"extension": str("Only the model with this extension; by default the base model and every extension")}
	return []map[string]any{
		tool("check", "Check the model", "The model's diagnostics as data: file, line, code, message and, for many, a fix whose edits are applied as they are. Run it after every edit, until there are no errors; warnings almost always point at a mistake.", true, ext),
		tool("format", "Format the model", "Brings every *.rr file of the model to the canonical form (reasonr fmt) and lists the files it changed. Run it before check.", false, none),
		tool("explain_code", "Explain a diagnostic code", "The explanation of a diagnostic code (E0503, W1011): what it means, an example with the mistake and the fixed one.", true,
			map[string]any{"code": str("The code, e.g. E0503")}, "code"),
		tool("explain", "Explain a type or a method", "Who may call a method, what it checks, what it changes and which events, errors and notifications it gives; for a type, its fields and methods.", true,
			map[string]any{"name": str("A type or a method: Appointment, Appointment.Book"), "extension": str("The model with this extension")}, "name"),
		tool("docs", "The language guide for agents", "The pack for agents of this version: without a topic, the list of topics (the loop, the rules with their reasons, recipes by task, the process, the cheat sheet).", true,
			map[string]any{"topic": str("A topic from the list, e.g. rules, recipes, cheatsheet")}),
		tool("test", "Run the acceptance tests", "Runs the model's *.test.rr tests and gives each one's result as data; a failure's message says what differed. Drivers: memory (fast, the default), api (through the HTTP API), web (through the apps in a browser).", true,
			map[string]any{"run": str("Only the tests whose name matches this regular expression"), "driver": str("memory, api or web; several comma-separated"),
				"coverage": str("Coverage reports: ui, transitions, model; comma-separated"), "extension": str("Only the tests of this extension's model, or base"),
				"affected": map[string]any{"type": "boolean", "description": "Only the tests a change from origin/main may affect"}}),
		tool("impact", "Tests a change affects", "Which tests a change from a git base may affect, and why.", true,
			map[string]any{"base": str("The git base: a branch, a tag or a commit; origin/main by default")}),
		tool("states", "State machines", "The state machines of the model's types as Mermaid diagrams.", true,
			map[string]any{"type": str("Only this type, by its short name")}),
		tool("graph", "Links of the model", "The model's links as Mermaid: the commands and reactions of a type, the screens of an app, or the map of bounded contexts.", true,
			map[string]any{"type": str("The commands and reactions of this type"), "app": str("The transitions between the screens of this app"),
				"contexts": map[string]any{"type": "boolean", "description": "The map of bounded contexts and their ACLs"}}),
		tool("sensitive", "Sensitive data map", "Where the model's sensitive data (@sensitive: personal data, tokens, secrets) is, by subject: fields and parameters, where the values go, where a subject is forgotten.", true, ext),
		tool("dev_start", "Run the model", "Runs the model on this computer, in memory with test sign-in, reloaded when a *.rr file changes, and gives the addresses of its apps for a person to open.", false, none),
		tool("dev_status", "Is the model running", "Whether the model runs, and the addresses of its apps.", true, none),
		tool("dev_stop", "Stop the model", "Stops the model dev_start runs.", false, none),
		tool("demo_list", "Demo scenarios", "The model's demo scenarios (*.demo.rr) by name.", true, none),
		tool("demo_load", "Load demo data", "Fills the running model with a demo scenario's data, so a person sees realistic records.", false,
			map[string]any{"name": str("The scenario's name, from demo_list")}, "name"),
		tool("manual_test", "Manual test run", "Starts a manual run of chosen tests: a person follows each test's steps in the apps and marks it passed or failed, with comments. Gives the checklist's address; called again, gives the report once they finish.", false,
			map[string]any{"run": str("Only the tests whose name matches this regular expression")}),
	}
}()
