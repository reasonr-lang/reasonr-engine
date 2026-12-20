package memory

import (
	"testing"

	"github.com/tycheg/reasonr-engine/internal/kernel"
	"github.com/tycheg/reasonr-engine/port/porttest"
)

// TestTelemetry: the run-time switches by the contract's suite.
func TestTelemetry(t *testing.T) {
	porttest.RunTelemetry(t, func(*testing.T) any { return NewStore(kernel.NewPrograms()) })
}
