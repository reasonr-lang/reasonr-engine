package server

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memrows"
	"github.com/reasonr-lang/reasonr-engine/internal/config"
	"github.com/reasonr-lang/reasonr-engine/internal/registry"
)

// The commands of reasonrd run as an operator runs them, each invocation
// building its own engine from engine.yaml; their state is kept between
// invocations by a row store in memory shared by name (type: shared), as a
// database outlives the processes (compiler plan 0064, E2).

var (
	shared sync.Map // the store's name → *memrows.Store
	envs   atomic.Int64
)

func init() {
	registry.RegisterStore("shared", func(n *config.Node, _ registry.Deps) (any, error) {
		if err := n.Only("type", "name"); err != nil {
			return nil, err
		}
		name, err := n.String("name", "")
		if err != nil || name == "" {
			return nil, fmt.Errorf("shared: name")
		}
		s, _ := shared.LoadOrStore(name, memrows.New())
		return s, nil
	}, registry.PersonalData)
}

// env is an environment of the commands: its engine.yaml and model.
type env struct {
	t      *testing.T
	dir    string
	config string
	model  string
	name   string // of the main store; another store's is name-<store>
	store  *memrows.Store
}

// newEnv writes engine.yaml with the main store shared under a name of its
// own and the lines extra appended; model is a test model's directory.
func newEnv(t *testing.T, model, extra string) *env {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "kms.key")
	if err := os.WriteFile(key, []byte("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("%s-%d", t.Name(), envs.Add(1))
	yaml := fmt.Sprintf(`engine: stateless
stores:
  main: { type: shared, name: %q }
state: main
tenants:
  default: {}
crypto:
  kms: { type: local, key_file: %s }
%s`, name, key, extra)
	cfg := filepath.Join(dir, "engine.yaml")
	if err := os.WriteFile(cfg, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	s, _ := shared.LoadOrStore(name, memrows.New())
	t.Cleanup(func() { shared.Delete(name) })
	return &env{t: t, dir: dir, config: cfg, model: model, name: name, store: s.(*memrows.Store)}
}

// run runs reasonrd with args and the environment's --config and --model
// at their end; it returns the exit code, stdout and stderr.
func (e *env) run(args ...string) (int, string, string) {
	e.t.Helper()
	full := append(append([]string{}, args...), "--config", e.config, "--model", e.model)
	var out, errOut bytes.Buffer
	code := Run(context.Background(), full, &out, &errOut)
	return code, out.String(), errOut.String()
}

// ok runs reasonrd and fails the test unless it exits with 0; it returns
// stdout.
func (e *env) ok(args ...string) string {
	e.t.Helper()
	code, out, errOut := e.run(args...)
	if code != 0 {
		e.t.Fatalf("reasonrd %s: code %d\n%s%s", strings.Join(args, " "), code, out, errOut)
	}
	return out
}

// fails runs reasonrd and fails the test unless it exits with code and
// its stderr contains want.
func (e *env) fails(code int, want string, args ...string) {
	e.t.Helper()
	got, out, errOut := e.run(args...)
	if got != code || !strings.Contains(errOut, want) {
		e.t.Fatalf("reasonrd %s: code %d (want %d), stderr %q (want %q); stdout %q", strings.Join(args, " "), got, code, errOut, want, out)
	}
}

// has fails the test unless s contains each of want.
func has(t *testing.T, s string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Fatalf("no %q in:\n%s", w, s)
		}
	}
}
