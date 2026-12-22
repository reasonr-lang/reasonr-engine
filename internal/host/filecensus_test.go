package host_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/files"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestFileCensus: a file a row references stays taken; replaced by another,
// it is released, and a census after a row takes it again keeps it
// (compiler plan 0049).
func TestFileCensus(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("files"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p := kernel.NewPrograms()
	p.Set(port.DefaultTenant, m)
	e, err := build(t, "stores:\n  main: { type: memory }\nstate: main\n", p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()
	s := m.Schema()
	driver := s.Lookup("Driver")
	put := func(name string) reasonr.File {
		f, err := e.Files.Put(ctx, port.DefaultTenant, name, "image/png", " role=admin", strings.NewReader("\x89PNG"), 100)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	id, _ := e.Executor.(kind.Kernel).NewID(ctx, port.DefaultTenant, driver.Ref)
	upload := func(f reasonr.File) {
		t.Helper()
		a := reasonr.NewArena()
		res, err := e.Executor.(kind.Kernel).Command(ctx, &kind.CommandRequest{Tenant: port.DefaultTenant, Call: reasonr.CommandCall{
			Entity: driver.Ref, ID: id, Command: driver.Method("Upload").Ref, Arena: a,
			Args:   a.Record(0, a.String(reasonr.FileValue(f.ID, f.Media, f.Size, f.Name))),
			Caller: reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"admin"}},
		}})
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("Upload: %v %v", err, res.Errors)
		}
		res.Release()
	}
	first, second := put("a.png"), put("b.png")
	upload(first)
	if n, err := e.CensusFiles(ctx); err != nil || n != 0 {
		t.Fatalf("a census of a referenced file: %d %v", n, err)
	}
	upload(second)
	if n, err := e.CensusFiles(ctx); err != nil || n != 1 {
		t.Fatalf("a census of a replaced file: %d %v", n, err)
	}
	n, err := e.Files.Sweep(ctx, time.Now().Add(time.Minute))
	if err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	if _, err := e.Files.Stat(ctx, port.DefaultTenant, first.ID); !errors.Is(err, kind.ErrNoFile) {
		t.Fatalf("the replaced file: %v", err)
	}
	if _, err := e.Files.Stat(ctx, port.DefaultTenant, second.ID); err != nil {
		t.Fatalf("the referenced file: %v", err)
	}
}

// TestSealedFiles: a file a command puts into a sensitive field is sealed
// with its subject's key in the file store — it opens as it was — and
// forget makes it none (compiler plan 0049, D5).
func TestSealedFiles(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("files"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p := kernel.NewPrograms()
	p.Set(port.DefaultTenant, m)
	e, err := build(t, "stores:\n  main: { type: memory }\nstate: main\n", p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()
	s := m.Schema()
	driver := s.Lookup("Driver")
	k := e.Executor.(kind.Kernel)
	id, _ := k.NewID(ctx, port.DefaultTenant, driver.Ref)
	run := func(cmd string, args ...func(a *reasonr.Arena) reasonr.Value) {
		t.Helper()
		a := reasonr.NewArena()
		vals := make([]reasonr.Value, len(args))
		for i, f := range args {
			vals[i] = f(a)
		}
		res, err := k.Command(ctx, &kind.CommandRequest{Tenant: port.DefaultTenant, Call: reasonr.CommandCall{
			Entity: driver.Ref, ID: id, Command: driver.Method(cmd).Ref, Arena: a, Args: a.Record(0, vals...),
			Caller: reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"admin"}},
		}})
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("%s: %v %v", cmd, err, res.Errors)
		}
		res.Release()
	}
	read := func(store kind.FileStore, fid string) (string, error) {
		r, _, err := store.Open(ctx, port.DefaultTenant, fid)
		if err != nil {
			return "", err
		}
		defer r.Close()
		b, err := io.ReadAll(r)
		return string(b), err
	}
	photo, err := e.Files.Put(ctx, port.DefaultTenant, "id.jpg", "image/jpeg", " role=admin", strings.NewReader("SECRET PHOTO"), 100)
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := e.Files.Put(ctx, port.DefaultTenant, "lic.jpg", "image/jpeg", " role=admin", strings.NewReader("OPEN PHOTO"), 100)
	value := func(f reasonr.File) func(a *reasonr.Arena) reasonr.Value {
		return func(a *reasonr.Arena) reasonr.Value {
			return a.String(reasonr.FileValue(f.ID, f.Media, f.Size, f.Name))
		}
	}
	licence, _ := e.Files.Put(ctx, port.DefaultTenant, "licence.jpg", "image/jpeg", " role=admin", strings.NewReader("SECRET LICENCE"), 100)
	run("SetIDPhoto", value(photo))
	run("Upload", value(plain))
	run("SetLicence", func(a *reasonr.Arena) reasonr.Value { return a.String("L-1") }, value(licence))
	under := e.Files.(files.Sealing).FileStore
	if raw, err := read(under, photo.ID); err != nil || strings.Contains(raw, "SECRET") {
		t.Fatalf("the sensitive file in the store: %q %v", raw, err)
	}
	if raw, err := read(under, licence.ID); err != nil || strings.Contains(raw, "SECRET") {
		t.Fatalf("a sensitive value's file in the store: %q %v", raw, err)
	}
	if raw, _ := read(under, plain.ID); raw != "OPEN PHOTO" {
		t.Fatalf("a file of a field that is not sensitive: %q", raw)
	}
	if got, err := read(e.Files, photo.ID); err != nil || got != "SECRET PHOTO" {
		t.Fatalf("the sealed file opened: %q %v", got, err)
	}
	run("Forget")
	for _, f := range []string{photo.ID, licence.ID} {
		if _, err := read(e.Files, f); !errors.Is(err, kind.ErrNoFile) {
			t.Fatalf("a forgotten subject's file: %v", err)
		}
	}
	if got, _ := read(e.Files, plain.ID); got != "OPEN PHOTO" {
		t.Fatalf("the other file after forget: %q", got)
	}
}
