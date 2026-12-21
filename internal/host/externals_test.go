package host

import (
	"context"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// countingQuerier answers every external query with an empty list.
type countingQuerier struct{ n int }

func (q *countingQuerier) Send(context.Context, *kind.LeasedRequest) error { return nil }
func (q *countingQuerier) Query(_ context.Context, _ port.Tenant, _ *reasonr.Schema, a *reasonr.Arena, _ reasonr.TypeRef, _ reasonr.MethodRef, _ reasonr.Record) (reasonr.Value, error) {
	q.n++
	return a.End(reasonr.KindList, 0, a.Mark()), nil
}

// TestExternalsCache: an @cache query is asked once per tenant and
// arguments while the answer is fresh (compiler plan 0026).
func TestExternalsCache(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("externals"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := m.Schema()
	geo := s.Lookup("Geocoder")
	q := &countingQuerier{}
	x := newExternals(q, nil)
	a := reasonr.NewArena()
	ask := func(tenant port.Tenant, text string) {
		t.Helper()
		if _, err := x.ExternalQuery(context.Background(), tenant, s, a, geo.Ref, geo.Method("suggest").Ref, a.Record(0, a.String(text))); err != nil {
			t.Fatal(err)
		}
	}
	ask("t1", "6th")
	ask("t1", "6th")
	if q.n != 1 {
		t.Fatalf("%d calls for one question, want 1", q.n)
	}
	ask("t2", "6th")
	ask("t1", "7th")
	if q.n != 3 {
		t.Fatalf("%d calls, want 3: another tenant and other arguments are asked again", q.n)
	}
}
