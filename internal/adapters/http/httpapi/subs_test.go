package httpapi

import (
	"testing"
	"time"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
)

type fakeSub struct{ ch chan kind.Delivery }

func (s *fakeSub) C() <-chan kind.Delivery { return s.ch }
func (s *fakeSub) Close() error {
	defer func() { _ = recover() }() // closing twice is allowed
	close(s.ch)
	return nil
}

// TestMerge: a merged subscription delivers from every part and closes
// when they all close.
func TestMerge(t *testing.T) {
	a, b := &fakeSub{ch: make(chan kind.Delivery, 1)}, &fakeSub{ch: make(chan kind.Delivery, 1)}
	m := merge([]kind.Subscription{a, b})
	a.ch <- kind.Delivery{}
	b.ch <- kind.Delivery{}
	for i := range 2 {
		select {
		case <-m.C():
		case <-time.After(time.Second):
			t.Fatalf("delivery %d is missing", i)
		}
	}
	_ = m.Close()
	select {
	case _, ok := <-m.C():
		if ok {
			t.Fatal("a delivery after Close")
		}
	case <-time.After(time.Second):
		t.Fatal("the merged channel does not close")
	}
	if rolesKey([]string{"b", "a"}) != "a,b" {
		t.Fatal("rolesKey is not sorted")
	}
}
