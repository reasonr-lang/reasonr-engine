package files

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/pii"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestSealing: a file put into a sensitive field is sealed with its
// subject's key in each store — the store keeps no plaintext, Open opens
// it — and reads as none once the subject is forgotten; sealing it again
// changes nothing; a restored file is in the clear; the census is the
// store's.
func TestSealing(t *testing.T) {
	for name, st := range map[string]kind.FileStore{"memory": NewMemory(), "dir": &Dir{Root: t.TempDir()}, "s3": s3Store(t)} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			keys := pii.NewMemoryKeys()
			s := Sealing{FileStore: st, Ring: pii.NewKeyring(pii.NewMemoryKMS(), keys, pii.Options{})}
			ann := port.SubjectRef{Type: "Client", ID: `"ann"`}
			f, err := s.Put(ctx, "t1", "scan.pdf", "application/pdf", "Client:ann", strings.NewReader("%PDF secret"), 100)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SealFor(ctx, "t1", f.ID, ann); err != nil {
				t.Fatal(err)
			}
			if err := s.SealFor(ctx, "t1", f.ID, ann); err != nil {
				t.Fatalf("sealed again: %v", err)
			}
			raw, _, err := st.Open(ctx, "t1", f.ID)
			if err != nil {
				t.Fatal(err)
			}
			data, _ := io.ReadAll(raw)
			raw.Close()
			if strings.Contains(string(data), "secret") {
				t.Fatalf("the store keeps the plaintext: %q", data)
			}
			if got := content(t, s, f.ID); got != "%PDF secret" {
				t.Fatalf("Open: %q", got)
			}
			if err := s.SealFor(ctx, "t1", strings.Repeat("e", 32), ann); err != nil {
				t.Fatalf("no such file: %v", err)
			}
			keys.Destroy("t1", []port.SubjectRef{ann})
			s.Ring.Forgotten("t1", []port.SubjectRef{ann})
			if _, _, err := s.Open(ctx, "t1", f.ID); !errors.Is(err, kind.ErrNoFile) {
				t.Fatalf("a forgotten subject's file: %v", err)
			}

			back := reasonr.File{ID: strings.Repeat("a", 32), Media: "text/plain", Size: 4, Name: "back.txt"}
			if err := s.Restore(ctx, "t1", back, []byte("back")); err != nil {
				t.Fatal(err)
			}
			if got := content(t, s, back.ID); got != "back" {
				t.Fatalf("a restored file: %q", got)
			}
			if got, err := s.Stat(ctx, "t1", back.ID); err != nil || got != back {
				t.Fatalf("a restored file's value: %+v %v", got, err)
			}
			if err := s.Restore(ctx, "t1", reasonr.File{ID: "../x"}, nil); err == nil {
				t.Fatal("a restored file with a bad id")
			}
			if n, err := s.Census(ctx, "t1", map[string]bool{}); err != nil || n != 1 {
				t.Fatalf("Census: %d %v", n, err)
			}
		})
	}
	// a store that neither seals nor restores
	plain := Sealing{FileStore: Test{FileStore: nil}}
	if err := plain.Restore(context.Background(), "t1", reasonr.File{}, nil); err == nil {
		t.Fatal("a store that restores no files")
	}
	if n, err := plain.Census(context.Background(), "t1", nil); n != 0 || err != nil {
		t.Fatalf("a store without a census: %d %v", n, err)
	}
}

func content(t *testing.T, s kind.FileStore, id string) string {
	t.Helper()
	r, _, err := s.Open(context.Background(), "t1", id)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, _ := io.ReadAll(r)
	return string(data)
}
