package pii_test

import (
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/pii"
	"github.com/reasonr-lang/reasonr-engine/port"
	"github.com/reasonr-lang/reasonr-engine/port/porttest"
)

// TestKMSPorts: the local master key keeps the KMS's contract as the
// plugins' KMSes are checked: another instance with the same key unwraps,
// another context does not.
func TestKMSPorts(t *testing.T) {
	key, err := pii.ParseKey("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	porttest.RunKMS(t, func(t *testing.T) port.KMS {
		k, err := pii.NewLocalKMS(key)
		if err != nil {
			t.Fatal(err)
		}
		return k
	})
}
