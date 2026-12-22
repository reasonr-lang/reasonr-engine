package httpapi

import (
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
)

// TestChangeSignal: a change signal is {"change": position, "types": […]}
// with the changed types, or without them (compiler plan 0027).
func TestChangeSignal(t *testing.T) {
	a := reasonr.NewArena()
	to := a.String(kind.ChangesKey)
	for _, c := range []struct {
		args reasonr.Record
		want string
	}{
		{a.Record(0, reasonr.Bigint(7), a.String("Ordering.Order"), a.String("Dispatch.Driver")), `{"change":7,"types":["Ordering.Order","Dispatch.Driver"]}`},
		{a.Record(0, reasonr.Bigint(8)), `{"change":8}`},
	} {
		got, err := AppendNotification(nil, nil, a, reasonr.Notification{Args: c.args, To: to})
		if err != nil || string(got) != c.want {
			t.Errorf("%s, %v; want %s", got, err, c.want)
		}
	}
}
