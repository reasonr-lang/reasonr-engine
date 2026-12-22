package memory_test

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/pii"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
)

// stateOf runs the acceptance tests of a model on memory stores and
// returns the stores they left, with their catalogs.
func statesOf(t *testing.T, dir, ext string) ([]*memory.Store, []kind.Catalog) {
	t.Helper()
	m, err := reasonr.Build(testmodels.Dir(dir), reasonr.Options{Extension: ext, Test: true})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var stores []*memory.Store
	var cats []kind.Catalog
	rep, err := testrun.Run(context.Background(), m, testrun.Options{Backend: func(c kind.Catalog) memory.Backend {
		s := memory.NewStoreKMS(c, pii.NewMemoryKMS())
		mu.Lock()
		stores, cats = append(stores, s), append(cats, c)
		mu.Unlock()
		return s
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Tests) == 0 || rep.Failed() > 0 {
		var b strings.Builder
		_ = testrun.WriteText(&b, rep, true)
		t.Fatalf("%d tests, %d failed\n%s", len(rep.Tests), rep.Failed(), b.String())
	}
	return stores, cats
}

// TestSnapshots: the state the acceptance tests of the engine's models
// leave — rows and their events, timers, external requests, the outbox,
// kept responses, sealed personal data — is restored from its snapshot
// into an empty store as it was: the same digest, the same snapshot again.
func TestSnapshots(t *testing.T) {
	for _, c := range []struct{ dir, ext string }{{"taxi", ""}, {"taxi", "acme"}, {"bank", ""}, {"timerprepare", ""}, {"machines", ""}, {"history", ""}, {"files", ""}, {"zones", ""}} {
		t.Run(c.dir+c.ext, func(t *testing.T) {
			stores, cats := statesOf(t, c.dir, c.ext)
			busy := 0
			for i, s := range stores {
				var snap bytes.Buffer
				if err := s.Snapshot(&snap); err != nil {
					t.Fatal(err)
				}
				back := memory.NewStore(cats[i])
				if err := back.Restore(bytes.NewReader(snap.Bytes())); err != nil {
					t.Fatalf("Restore: %v", err)
				}
				if back.Digest() != s.Digest() {
					t.Fatalf("store %d: the digest after a restore differs", i)
				}
				var again bytes.Buffer
				if err := back.Snapshot(&again); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(again.Bytes(), snap.Bytes()) {
					t.Fatalf("store %d: the snapshot of the restored store differs", i)
				}
				if back.Position() != s.Position() {
					t.Fatalf("store %d: position %d, restored %d", i, s.Position(), back.Position())
				}
				if s.Position() > 0 {
					busy++
				}
				// A cut snapshot is refused, the store left as it was.
				if snap.Len() > 8 {
					cut := memory.NewStore(cats[i])
					if err := cut.Restore(bytes.NewReader(snap.Bytes()[:snap.Len()/2])); err == nil {
						t.Fatalf("store %d: a cut snapshot restored", i)
					}
				}
			}
			if busy == 0 {
				t.Fatal("no test left a state")
			}
		})
	}
}

// restore puts the state of from into the empty store to.
func restore(t *testing.T, from, to *memory.Store) {
	t.Helper()
	var snap bytes.Buffer
	if err := from.Snapshot(&snap); err != nil {
		t.Fatal(err)
	}
	if err := to.Restore(&snap); err != nil {
		t.Fatal(err)
	}
}

// TestDigest: two stores that ran the same units have one digest; another
// unit changes it.
func TestDigest(t *testing.T) {
	stores, _ := statesOf(t, "bank", "")
	seen := map[uint64]bool{}
	for _, s := range stores {
		seen[s.Digest()] = true
	}
	if len(seen) < 2 {
		t.Fatalf("the tests' different states have %d digests", len(seen))
	}
	if a, b := memory.NewStore(nil), memory.NewStore(nil); a.Digest() != b.Digest() {
		t.Fatal("two empty stores differ")
	}
}
