package memory

import (
	"context"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestExternalUnavailable: without a fake and without an integration, a
// query that calls an external query fails with unavailable(system)
// (compiler plan 0026).
func TestExternalUnavailable(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("externals"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	e := New(m, Options{Now: time.Now().UTC()})
	s := m.Schema()
	b := s.Lookup("Booking")
	a := reasonr.NewArena()
	out, err := e.Query(context.Background(), reasonr.QueryCall{Type: b.Ref, Query: b.Method("Suggest").Ref,
		Args: a.Record(0, a.String("6th")), Arena: a, Caller: reasonr.Caller{Kind: reasonr.CallerUser, Roles: []string{"clerk"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if len(out.Errors) != 1 || out.Errors[0].Name != "unavailable" {
		t.Fatalf("errors %v, want unavailable", out.Errors)
	}
	if sys := out.Arena.Text(out.Arena.Fields(out.Errors[0].Args)[0]); sys != "Geocoder" {
		t.Fatalf("unavailable(%q), want Geocoder", sys)
	}
}
