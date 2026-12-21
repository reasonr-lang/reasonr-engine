package appapi

import (
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// TestTourReceipt: a tour receipt names one of the app's tours and a step
// of it, or its end (compiler plan 0059): the labels stay the model's.
func TestTourReceipt(t *testing.T) {
	ui := &reasonr.UI{Tours: []reasonr.UITour{{Name: "FirstLook", App: "Office", Steps: make([]reasonr.UITourStep, 3)}}}
	for name, want := range map[string]bool{"FirstLook#1": true, "FirstLook#3": true, "FirstLook#done": true, "FirstLook#skipped": true,
		"FirstLook#4": false, "FirstLook#0": false, "FirstLook": false, "Other#1": false} {
		if got := tourReceipt(ui, "Office", name); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if tourReceipt(ui, "Dispatch", "FirstLook#1") {
		t.Error("another app's tour")
	}
}
