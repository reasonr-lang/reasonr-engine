package porttest

import (
	"fmt"
	"slices"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/port"
	"github.com/reasonr-lang/reasonr-engine/port/flags"
)

// runLoadRows checks port.RowBatchReader (compiler plan 0056): the rows
// found by their identifiers, in the order asked, each as Load gives it;
// a missing row, another tenant's among them, left out.
func runLoadRows(t *testing.T, open Open) {
	s := laidOut(t, open)
	rs := s.(port.RowStore)
	br := s.(port.RowBatchReader)
	c := ctx(t)
	commit(t, rs, T1, unit(Orders, order(1, "ann", 10), order(2, "bob", 20), order(3, "ann", 30), order(5, "cid", 50)))
	commit(t, rs, T2, unit(Orders, order(6, "dan", 60)))
	got, err := br.LoadRows(c, T1, Orders, []port.Scalar{uuid(3), uuid(1), uuid(9), uuid(6), uuid(5)})
	must(t, err)
	if !sameIDs(got, uuid(3), uuid(1), uuid(5)) {
		t.Fatalf("LoadRows: ids %v, expected 3, 1, 5", ids(got))
	}
	for _, r := range got {
		if want := load(t, rs, T1, Orders, r.ID); !sameRow(r, want) {
			t.Errorf("LoadRows %v: %s v%d, Load gives %s v%d", r.ID, r.State, r.Version, want.State, want.Version)
		}
	}
	if got, err := br.LoadRows(c, T1, Orders, nil); err != nil || len(got) != 0 {
		t.Fatalf("LoadRows of none: %v, %v", got, err)
	}

	// Integer identifiers, more than a statement's parameters at once.
	var counters []port.Row
	var asked []port.Scalar
	for n := range int64(1200) {
		counters = append(counters, port.Row{ID: n + 1, State: state("counter", int(n+1))})
		asked = append(asked, 1200-n)
	}
	for part := range slices.Chunk(counters, 400) {
		commit(t, rs, T1, unit(counterTable, part...))
	}
	got, err = br.LoadRows(c, T1, counterTable, asked)
	must(t, err)
	if len(got) != 1200 || !sameScalar(got[0].ID, int64(1200)) || !sameScalar(got[1199].ID, int64(1)) {
		t.Fatalf("LoadRows of 1200 counters: %d rows, first %v", len(got), firstID(got))
	}
}

func firstID(rows []port.Row) any {
	if len(rows) == 0 {
		return nil
	}
	return rows[0].ID
}

// sameRow compares two rows as the store gives them back.
func sameRow(a, b port.Row) bool {
	return sameScalar(a.ID, b.ID) && a.Version == b.Version && sameJSON(a.State, b.State) &&
		slices.EqualFunc(a.Keys, b.Keys, sameScalar)
}

// eachFlag runs f with the framework's flags at their defaults, then once
// more for each flag declared in the binary with it set the other way (the
// conformance suites on both paths, compiler plan 0056, F1).
func eachFlag(t *testing.T, f func(t *testing.T)) {
	t.Run("defaults", f)
	for _, fl := range flags.All() {
		state := map[bool]string{true: "on", false: "off"}[!fl.Default()]
		t.Run(fmt.Sprintf("%s=%s", fl.Name, state), func(t *testing.T) {
			flags.Override(t, fl, !fl.Default())
			f(t)
		})
	}
}
