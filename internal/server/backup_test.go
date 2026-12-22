package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// backupTool is a tool process on the model testdata/backup: a memory
// store and the files in their own directory.
func backupTool(t *testing.T) *tool {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "kms.key")
	if err := os.WriteFile(key, []byte("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "engine.yaml")
	yaml := fmt.Sprintf(`engine: stateless
stores:
  main: { type: memory }
state: main
files: %s
tenants:
  default: {}
crypto:
  kms: { type: local, key_file: %s }
`, filepath.Join(dir, "files"), key)
	if err := os.WriteFile(cfg, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	tl, code := openTool(context.Background(), "import", cfg, testmodels.Dir("backup"), false, &errOut)
	if tl == nil {
		t.Fatalf("the tool: code %d: %s", code, errOut.String())
	}
	t.Cleanup(func() { _ = tl.Engine.Close() })
	return tl
}

// fileID is a file identifier of the stores: 32 hex digits.
func fileID(n int) string { return fmt.Sprintf("%032x", n) }

func caseExport(t *testing.T, tl *tool, withFiles bool) string {
	t.Helper()
	sc, err := tl.Programs.Schema(port.DefaultTenant)
	if err != nil {
		t.Fatal(err)
	}
	scan := `{"id":"` + fileID(1) + `","media":"application/pdf","size":4,"name":"scan.pdf"}`
	photo := `{"id":"` + fileID(2) + `","media":"image/png","size":3,"name":"p.png"}`
	lines := []string{
		`{"format":"reasonr-export/1","tenant":"default","schema":"` + schemaPrint(sc) + `","at":"2026-12-15T10:00:00Z"}`,
		`{"entity":"Case","id":"c1","version":2,"state":{"title":"Großbrand","contact":"ivan@example.org","scan":` + scan + `,"photos":[` + photo + `]}}`,
		// out of the order of time: the import orders the history itself
		`{"event":"Case.renamed","id":"c1","args":{"caseTitle":"Großbrand"},"at":"2026-03-02T09:00:00Z"}`,
		`{"event":"Case.opened","id":"c1","args":{"caseTitle":"Schwelbrand","who":"ivan@example.org"},"at":"2026-03-01T09:00:00Z"}`,
	}
	if withFiles {
		lines = append(lines,
			`{"file":`+scan+`,"data":"`+base64.StdEncoding.EncodeToString([]byte("%PDF"))+`"}`,
			`{"file":`+photo+`,"data":"`+base64.StdEncoding.EncodeToString([]byte("PNG"))+`"}`)
	}
	return strings.Join(lines, "\n") + "\n"
}

// history reads Case c1's history: "event: args" newest first.
func history(t *testing.T, tl *tool) []string {
	t.Helper()
	sc, _ := tl.Programs.Schema(port.DefaultTenant)
	h := tl.Engine.History.(kind.History)
	a := reasonr.NewArena()
	ref := sc.Lookup("Case").Ref
	id, err := codecOf(sc).Decode(a, idType(ref), []byte(`"c1"`))
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := h.History(context.Background(), port.DefaultTenant, a, ref, id, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range got {
		var args []string
		for _, x := range e.Args {
			args = append(args, x.Name+"="+x.Value)
		}
		out = append(out, e.Event+": "+strings.Join(args, ", ")+" @"+e.At.Format("01-02"))
	}
	return out
}

func content(t *testing.T, tl *tool, id string) string {
	t.Helper()
	rc, _, err := tl.Engine.Files.Open(context.Background(), port.DefaultTenant, id)
	if err != nil {
		t.Fatalf("the file %s: %v", id, err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return string(b)
}

// An export carries the files the entities refer to and the history; an
// import brings them back with the files' identifiers, and the history
// shows before the tenant's own events, personal arguments empty.
func TestBackupFilesAndHistory(t *testing.T) {
	ctx := context.Background()
	a := backupTool(t)
	n, err := importTenant(ctx, a, port.DefaultTenant, strings.NewReader(caseExport(t, a, true)))
	if err != nil || n != [5]int{1, 0, 0, 2, 2} {
		t.Fatalf("import: %v %v", n, err)
	}
	if count, problems, err := verify(ctx, a, port.DefaultTenant); err != nil || count != 1 || len(problems) != 0 {
		t.Fatalf("verify: %d %v %v", count, problems, err)
	}
	if got := content(t, a, fileID(1)); got != "%PDF" {
		t.Fatalf("the scan: %q", got)
	}
	want := []string{"renamed: caseTitle=Großbrand @03-02", "opened: caseTitle=Schwelbrand, who= @03-01"}
	if got := history(t, a); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("the history: %v", got)
	}

	var out bytes.Buffer
	n2, missing, err := export(ctx, a, port.DefaultTenant, &out)
	if err != nil || len(missing) != 0 || n2[0] != 1 || n2[3] != 2 || n2[4] != 2 {
		t.Fatalf("export: %v %v %v", n2, missing, err)
	}
	var events []string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var l map[string]json.RawMessage
		_ = json.Unmarshal([]byte(line), &l)
		if l["event"] != nil {
			events = append(events, string(l["event"])+string(l["args"]))
		}
	}
	if strings.Join(events, "|") != `"Case.opened"{"caseTitle":"Schwelbrand","who":null}|"Case.renamed"{"caseTitle":"Großbrand"}` {
		t.Fatalf("the exported history: %v", events)
	}

	b := backupTool(t)
	if _, err := importTenant(ctx, b, port.DefaultTenant, &out); err != nil {
		t.Fatal(err)
	}
	if _, problems, err := verify(ctx, b, port.DefaultTenant); err != nil || len(problems) != 0 {
		t.Fatalf("verify the copy: %v %v", problems, err)
	}
	if got := content(t, b, fileID(2)); got != "PNG" {
		t.Fatalf("the copy's photo: %q", got)
	}
	if got := history(t, b); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("the copy's history: %v", got)
	}
}

// verify finds the files an entity refers to that the store has not.
func TestBackupVerifyMissingFiles(t *testing.T) {
	ctx := context.Background()
	tl := backupTool(t)
	if _, err := importTenant(ctx, tl, port.DefaultTenant, strings.NewReader(caseExport(t, tl, false))); err != nil {
		t.Fatal(err)
	}
	_, problems, err := verify(ctx, tl, port.DefaultTenant)
	if err != nil || len(problems) != 2 || !strings.Contains(problems[0], "is not in the store") {
		t.Fatalf("verify: %v %v", problems, err)
	}
	var out bytes.Buffer
	if _, missing, err := export(ctx, tl, port.DefaultTenant, &out); err != nil || len(missing) != 2 {
		t.Fatalf("export: %v %v", missing, err)
	}
}

// An event the model has not stops the import with the line.
func TestBackupUnknownEvent(t *testing.T) {
	tl := backupTool(t)
	in := strings.Replace(caseExport(t, tl, true), "Case.renamed", "Case.closed", 1)
	if _, err := importTenant(context.Background(), tl, port.DefaultTenant, strings.NewReader(in)); err == nil || !strings.Contains(err.Error(), "line 3: Case has no event closed") {
		t.Fatalf("an unknown event: %v", err)
	}
}
