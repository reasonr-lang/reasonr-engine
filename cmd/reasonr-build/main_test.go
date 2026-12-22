package main

import (
	"bytes"
	"go/format"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// repo is the repository root: the engine and the contract of the build
// are replaced by their directories, the compiler is the version the
// engine requires.
func repo(t *testing.T) string {
	t.Helper()
	r, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// portVersion is the version of the contract the engine requires: the
// manifests and the fixtures of the tests require the same one, which a
// release moves.
func portVersion(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo(t), "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "github.com/reasonr-lang/reasonr-engine/port" {
			return f[1]
		}
	}
	t.Fatal("go.mod requires no contract")
	return ""
}

// fixture copies the test module testdata/name into a temporary directory,
// requiring the engine's version of the contract where it requires the one
// it was written for (v0.7.1); newcontract keeps its other version.
func fixture(t *testing.T, name string) string {
	t.Helper()
	src := filepath.Join(repo(t), "cmd", "reasonr-build", "testdata", name)
	dst := filepath.Join(t.TempDir(), name)
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if d.Name() == "go.mod" {
			data = []byte(strings.ReplaceAll(string(data), "reasonr-engine/port v0.7.1", "reasonr-engine/port "+portVersion(t)))
		}
		return os.WriteFile(to, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

// compilerReplace replaces the compiler by its checkout when the tests run
// in a workspace with one (GOWORK): the built server then compiles the
// models the tests read from that checkout.
func compilerReplace(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/reasonr-lang/reasonr-compiler").Output()
	if err != nil {
		return ""
	}
	dir := strings.TrimSpace(string(out))
	cache, _ := exec.Command("go", "env", "GOMODCACHE").Output()
	if dir == "" || strings.HasPrefix(dir, strings.TrimSpace(string(cache))) {
		return ""
	}
	return "  github.com/reasonr-lang/reasonr-compiler: " + dir + "\n"
}

// manifest writes a manifest with the plugins and the replacements of the
// repository's modules and returns its path.
func manifest(t *testing.T, plugins, replace string) string {
	r := repo(t)
	path := filepath.Join(t.TempDir(), "components.yaml")
	src := `module: example.com/acme/engine
binary: acme-engine
engine: github.com/reasonr-lang/reasonr-engine v0.7.1
port: github.com/reasonr-lang/reasonr-engine/port ` + portVersion(t) + `
plugins:
` + plugins + `replace:
  github.com/reasonr-lang/reasonr-engine: ` + r + `
  github.com/reasonr-lang/reasonr-engine/port: ` + r + `/port
` + compilerReplace(t) + replace
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func needGo(t *testing.T) {
	if testing.Short() {
		t.Skip("building a binary")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go")
	}
}

// TestBuild: a binary with a third-party plugin that knows only the
// contract (testdata/fakeadapter: a KMS) runs and knows its type; the
// engine kind is the test double of testdata/fakekind.
func TestBuild(t *testing.T) {
	needGo(t)
	m := manifest(t, "  - example.com/fakekind v0.1.0\n  - example.com/fakeadapter v0.1.0\n",
		"  example.com/fakekind: "+fixture(t, "fakekind")+"\n"+
			"  example.com/fakeadapter: "+fixture(t, "fakeadapter")+"\n")
	// A build-time flag of the framework (compiler plan 0056, F2).
	if f, err := os.OpenFile(m, os.O_APPEND|os.O_WRONLY, 0); err == nil {
		_, _ = f.WriteString("flags: [brnone]\n")
		f.Close()
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "acme-engine")
	var out, errb bytes.Buffer
	if code := run([]string{"-f", m, "-o", bin}, &out, &errb); code != 0 {
		t.Fatalf("build: %d\n%s", code, errb.String())
	}
	if b, err := exec.Command(bin, "flags").CombinedOutput(); err != nil || !bytes.Contains(b, []byte("built with: brnone")) {
		t.Fatalf("reasonrd flags of the build: %v\n%s", err, b)
	}
	cfg := filepath.Join(dir, "engine.yaml")
	if err := os.WriteFile(cfg, []byte("stores:\n  main: { type: memory }\n  audit: { type: memory }\nstate: main\n"+
		"crypto:\n  kms: { type: fake }\n  forget_log: audit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	model := testmodels.Dir("taxi")
	if b, err := exec.Command(bin, "migrate", "--config", cfg, "--model", model).CombinedOutput(); err != nil {
		t.Fatalf("the built server: %v\n%s", err, b)
	}
}

// TestReplaceFlag: --replace adds a replacement to the manifest's.
func TestReplaceFlag(t *testing.T) {
	needGo(t)
	m := manifest(t, "  - example.com/fakeadapter v0.1.0\n", "")
	var out, errb bytes.Buffer
	if code := run([]string{"-f", m, "-o", filepath.Join(t.TempDir(), "bin"),
		"--replace", "example.com/fakeadapter=" + fixture(t, "fakeadapter")}, &out, &errb); code != 0 {
		t.Fatalf("code %d:\n%s", code, errb.String())
	}
	if code := run([]string{"-f", m, "--replace", "nothing"}, &out, &errb); code != 2 {
		t.Fatalf("a bad --replace: code %d", code)
	}
}

// TestContractVersions: a plugin that requires another version of the
// contract is refused, with the modules that require each version.
func TestContractVersions(t *testing.T) {
	needGo(t)
	r := repo(t)
	m := manifest(t, "  - example.com/newcontract v0.1.0\n",
		"  example.com/newcontract: "+fixture(t, "newcontract")+"\n"+
			"  github.com/reasonr-lang/reasonr-engine/port@v0.4.0: "+r+"/port\n")
	var out, errb bytes.Buffer
	if code := run([]string{"-f", m, "-o", filepath.Join(t.TempDir(), "bin")}, &out, &errb); code != 1 ||
		!strings.Contains(errb.String(), "different versions of the contract") || !strings.Contains(errb.String(), "example.com/newcontract@v0.1.0") || !strings.Contains(errb.String(), portVersion(t)+": example.com/acme/engine, github.com/reasonr-lang/reasonr-engine@v0.7.1") {
		t.Fatalf("code %d:\n%s", code, errb.String())
	}
}

// TestMain: --main writes the generated main.go, --check compares it.
func TestMain(t *testing.T) {
	m := manifest(t, "  - github.com/reasonr-lang/reasonr-stateless/src v0.1.0\n  - example.com/b v1.0.0\n  - example.com/a v1.0.0\n", "")
	path := filepath.Join(t.TempDir(), "main.go")
	var out, errb bytes.Buffer
	if code := run([]string{"-f", m, "--main", path, "--check"}, &out, &errb); code != 1 {
		t.Fatalf("a missing file: code %d", code)
	}
	if code := run([]string{"-f", m, "--main", path}, &out, &errb); code != 0 {
		t.Fatalf("--main: %d\n%s", code, errb.String())
	}
	if code := run([]string{"-f", m, "--main", path, "--check"}, &out, &errb); code != 0 {
		t.Fatalf("--check: %d\n%s", code, errb.String())
	}
	src, _ := os.ReadFile(path)
	a, b := bytes.Index(src, []byte(`"example.com/a"`)), bytes.Index(src, []byte(`"example.com/b"`))
	if formatted, err := format.Source(src); err != nil || !bytes.Equal(formatted, src) {
		t.Fatalf("main.go is not gofmt-clean: %v\n%s", err, src)
	}
	if a < 0 || b < a || !bytes.Contains(src, []byte("server.Main")) {
		t.Fatalf("main.go:\n%s", src)
	}
}

func TestManifestErrors(t *testing.T) {
	dir := t.TempDir()
	for _, src := range []string{
		"engine: github.com/reasonr-lang/reasonr-engine\n",
		"engine: github.com/reasonr-lang/reasonr-engine v0.1.0\nport: p v1\nplugins: [x]\n",
		"adapters: [x]\n",
		"engine: github.com/reasonr-lang/reasonr-engine v0.1.0\nport: p v1\nflags: [Bad-Name]\n",
	} {
		path := filepath.Join(dir, "m.yaml")
		_ = os.WriteFile(path, []byte(src), 0o644)
		if _, err := Load(path); err == nil {
			t.Errorf("%q: no error", src)
		}
	}
}

// TestCompiledOverlay: --compiled puts the programs' Go files into the
// interpreter's package of the compiler module the build resolved, by an
// overlay (compiler plan 0055).
func TestCompiledOverlay(t *testing.T) {
	compiled, build := t.TempDir(), t.TempDir()
	for _, f := range []string{"zz_c1_0000.go", "zz_c2_0000.go"} {
		if err := os.WriteFile(filepath.Join(compiled, f), []byte("package vm\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := &Manifest{Compiled: compiled}
	gocmd := func(args ...string) ([]byte, error) {
		if strings.Join(args, " ") != "list -m -f {{.Dir}} github.com/reasonr-lang/reasonr-compiler" {
			t.Fatalf("go %v", args)
		}
		return []byte("/cache/reasonr-compiler@v0.7.11\n"), nil
	}
	path, err := m.overlay(build, gocmd)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"zz_c1_0000.go", "zz_c2_0000.go"} {
		want := `"/cache/reasonr-compiler@v0.7.11/internal/runtime/vm/` + f + `":"` + filepath.Join(compiled, f) + `"`
		if !strings.Contains(string(b), want) {
			t.Errorf("overlay %s has no %s", b, want)
		}
	}
	if _, err := (&Manifest{Compiled: build}).overlay(build, gocmd); err == nil {
		t.Error("a directory without Go files is accepted")
	}
}
