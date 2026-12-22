package memrows_test

import (
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memrows"
	"github.com/reasonr-lang/reasonr-engine/port/porttest"
)

// TestPorts: the store passes the conformance suites of every byte-level
// port it has — the reference an adapter's author reads.
func TestPorts(t *testing.T) {
	porttest.RunStore(t, func(*testing.T) any { return memrows.New() })
}
