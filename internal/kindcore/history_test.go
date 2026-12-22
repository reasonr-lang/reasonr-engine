package kindcore

import (
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestHistoryPage: entries keep the argument order, strings are unquoted,
// null is empty, and a longer input gives the cursor of its last kept record.
func TestHistoryPage(t *testing.T) {
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	recs := []port.EventRecord{
		{Position: 7, Seq: 2, Name: "paid", At: at, Args: []byte(`{"z":"x","amount":"10.5","card":null,"items":[1,2]}`)},
		{Position: 5, Seq: 0, Name: "placed", At: at, Args: []byte(`{}`)},
	}
	got, next, err := HistoryPage(recs, 1)
	if err != nil || len(got) != 1 || next != "7.2" {
		t.Fatalf("a page of one: %+v %q %v", got, next, err)
	}
	want := []string{"z=x", "amount=10.5", "card=", "items=[1,2]"}
	for i, a := range got[0].Args {
		if a.Name+"="+a.Value != want[i] {
			t.Errorf("argument %d: %s=%s, want %s", i, a.Name, a.Value, want[i])
		}
	}
	if _, next, _ := HistoryPage(recs, 2); next != "" {
		t.Errorf("the last page has a cursor %q", next)
	}
	c, err := ParseHistoryCursor("")
	if err != nil || c != (port.HistoryCursor{}) {
		t.Errorf("the empty cursor: %+v %v", c, err)
	}
	if c, err := ParseHistoryCursor("7.2"); err != nil || c != (port.HistoryCursor{Position: 7, Seq: 2}) || !c.Before(7, 1) || c.Before(7, 2) || !c.Before(3, 9) {
		t.Errorf("cursor 7.2: %+v %v", c, err)
	}
	// a cursor in the archived history (port.HistoryArchive): position 0
	if c, err := ParseHistoryCursor("0.3"); err != nil || c != (port.HistoryCursor{Position: 0, Seq: 3}) || !c.Before(0, 2) || c.Before(0, 3) || c.Before(1, 0) {
		t.Errorf("cursor 0.3: %+v %v", c, err)
	}
	for _, bad := range []string{"x", "0.0", "7", "7.-1", "7.x"} {
		if _, err := ParseHistoryCursor(bad); err == nil {
			t.Errorf("cursor %q is accepted", bad)
		}
	}
}
