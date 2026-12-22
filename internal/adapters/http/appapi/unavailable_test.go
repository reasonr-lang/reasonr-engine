package appapi_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// The store switching over its primary (compiler plan 0046, Z4): a screen's
// data is 503 with Retry-After, which the apps repeat, not an internal
// error; another fault stays 500.
func TestUnavailable(t *testing.T) {
	e := newEnv(t)
	e.x.fail = fmt.Errorf("vm: load: %w", port.ErrUnavailable)
	if r := e.do("GET", "/app/Taxi/MyOrders", customer, ""); r.status != 503 || !strings.Contains(r.raw, `"unavailable"`) {
		t.Fatalf("unavailable: %d %s", r.status, r.raw)
	}
	e.x.fail = errors.New("a fault")
	if r := e.do("GET", "/app/Taxi/MyOrders", customer, ""); r.status != 500 {
		t.Fatalf("a fault: %d %s", r.status, r.raw)
	}
}
