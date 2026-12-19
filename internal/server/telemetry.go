package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/tycheg/reasonr-engine/kind/obs"
)

// The observability of an environment (compiler plan 0048):
//
//	reasonrd telemetry metrics [--format md|json] — the catalog of the metrics
//	reasonrd telemetry rules — the Prometheus rule file: the percentiles and the alerts

const telemetryUsage = "reasonrd: telemetry metrics [--format md|json] — the catalog of the metrics; " +
	"telemetry rules — the Prometheus rule file (the percentiles, the alerts)"

// telemetryCommand — reasonrd telemetry metrics|rules.
func telemetryCommand(_ context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, telemetryUsage)
		return 2
	}
	switch args[0] {
	case "metrics":
		format := "md"
		if len(args) == 3 && args[1] == "--format" {
			format = args[2]
		} else if len(args) != 1 {
			fmt.Fprintln(stderr, telemetryUsage)
			return 2
		}
		switch format {
		case "md":
			fmt.Fprint(stdout, obs.Markdown())
		case "json":
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(obs.Catalog); err != nil {
				fmt.Fprintf(stderr, "reasonrd: %v\n", err)
				return 1
			}
		default:
			fmt.Fprintln(stderr, telemetryUsage)
			return 2
		}
		return 0
	case "rules":
		fmt.Fprint(stdout, obs.RulesYAML(nil))
		return 0
	}
	fmt.Fprintln(stderr, telemetryUsage)
	return 2
}
