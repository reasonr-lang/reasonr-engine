package memory

import (
	"context"
	"slices"

	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/port"
)

var _ port.TelemetryStore = (*Store)(nil)

// TelemetrySwitches returns the run-time switches (port.TelemetryStore).
func (s *Store) TelemetrySwitches(context.Context) ([]port.TelemetrySwitch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.switches), nil
}

// ChangeTelemetry changes the switches and journals the change (port.TelemetryStore).
func (s *Store) ChangeTelemetry(_ context.Context, c port.TelemetryChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.At = c.At.UTC()
	s.switches = obs.Apply(s.switches, c)
	s.switchLog = append(s.switchLog, c)
	return nil
}

// TelemetryLog returns the switches' journal (port.TelemetryStore).
func (s *Store) TelemetryLog(context.Context) ([]port.TelemetryChange, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.switchLog), nil
}
