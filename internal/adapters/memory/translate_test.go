package memory_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// switchable is a catalog whose tenant's schema the test changes.
type switchable struct{ sc *reasonr.Schema }

func (c *switchable) Schema(port.Tenant) (*reasonr.Schema, error) { return c.sc, nil }

// modelWith builds a test model with its files changed by edit.
func modelWith(t *testing.T, name string, edit func(string) string) *reasonr.Schema {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(testmodels.Dir(name))); err != nil {
		t.Fatal(err)
	}
	// the published API versions hold the names: a new program, not a release
	if err := os.RemoveAll(filepath.Join(dir, "api")); err != nil {
		t.Fatal(err)
	}
	var files []string
	_ = filepath.WalkDir(dir, func(p string, _ os.DirEntry, _ error) error {
		if strings.HasSuffix(p, ".rr") {
			files = append(files, p)
		}
		return nil
	})
	for _, file := range files {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(edit(string(src))), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m, err := reasonr.Build(dir, reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	return m.Schema()
}

// TestTranslate: a running tenant's state goes into the numbers of a new
// program by name — rows, events, timers, requests, the outbox — and back
// unchanged; a program without a type the state has is refused and the
// state stays as it was.
func TestTranslate(t *testing.T) {
	stores, cats := statesOf(t, "bank", "")
	// A type before the others: every type's number moves.
	moved := modelWith(t, "bank", func(s string) string {
		if !strings.Contains(s, "role compliance") {
			return s
		}
		return strings.Replace(s, "role compliance", "role compliance\n\naggregate Audit\n  id uuid\n  note string\n\n  @mcp(hidden)\n  command(compliance) Write(text string)\n    written(text: text)\n\n  event written(text string)\n    note = text\n", 1)
	})
	translated := 0
	for i, s := range stores {
		if s.Position() == 0 {
			continue
		}
		v1, err := cats[i].Schema(memory.Tenant)
		if err != nil {
			t.Fatal(err)
		}
		cat := &switchable{sc: v1}
		st := memory.NewStore(cat)
		restore(t, s, st)
		before := st.Digest()
		cat.sc = moved
		if err := st.Translate(memory.Tenant, reasonr.NewTranslator(v1, moved)); err != nil {
			t.Fatalf("store %d: v1 → v2: %v", i, err)
		}
		if st.Digest() == before {
			t.Fatalf("store %d: the numbers did not move", i)
		}
		again := memory.NewStore(&switchable{sc: moved})
		restore(t, st, again) // the translated state is a state of the new program
		cat.sc = v1
		if err := st.Translate(memory.Tenant, reasonr.NewTranslator(moved, v1)); err != nil {
			t.Fatalf("store %d: v2 → v1: %v", i, err)
		}
		if st.Digest() != before {
			t.Fatalf("store %d: back in v1's numbers, the state differs", i)
		}
		translated++
	}
	if translated == 0 {
		t.Fatal("no state translated")
	}

	translateTimers(t)

	// A program without Account (it became Wallet): refused, the state as
	// it was.
	gone := modelWith(t, "bank", func(s string) string { return regexp.MustCompile(`\bAccount\b`).ReplaceAllString(s, "Wallet") })
	for i, s := range stores {
		if s.Position() < 3 {
			continue
		}
		v1, _ := cats[i].Schema(memory.Tenant)
		cat := &switchable{sc: v1}
		st := memory.NewStore(cat)
		restore(t, s, st)
		before := st.Digest()
		cat.sc = gone
		if err := st.Translate(memory.Tenant, reasonr.NewTranslator(v1, gone)); err == nil {
			t.Fatalf("store %d: a program without Account took its rows", i)
		}
		if st.Digest() != before {
			t.Fatalf("store %d: a refused translation changed the state", i)
		}
		return
	}
	t.Fatal("no state with accounts")
}

// translateTimers: a tenant's timers and their arguments go into the new
// program's numbers and back.
func translateTimers(t *testing.T) {
	stores, cats := statesOf(t, "timerprepare", "")
	moved := modelWith(t, "timerprepare", func(s string) string {
		return strings.Replace(s, "role clerk\n", "role clerk\n\naggregate Audit\n  id uuid\n  note string\n", 1)
	})
	for i, s := range stores {
		if s.Position() == 0 {
			continue
		}
		v1, _ := cats[i].Schema(memory.Tenant)
		cat := &switchable{sc: v1}
		st := memory.NewStore(cat)
		restore(t, s, st)
		before := st.Digest()
		cat.sc = moved
		if err := st.Translate(memory.Tenant, reasonr.NewTranslator(v1, moved)); err != nil {
			t.Fatalf("timers: v1 → v2: %v", err)
		}
		cat.sc = v1
		if err := st.Translate(memory.Tenant, reasonr.NewTranslator(moved, v1)); err != nil || st.Digest() != before {
			t.Fatalf("timers: back: %v", err)
		}
	}
}
