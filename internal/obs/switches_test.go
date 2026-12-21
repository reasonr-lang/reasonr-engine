package obs

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

type store struct {
	list []port.TelemetrySwitch
	log  []port.TelemetryChange
}

func (s *store) TelemetrySwitches(context.Context) ([]port.TelemetrySwitch, error) {
	return s.list, nil
}
func (s *store) ChangeTelemetry(_ context.Context, c port.TelemetryChange) error {
	s.list, s.log = Apply(s.list, c), append(s.log, c)
	return nil
}
func (s *store) TelemetryLog(context.Context) ([]port.TelemetryChange, error) { return s.log, nil }

// TestSwitches: the narrowest scope wins, an expired switch is ignored,
// the defaults stand without a switch.
func TestSwitches(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	st := &store{}
	set := func(key, value string, sc port.TelemetryScope, exp time.Time) {
		_ = st.ChangeTelemetry(context.Background(), port.TelemetryChange{TelemetrySwitch: port.TelemetrySwitch{Key: key, Value: value, Scope: sc, Expires: exp}})
	}
	set(KeyLogsLevel, "warn", port.TelemetryScope{}, time.Time{})
	set(KeyLogsLevel, "info", port.TelemetryScope{Tenant: "lonestar"}, now.Add(time.Hour))
	set(KeyLogsLevel, "error", port.TelemetryScope{Context: "Booking"}, time.Time{})
	set(KeyLogsLevel, "debug", port.TelemetryScope{Tenant: "lonestar", Method: "Booking.Ride.Book"}, now.Add(time.Hour))
	set(KeyLogsLevel, "debug", port.TelemetryScope{Tenant: "other"}, now.Add(-time.Second)) // expired
	set(KeyTracesSample, "100%", port.TelemetryScope{Tenant: "lonestar"}, now.Add(30*time.Minute))
	sw := NewSwitches(st, "critical", 0)
	sw.Now = func() time.Time { return now }
	if err := sw.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		call Call
		want string
	}{
		{Call{}, "warn"},
		{Call{Tenant: "lonestar", Method: "Booking.Ride.Book"}, "debug"},
		{Call{Tenant: "lonestar", Method: "Booking.Ride.Cancel"}, "error"}, // a context over a tenant
		{Call{Tenant: "lonestar", Method: "Payments.Charge.Take"}, "info"},
		{Call{Tenant: "other", Method: "Payments.Charge.Take"}, "warn"},
	}
	for _, c := range cases {
		if got, from := sw.Effective(KeyLogsLevel, c.call); got != c.want {
			t.Errorf("%+v: %s (%s), want %s", c.call, got, from, c.want)
		}
	}
	if f := sw.Sample(WithCall(context.Background(), "lonestar", "")); f != 1 {
		t.Fatalf("the tenant's sample: %g", f)
	}
	if f := sw.Sample(context.Background()); f != 0 {
		t.Fatalf("the default sample: %g", f)
	}
	now = now.Add(2 * time.Hour) // the tenant's switches expire
	if got, _ := sw.Effective(KeyLogsLevel, Call{Tenant: "lonestar", Method: "Payments.Charge.Take"}); got != "warn" {
		t.Fatalf("after the expiry: %s", got)
	}
}

// TestHandler: a line is written by the level in effect for its call;
// critical always.
func TestHandler(t *testing.T) {
	st := &store{list: []port.TelemetrySwitch{{Key: KeyLogsLevel, Value: "info", Scope: port.TelemetryScope{Tenant: "lonestar", Method: "Booking.Ride.Book"}}}}
	sw := NewSwitches(st, "", 0)
	_ = sw.Load(context.Background())
	var b bytes.Buffer
	log, err := NewLogger(&b, "json", sw)
	if err != nil {
		t.Fatal(err)
	}
	log.InfoContext(WithCall(context.Background(), "lonestar", "Booking.Ride.Book"), "command", "method", "Booking.Ride.Book")
	log.InfoContext(WithCall(context.Background(), "lonestar", "Booking.Ride.Cancel"), "command", "method", "Booking.Ride.Cancel")
	log.Error("not at the default level")
	Critical(context.Background(), log, "a store lost")
	out := b.String()
	if !strings.Contains(out, `"method":"Booking.Ride.Book"`) || strings.Contains(out, "Cancel") || strings.Contains(out, "default level") {
		t.Fatalf("the lines:\n%s", out)
	}
	if !strings.Contains(out, `"level":"critical","msg":"a store lost"`) {
		t.Fatalf("critical:\n%s", out)
	}
	var _ slog.Handler = Handler{}
}

// TestExpires: D9 — detail without --for lives a day; --for 0 never ends.
func TestExpires(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	if e := Expires(KeyLogsLevel, "info", now, 0); !e.Equal(now.Add(24 * time.Hour)) {
		t.Fatalf("info: %v", e)
	}
	if e := Expires(KeyLogsLevel, "critical", now, 0); !e.IsZero() {
		t.Fatalf("critical: %v", e)
	}
	if e := Expires(KeyTracesSample, "0%", now, 0); !e.IsZero() {
		t.Fatalf("traces off: %v", e)
	}
	if e := Expires(KeyTracesSample, "5%", now, -1); !e.IsZero() {
		t.Fatalf("--for 0: %v", e)
	}
	if e := Expires(KeyLogsLevel, "debug", now, 2*time.Hour); !e.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("--for 2h: %v", e)
	}
}
