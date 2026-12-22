package kernel

import (
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// fanoutPage is the rows a fan-out's step reads at a time (the compiler's
// FanoutPage).
const fanoutPage = 100

// fanouts paces each tenant's fan-outs (compiler plan 0049, T4): the step
// that reads a page of rows sets a timer of itself for the next page; the
// kernel moves that timer to when the tenant's rate allows the page, so a
// fan-out over a million rows does not take every timer of the
// environment, and another tenant's do not wait for it. No timer retries:
// the page is only scheduled later.
type fanouts struct {
	rate float64 // rows a second, per tenant
	mu   sync.Mutex
	free map[port.Tenant]time.Time // when each tenant's rate is free again
}

func newFanouts(rate float64) *fanouts {
	if rate <= 0 {
		return nil
	}
	return &fanouts{rate: rate, free: map[port.Tenant]time.Time{}}
}

// reserve takes a page of the tenant's rate and returns when it may start.
func (f *fanouts) reserve(tenant port.Tenant, now time.Time) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	start := now
	if free := f.free[tenant]; free.After(start) {
		start = free
	}
	f.free[tenant] = start.Add(time.Duration(float64(fanoutPage) / f.rate * float64(time.Second)))
	return start
}

// pace moves the unit's timers of fan-out steps to when the tenant's rate
// allows their pages.
func (k *Kernel) pace(s *reasonr.Schema, tenant port.Tenant, w *reasonr.UnitOfWork, now time.Time) {
	if k.fanouts == nil || w == nil {
		return
	}
	for i := range w.Timers {
		op := &w.Timers[i]
		if op.Kind != reasonr.TimerSchedule || !fanoutStep(s, op.Entity, op.Command) {
			continue
		}
		at := op.At
		if at.Before(now) {
			at = now
		}
		if start := k.fanouts.reserve(tenant, at); start.After(op.At) {
			op.At = start
		}
	}
}

// fanoutStep reports whether a command is a fan-out's step (_fanout<N>Step).
func fanoutStep(s *reasonr.Schema, t reasonr.TypeRef, m reasonr.MethodRef) bool {
	ti := s.Type(t)
	if ti == nil || int(m) >= len(ti.Methods) {
		return false
	}
	name := ti.Methods[m].Name
	return strings.HasPrefix(name, "_fanout") && strings.HasSuffix(name, "Step")
}
