package files

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
)

// s3Store is the store of the S3-compatible service in REASONR_TEST_S3
// (endpoint|access key|secret key, RustFS in CI), with a bucket of its own;
// without it, of a fake service in the test's process.
func s3Store(t *testing.T) *S3 {
	t.Helper()
	cfg := os.Getenv("REASONR_TEST_S3")
	if cfg == "" {
		f, srv := newFakeS3(t)
		cfg = srv.URL + "|" + f.access + "|" + f.secret
	}
	p := strings.Split(cfg, "|")
	if len(p) != 3 {
		t.Fatalf("REASONR_TEST_S3: endpoint|access key|secret key, not %q", cfg)
	}
	s := &S3{Endpoint: p[0], Region: "us-east-1", Bucket: "reasonr-test-" + newID()[:12], AccessKey: p[1], SecretKey: p[2], PathStyle: true}
	if err := s.MakeBucket(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.MakeBucket(context.Background()); err != nil {
		t.Fatalf("the bucket again: %v", err)
	}
	return s
}

// TestS3: the store keeps a file and its owner, serves its content, says
// when there is none, and sweeps the uploads no command took; the
// signatures are checked by the service itself.
func TestS3(t *testing.T) {
	s := s3Store(t)
	ctx := context.Background()
	f, err := s.Put(ctx, "acme", "licence.jpg", "image/jpeg", "u1", bytes.NewReader([]byte("JPEG…")), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Stat(ctx, "acme", f.ID); err != nil || got != f {
		t.Fatalf("stat: %+v %v", got, err)
	}
	if o, err := s.Owner(ctx, "acme", f.ID); err != nil || o != "u1" {
		t.Fatalf("owner: %q %v", o, err)
	}
	r, got, err := s.Open(ctx, "acme", f.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(r)
	r.Close()
	if string(data) != "JPEG…" || got.Name != "licence.jpg" {
		t.Fatalf("open: %q %+v", data, got)
	}
	if _, err := s.Stat(ctx, "other", f.ID); !errors.Is(err, kind.ErrNoFile) {
		t.Fatalf("another tenant: %v", err)
	}
	if _, err := s.Put(ctx, "acme", "big", "", "u1", bytes.NewReader(make([]byte, 11)), 10); !errors.Is(err, kind.ErrFileTooLarge) {
		t.Fatalf("too large: %v", err)
	}
	g, _ := s.Put(ctx, "acme", "left.txt", "text/plain", "u1", strings.NewReader("x"), 10)
	if err := s.Attach(ctx, "acme", []string{f.ID}); err != nil {
		t.Fatal(err)
	}
	n, err := s.Sweep(ctx, time.Now().Add(time.Minute))
	if err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	if _, err := s.Stat(ctx, "acme", g.ID); !errors.Is(err, kind.ErrNoFile) {
		t.Fatalf("the swept upload: %v", err)
	}
	if _, err := s.Stat(ctx, "acme", f.ID); err != nil {
		t.Fatalf("the attached file: %v", err)
	}
	checkCensus(t, s, "acme")
	bad := *s
	bad.SecretKey = "wrong"
	if _, err := bad.Stat(ctx, "acme", f.ID); err == nil || errors.Is(err, kind.ErrNoFile) {
		t.Fatalf("a wrong signature: %v", err)
	}
}
