package appapi

import (
	"slices"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// TestGrantable: the manifest offers ScopeInput the scopes a role may
// grant: not the defaults, once each though several actor types have them.
func TestGrantable(t *testing.T) {
	got := grantable([]reasonr.ScopeInfo{
		{Name: "Drivers.BaseDrivers"},
		{Name: "Corporate.OwnAccount", Default: true},
		{Name: "Drivers.AllDrivers"},
		{Name: "Drivers.BaseDrivers"},
	})
	if want := []string{"Drivers.AllDrivers", "Drivers.BaseDrivers"}; !slices.Equal(got, want) {
		t.Fatalf("grantable: %v, want %v", got, want)
	}
}
