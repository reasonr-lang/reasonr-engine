package memrows

import (
	"context"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The store's records beside the rows — the rollout of the flags, the
// telemetry switches, the forget journal — are the memory store's: they
// need no model.

var (
	_ port.FeatureStore   = (*Store)(nil)
	_ port.TelemetryStore = (*Store)(nil)
	_ port.ForgetLog      = (*Store)(nil)
	_ port.UsageStore     = (*Store)(nil)
)

func (s *Store) meta() *memory.Store {
	s.metaOnce.Do(func() { s.metaStore = memory.NewStore(nil) })
	return s.metaStore
}

// FeatureRules are the flags' rollout rules (port.FeatureStore).
func (s *Store) FeatureRules(ctx context.Context) ([]port.FeatureRule, error) {
	return s.meta().FeatureRules(ctx)
}

// ChangeFeature applies a rollout change and journals it.
func (s *Store) ChangeFeature(ctx context.Context, c port.FeatureChange) error {
	return s.meta().ChangeFeature(ctx, c)
}

// FeatureLog is a flag's journal ("" — every flag's).
func (s *Store) FeatureLog(ctx context.Context, feature string) ([]port.FeatureChange, error) {
	return s.meta().FeatureLog(ctx, feature)
}

// TelemetrySwitches are the telemetry switches (port.TelemetryStore).
func (s *Store) TelemetrySwitches(ctx context.Context) ([]port.TelemetrySwitch, error) {
	return s.meta().TelemetrySwitches(ctx)
}

// ChangeTelemetry sets or resets switches and journals the change.
func (s *Store) ChangeTelemetry(ctx context.Context, c port.TelemetryChange) error {
	return s.meta().ChangeTelemetry(ctx, c)
}

// TelemetryLog is the switches' journal.
func (s *Store) TelemetryLog(ctx context.Context) ([]port.TelemetryChange, error) {
	return s.meta().TelemetryLog(ctx)
}

// Record appends forget journal entries (port.ForgetLog).
func (s *Store) Record(ctx context.Context, entries []port.Forgotten) error {
	return s.meta().Record(ctx, entries)
}

// Forgotten are the forget journal's entries at or after since.
func (s *Store) Forgotten(ctx context.Context, since time.Time) ([]port.Forgotten, error) {
	return s.meta().Forgotten(ctx, since)
}

// PutUsageBits ORs a day's bits of a program (port.UsageStore).
func (s *Store) PutUsageBits(ctx context.Context, program string, day time.Time, units, bits []byte) error {
	return s.meta().PutUsageBits(ctx, program, day, units, bits)
}

// UsageBits are the periods' bits from since on and the programs' units.
func (s *Store) UsageBits(ctx context.Context, since time.Time) ([]port.UsageRow, map[string][]byte, error) {
	return s.meta().UsageBits(ctx, since)
}

// MergeUsageBits merges the days before the moment into their months.
func (s *Store) MergeUsageBits(ctx context.Context, before time.Time) error {
	return s.meta().MergeUsageBits(ctx, before)
}

var _ port.Pinger = (*Store)(nil)

// Ping reports whether the store is reached (port.Pinger): the error
// SetUnreachable set, for the tests of readiness.
func (s *Store) Ping(context.Context) error {
	if err := s.unreachable.Load(); err != nil {
		return *err
	}
	return nil
}

// SetUnreachable makes Ping fail with err; nil — reached again.
func (s *Store) SetUnreachable(err error) {
	if err == nil {
		s.unreachable.Store(nil)
		return
	}
	s.unreachable.Store(&err)
}
