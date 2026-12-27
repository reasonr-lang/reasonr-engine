package server

import (
	"os"
	"path/filepath"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestModelFiles: a deployment of several model files — the base's and an
// extension's built against its package — gives each data tenant the
// program of the model it names (compiler plan 0068).
func TestModelFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(ext, name string) string {
		m, err := reasonr.Build(testmodels.Dir("extensions"), reasonr.Options{Extension: ext})
		if err != nil {
			t.Fatal(err)
		}
		data, err := m.Encode()
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	base, acme := write("", "base.rrm"), write("acme", "acme.rrm")
	_, programs, models, err := loadModels(base+","+acme, map[string]string{"default": "base", "a1": "acme", "a2": "acme"}, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 {
		t.Fatalf("models: %d", len(models))
	}
	for tenant, rate := range map[port.Tenant]bool{"default": false, "a1": true, "a2": true} {
		sc, err := programs.Schema(tenant)
		if err != nil {
			t.Fatal(err)
		}
		if _, m := sc.Method("Hiring.Application", "Rate"); (m != nil) != rate {
			t.Errorf("tenant %s: Rate %v, want %v", tenant, m != nil, rate)
		}
	}
	if _, _, _, err := loadModels(base+","+acme, map[string]string{"b": "beta"}, false, nil, nil); err == nil {
		t.Error("a tenant of a model no file holds starts")
	}
}
