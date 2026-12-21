package dispatch

import (
	"errors"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// A unit of a tenant this process deleted is passed by; one of a tenant
// it does not know waits (another release knows it, compiler plan 0046)
// until UnknownTenantWait passes.
func TestUnknownTenant(t *testing.T) {
	programs := kernel.NewPrograms()
	programs.Set("gone", nil)
	programs.Remove("gone")
	if _, err := programs.Schema("gone"); !deleted(err) || !errors.Is(err, port.ErrDeletedTenant) {
		t.Fatalf("a deleted tenant: %v", err)
	}
	_, err := programs.Schema("new")
	if !errors.Is(err, port.ErrUnknownTenant) || errors.Is(err, port.ErrDeletedTenant) {
		t.Fatalf("an unknown tenant: %v", err)
	}
	defer func(w time.Duration) { UnknownTenantWait = w }(UnknownTenantWait)
	UnknownTenantWait = 50 * time.Millisecond
	if deleted(err) {
		t.Fatal("a unit of an unknown tenant is passed by at once")
	}
	time.Sleep(60 * time.Millisecond)
	if !deleted(err) {
		t.Fatal("a unit of an unknown tenant waits after UnknownTenantWait")
	}
}

// Test mode adopts another process's test tenants with its own model.
func TestAdopt(t *testing.T) {
	programs := kernel.NewPrograms()
	var model reasonr.Interpreter = adopted{}
	programs.Adopt = func(t port.Tenant) reasonr.Interpreter {
		if t == "test-1" {
			return model
		}
		return nil
	}
	if got, err := programs.Interpreter("test-1"); err != nil || got != model {
		t.Fatalf("adopted: %v %v", got, err)
	}
	if _, err := programs.Interpreter("prod"); !errors.Is(err, port.ErrUnknownTenant) {
		t.Fatalf("not adopted: %v", err)
	}
	programs.Remove("test-1")
	if _, err := programs.Interpreter("test-1"); !errors.Is(err, port.ErrDeletedTenant) {
		t.Fatalf("a removed tenant is adopted again: %v", err)
	}
}

type adopted struct{ reasonr.Interpreter }
