package files

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestStores: put, stat and open by tenant; another tenant, a bad id and a
// file over the limit are refused.
func TestStores(t *testing.T) {
	for name, s := range map[string]kind.FileStore{"memory": NewMemory(), "dir": &Dir{Root: t.TempDir()}, "s3": s3Store(t)} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f, err := s.Put(ctx, "t1", "a.txt", "text/plain", "Staff:s1", strings.NewReader("hello"), 10)
			if err != nil || f.Size != 5 || f.Name != "a.txt" {
				t.Fatalf("Put: %+v %v", f, err)
			}
			got, err := s.Stat(ctx, "t1", f.ID)
			if err != nil || got != f {
				t.Fatalf("Stat: %+v %v", got, err)
			}
			r, _, err := s.Open(ctx, "t1", f.ID)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(r)
			_ = r.Close()
			if string(b) != "hello" {
				t.Fatalf("Open: %q", b)
			}
			for _, c := range []struct {
				tenant port.Tenant
				id     string
			}{{"t2", f.ID}, {"t1", "../../etc/passwd"}, {"t1", "ffffffffffffffffffffffffffffffff"}} {
				if _, err := s.Stat(ctx, c.tenant, c.id); !errors.Is(err, kind.ErrNoFile) {
					t.Errorf("Stat(%s, %s): %v", c.tenant, c.id, err)
				}
			}
			if _, err := s.Put(ctx, "t1", "b.txt", "text/plain", "Staff:s1", strings.NewReader("too long text"), 5); !errors.Is(err, kind.ErrFileTooLarge) {
				t.Errorf("a large file: %v", err)
			}
			// The owner is kept; a file a command took survives the sweep,
			// another upload of the time before is gone.
			if o, err := s.Owner(ctx, "t1", f.ID); err != nil || o != "Staff:s1" {
				t.Fatalf("Owner: %q %v", o, err)
			}
			loose, _ := s.Put(ctx, "t1", "c.txt", "text/plain", "Staff:s1", strings.NewReader("x"), 10)
			if err := s.Attach(ctx, "t1", []string{f.ID}); err != nil {
				t.Fatal(err)
			}
			if n, err := s.Sweep(ctx, time.Now().Add(-time.Hour)); err != nil || n != 0 {
				t.Fatalf("a sweep of older uploads: %d %v", n, err)
			}
			if n, err := s.Sweep(ctx, time.Now().Add(time.Minute)); err != nil || n != 1 {
				t.Fatalf("Sweep: %d %v", n, err)
			}
			if _, err := s.Stat(ctx, "t1", loose.ID); !errors.Is(err, kind.ErrNoFile) {
				t.Errorf("a swept upload: %v", err)
			}
			if _, err := s.Stat(ctx, "t1", f.ID); err != nil {
				t.Errorf("an attached file was swept: %v", err)
			}
			checkCensus(t, s, "t1")
		})
	}
}

// checkCensus: a taken file no row references is released and swept a
// grace period later; one a row references again is taken again first
// (plan 0049).
func checkCensus(t *testing.T, s kind.FileStore, tenant port.Tenant) {
	t.Helper()
	ctx := context.Background()
	c := s.(kind.FileCensus)
	kept, _ := s.Put(ctx, tenant, "kept.txt", "text/plain", "u1", strings.NewReader("k"), 10)
	gone, _ := s.Put(ctx, tenant, "gone.txt", "text/plain", "u1", strings.NewReader("g"), 10)
	back, _ := s.Put(ctx, tenant, "back.txt", "text/plain", "u1", strings.NewReader("b"), 10)
	if err := s.Attach(ctx, tenant, []string{kept.ID, gone.ID, back.ID}); err != nil {
		t.Fatal(err)
	}
	refs := map[string]bool{kept.ID: true}
	if n, err := c.Census(ctx, tenant, refs); err != nil || n < 2 {
		t.Fatalf("Census: %d %v", n, err)
	}
	// Within the grace period a released file stays.
	if n, err := s.Sweep(ctx, time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("a sweep within the grace: %d %v", n, err)
	}
	refs[back.ID] = true
	if n, err := c.Census(ctx, tenant, refs); err != nil || n != 0 {
		t.Fatalf("Census again: %d %v", n, err)
	}
	if n, err := s.Sweep(ctx, time.Now().Add(time.Minute)); err != nil || n < 1 {
		t.Fatalf("Sweep: %d %v", n, err)
	}
	if _, err := s.Stat(ctx, tenant, gone.ID); !errors.Is(err, kind.ErrNoFile) {
		t.Errorf("a file no row references: %v", err)
	}
	for _, f := range []string{kept.ID, back.ID} {
		if _, err := s.Stat(ctx, tenant, f); err != nil {
			t.Errorf("a referenced file was swept: %v", err)
		}
	}
}

// TestTestFiles: a test mode store knows a test's file by its id and says
// so; another unknown file is none.
func TestTestFiles(t *testing.T) {
	s := Test{FileStore: NewMemory()}
	if _, err := s.Stat(context.Background(), port.DefaultTenant, "test-license.jpg"); !errors.Is(err, kind.ErrTestFile) {
		t.Fatalf("a test's file: %v", err)
	}
	if _, err := s.Stat(context.Background(), port.DefaultTenant, "ffff"); !errors.Is(err, kind.ErrNoFile) {
		t.Fatalf("an unknown file: %v", err)
	}
	// A test's file opens as a stand-in: an image with its name, or text.
	r, f, err := s.Open(context.Background(), port.DefaultTenant, "test-license.jpg")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(r)
	if f.Media != "image/svg+xml" || f.Name != "license.jpg" || f.Size != int64(len(data)) || !strings.Contains(string(data), ">license.jpg<") {
		t.Fatalf("an image stand-in: %+v %s", f, data)
	}
	if _, f, err = s.Open(context.Background(), port.DefaultTenant, "test-papers.pdf"); err != nil || !strings.HasPrefix(f.Media, "text/plain") {
		t.Fatalf("a document stand-in: %+v %v", f, err)
	}
	if _, _, err := s.Open(context.Background(), port.DefaultTenant, "ffff"); !errors.Is(err, kind.ErrNoFile) {
		t.Fatalf("an unknown file opens: %v", err)
	}
}
