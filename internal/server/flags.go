package server

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"runtime/debug"
	"strings"

	"github.com/reasonr-lang/reasonr-engine/port/flags"
)

// applyEnvFlags applies REASONR_FLAGS (compiler plan 0056); a name no flag
// of the binary has is reported, not refused: a flag removed since.
func applyEnvFlags(stderr io.Writer) error {
	unknown, err := flags.FromEnv()
	if err != nil {
		return err
	}
	for _, name := range unknown {
		fmt.Fprintf(stderr, "reasonrd: %s: no flag %s in this binary (removed, or a typo)\n", flags.Env, name)
	}
	return nil
}

// flagState is a flag as reasonrd flags prints it.
type flagState struct {
	Name    string `json:"name"`
	Owner   string `json:"owner"`
	Doc     string `json:"doc,omitempty"`
	Since   string `json:"since"`
	On      string `json:"on,omitempty"`
	Remove  string `json:"remove,omitempty"`
	Default bool   `json:"default"`
	Enabled bool   `json:"enabled"`
}

// flagsCommand is reasonrd flags [--config engine.yaml] [--format json] [--flipped]:
// the framework's run-time flags linked into this binary, their releases
// and their state with the configuration and REASONR_FLAGS; and the
// build-time flags it was built with (reasonr_<name> tags).
func flagsCommand(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("reasonrd flags", flag.ContinueOnError)
	fl.SetOutput(stderr)
	cfgPath := fl.String("config", "", "the engine configuration whose framework.flags apply")
	format := fl.String("format", "text", "text or json")
	flipped := fl.Bool("flipped", false, "print, a line each, the REASONR_FLAGS setting that turns each flag the other way from its default (name or -name): the tests run once with each")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *cfgPath != "" {
		if _, err := loadConfig(*cfgPath); err != nil {
			fmt.Fprintf(stderr, "reasonrd flags: %v\n", err)
			return 2
		}
	}
	if *flipped {
		for _, f := range flags.All() {
			if f.Default() {
				fmt.Fprintln(stdout, "-"+f.Name)
			} else {
				fmt.Fprintln(stdout, f.Name)
			}
		}
		return 0
	}
	var out struct {
		Flags []flagState `json:"flags"`
		Build []string    `json:"build,omitempty"`
	}
	for _, f := range flags.All() {
		out.Flags = append(out.Flags, flagState{Name: f.Name, Owner: f.Owner, Doc: f.Doc, Since: f.Since, On: f.On, Remove: f.Remove,
			Default: f.Default(), Enabled: f.Enabled()})
	}
	out.Build = buildFlags()
	if *format == "json" {
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	onOff := map[bool]string{true: "on", false: "off"}
	for _, f := range out.Flags {
		releases := "since " + f.Since
		if f.On != "" {
			releases += ", on by default in " + f.On
		}
		if f.Remove != "" {
			releases += ", the old path goes in " + f.Remove
		}
		fmt.Fprintf(stdout, "%-24s %-3s (default %s; %s; %s) %s\n", f.Name, onOff[f.Enabled], onOff[f.Default], f.Owner, releases, f.Doc)
	}
	if len(out.Build) > 0 {
		fmt.Fprintf(stdout, "built with: %s\n", strings.Join(out.Build, ", "))
	}
	if len(out.Flags) == 0 && len(out.Build) == 0 {
		fmt.Fprintln(stdout, "no framework flags")
	}
	return 0
}

// buildFlags are the build-time flags of the binary: its reasonr_<name>
// build tags, by name.
func buildFlags() []string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return nil
	}
	var out []string
	for _, s := range info.Settings {
		if s.Key != "-tags" {
			continue
		}
		for _, tag := range strings.Split(s.Value, ",") {
			if name, ok := strings.CutPrefix(tag, "reasonr_"); ok {
				out = append(out, name)
			}
		}
	}
	return out
}
