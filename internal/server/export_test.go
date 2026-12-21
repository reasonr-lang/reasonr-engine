package server

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/port/registry"
)

// An engine kind's export (a plugin's) moves the data between engines:
// reasonrd export --from runs it; without --from export is the backup.
func TestExportOfAKind(t *testing.T) {
	var got []string
	registry.RegisterCommand("export", func(_ context.Context, args []string, _, _ io.Writer) int {
		got = args
		return 0
	})
	var out, errb bytes.Buffer
	if code := Run(context.Background(), []string{"export", "--from", "a.yaml", "--to", "b.yaml"}, &out, &errb); code != 0 || len(got) != 4 {
		t.Fatalf("the kind's export: %d %v %s", code, got, errb.String())
	}
	got = nil
	errb.Reset()
	if code := Run(context.Background(), []string{"export"}, &out, &errb); code != 2 || got != nil || !strings.Contains(errb.String(), "export --from") || !strings.Contains(errb.String(), "--model") {
		t.Fatalf("export without arguments: %d %v %s", code, got, errb.String())
	}
}
