package training

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/port"
)

func TestNames(t *testing.T) {
	key := Key("acme-prod", "Staff:\"a1\"")
	if len(key) != 12 || key == Key("acme-prod", "Staff:\"b2\"") || key == Key("other", "Staff:\"a1\"") {
		t.Fatalf("the keys: %s", key)
	}
	n := Name("acme-prod", key, 20261222)
	home, k, day, ok := Parse(n)
	if !ok || home != "acme-prod" || k != key || day != 20261222 {
		t.Fatalf("%s: %s %s %d %v", n, home, k, day, ok)
	}
	for _, bad := range []port.Tenant{"default", "training-x", "training-acme-123-20261222", "training-acme-" + port.Tenant(key) + "-2026"} {
		if Is(bad) {
			t.Errorf("a training tenant: %s", bad)
		}
	}
	if !Admits("acme-prod", "Staff:\"a1\"", n) || Admits("acme-prod", "Staff:\"b2\"", n) || Admits("other", "Staff:\"a1\"", n) || Admits("acme-prod", "", n) {
		t.Error("admits another person")
	}
}

func TestDay(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		now  string
		want int
	}{
		{"2026-12-22T02:59:00Z", 20261221}, // 03:59 in Berlin: the day before until 04:00
		{"2026-12-22T03:00:00Z", 20261222},
		{"2026-12-22T23:30:00Z", 20261222}, // 00:30 the next day in Berlin
	} {
		if got := Day(at(c.now), 4*time.Hour, berlin); got != c.want {
			t.Errorf("%s: %d, want %d", c.now, got, c.want)
		}
	}
}

// TestEnsure: a person's tenant is filled once a day — at once for two
// calls —, made new the next day with the day before's dropped, and a
// fill that failed is tried again from none.
func TestEnsure(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var fills atomic.Int32
	dropped := map[port.Tenant]int{}
	fail := false
	coord := memory.NewCoordinator()
	ts := &Tenants{Reset: 4 * time.Hour, Zone: time.UTC, Coord: func() port.Coordinator { return coord }, Holder: "p1",
		Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		Fill: func(_ context.Context, home, tenant port.Tenant, scenario string) error {
			if fail {
				return errors.New("the demo failed")
			}
			fills.Add(1)
			time.Sleep(20 * time.Millisecond)
			return nil
		},
		Drop: func(_ context.Context, tenant port.Tenant) error {
			mu.Lock()
			defer mu.Unlock()
			dropped[tenant]++
			return nil
		},
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	got := make([]port.Tenant, 2)
	for i := range got {
		wg.Go(func() {
			var err error
			if got[i], err = ts.Ensure(ctx, "office", "Staff:1", ""); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got[0] != got[1] || fills.Load() != 1 {
		t.Fatalf("two calls: %v, %d fills", got, fills.Load())
	}
	first := got[0]
	mu.Lock()
	now = now.Add(24 * time.Hour)
	mu.Unlock()
	next, err := ts.Ensure(ctx, "office", "Staff:1", "")
	if err != nil || next == first || fills.Load() != 2 || dropped[first] != 2 { // before its fill, then the next day
		t.Fatalf("the next day: %s %v, %d fills, the day before dropped %d", next, err, fills.Load(), dropped[first])
	}
	mu.Lock()
	now = now.Add(24 * time.Hour)
	mu.Unlock()
	fail = true
	if _, err := ts.Ensure(ctx, "office", "Staff:1", ""); err == nil {
		t.Fatal("a failed fill gives a tenant")
	}
	fail = false
	third, err := ts.Ensure(ctx, "office", "Staff:1", "")
	if err != nil || fills.Load() != 3 || dropped[third] != 2 {
		t.Fatalf("after a failed fill: %v, %d fills, dropped %d", err, fills.Load(), dropped[third])
	}
	if _, err := ts.Ensure(ctx, third, "Staff:1", ""); err == nil {
		t.Error("a training tenant's own training tenant")
	}
}
