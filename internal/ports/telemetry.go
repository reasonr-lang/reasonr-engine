package ports

import (
	"context"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// SystemClock is the real clock in UTC.
type SystemClock struct{}

func (SystemClock) Now(port.Tenant) time.Time { return time.Now().UTC() }

type Checker interface {
	Health(ctx context.Context) error
}

// Nop is metrics that do nothing.
type Nop struct{}

func (Nop) Counter(string, string, ...string) port.Counter { return Nop{} }

func (Nop) Histogram(string, string, []float64, ...string) port.Histogram { return Nop{} }

func (Nop) Gauge(string, string, ...string) port.Gauge { return Nop{} }

func (Nop) Add(float64, ...string) {}

func (Nop) Observe(float64, ...string) {}

func (Nop) Set(float64, ...string) {}

var (
	_ port.Metrics = Nop{}
)
