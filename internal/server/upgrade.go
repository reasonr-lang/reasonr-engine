package server

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// upgradeCommand is reasonrd upgrade trial (compiler plan 0068): an
// upgrade tried on a copy of a tenant's data on a stand — the tenant's
// export (reasonrd export) loaded with the model it runs, the stand's
// store brought to the new model, every record read as the new model's
// and its unique indexes checked — before the real one.
func upgradeCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	usage := "reasonrd upgrade trial --config stand.yaml --in tenant.export --from <model> --to <new model> [--tenant t]"
	if len(args) == 0 || args[0] != "trial" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("reasonrd upgrade trial", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "engine.yaml", "the stand's configuration: an empty tenant, a store of its own")
	in := fs.String("in", "", "the tenant's export (reasonrd export)")
	from := fs.String("from", "", "the model the tenant runs now: a module directory or a model file")
	to := fs.String("to", "", "the new model")
	tenant := fs.String("tenant", string(port.DefaultTenant), "the stand's tenant the copy goes to")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *in == "" || *from == "" || *to == "" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	steps := []struct {
		what string
		run  func() int
	}{
		{"the copy loads with the model it runs", func() int {
			return importCommand(ctx, []string{"--config", *cfg, "--tenant", *tenant, "--in", *in, "--model", *from}, stdout, stderr)
		}},
		{"the stand's store comes to the new model", func() int {
			return migrate(ctx, []string{"--config", *cfg, "--model", *to}, stdout, stderr)
		}},
		{"every record reads as the new model's", func() int {
			return verifyCommand(ctx, []string{"--config", *cfg, "--tenant", *tenant, "--model", *to}, stdout, stderr)
		}},
	}
	for i, st := range steps {
		fmt.Fprintf(stdout, "reasonrd upgrade trial: %d. %s\n", i+1, st.what)
		if code := st.run(); code != 0 {
			fmt.Fprintf(stdout, "reasonrd upgrade trial: FAIL at step %d: %s\n", i+1, st.what)
			return code
		}
	}
	fmt.Fprintln(stdout, "reasonrd upgrade trial: ok — the new model reads the copy; run the tests and the processes on the stand before the real upgrade")
	return 0
}
