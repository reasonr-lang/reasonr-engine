package host

import (
	"context"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// keeping records the tenants of the units a store is given.
type keeping struct {
	kind.Analytics
	tenants []port.Tenant
}

func (k *keeping) AppendRows(_ context.Context, units []kind.CommittedUnit) error {
	for _, u := range units {
		k.tenants = append(k.tenants, u.Tenant)
	}
	return nil
}

func (k *keeping) Aggregate(context.Context, port.Tenant, *reasonr.Arena, *reasonr.AggSpec) (reasonr.AggRows, error) {
	k.tenants = append(k.tenants, "read")
	return reasonr.AggRows{}, nil
}

// TestTenantAnalytics: a tenant placed apart has its units and its searches
// in its own store; the others in the shared one.
func TestTenantAnalytics(t *testing.T) {
	shared, own := &keeping{}, &keeping{}
	x := &tenantAnalytics{def: shared, by: map[port.Tenant]kind.Analytics{"acme": own}}
	units := []kind.CommittedUnit{{Tenant: "a", Position: 1}, {Tenant: "acme", Position: 2}, {Tenant: "b", Position: 3}, {Tenant: "acme", Position: 4}}
	if err := x.AppendRows(context.Background(), units); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Aggregate(context.Background(), "acme", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := len(shared.tenants); got != 2 || shared.tenants[0] != "a" || shared.tenants[1] != "b" {
		t.Errorf("the shared store: %v", shared.tenants)
	}
	if got := own.tenants; len(got) != 3 || got[0] != "acme" || got[1] != "acme" || got[2] != "read" {
		t.Errorf("acme's store: %v", got)
	}
	if x.ForTenant("acme") != own || x.ForTenant("z") != shared {
		t.Error("ForTenant")
	}
}
