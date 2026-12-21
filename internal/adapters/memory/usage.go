package memory

import (
	"context"
	"maps"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// The usage bits (port.UsageStore, compiler plan 0051, G6).

var _ port.UsageStore = (*Store)(nil)

type usageKey struct {
	program string
	day     time.Time
	month   bool
}

// PutUsageBits — port.UsageStore.
func (s *Store) PutUsageBits(_ context.Context, program string, day time.Time, units, bits []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.usage == nil {
		s.usage, s.usageUnits = map[usageKey][]byte{}, map[string][]byte{}
	}
	if _, ok := s.usageUnits[program]; !ok && units != nil {
		s.usageUnits[program] = append([]byte(nil), units...)
	}
	k := usageKey{program: program, day: dayOf(day)}
	s.usage[k] = orBits(s.usage[k], bits)
	return nil
}

// UsageBits — port.UsageStore.
func (s *Store) UsageBits(_ context.Context, since time.Time) ([]port.UsageRow, map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []port.UsageRow
	for k, b := range s.usage {
		end := k.day.AddDate(0, 0, 1)
		if k.month {
			end = k.day.AddDate(0, 1, 0)
		}
		if end.After(since) {
			out = append(out, port.UsageRow{Program: k.program, Day: k.day, Month: k.month, Bits: append([]byte(nil), b...)})
		}
	}
	return out, maps.Clone(s.usageUnits), nil
}

// MergeUsageBits — port.UsageStore.
func (s *Store) MergeUsageBits(_ context.Context, before time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, b := range s.usage {
		if k.month || !k.day.Before(dayOf(before)) {
			continue
		}
		mk := usageKey{program: k.program, day: time.Date(k.day.Year(), k.day.Month(), 1, 0, 0, 0, 0, time.UTC), month: true}
		s.usage[mk] = orBits(s.usage[mk], b)
		delete(s.usage, k)
	}
	return nil
}

func dayOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// orBits ORs two bit sets.
func orBits(a, b []byte) []byte {
	if len(b) > len(a) {
		a = append(a, make([]byte, len(b)-len(a))...)
	}
	for i := range b {
		a[i] |= b[i]
	}
	return a
}
