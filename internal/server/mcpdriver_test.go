package server

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestMCPDriver: the bank's and the taxi's tests pass through the MCP
// server's tools, as an agent calls them (reasonrd test --driver mcp): given
// prepares through the API, and a method hidden from agents (@mcp(hidden),
// the taxi's Customer.Forget) has no tool, so it goes through the API too.
func TestMCPDriver(t *testing.T) {
	for _, name := range []string{"bank", "taxi"} {
		var out, errOut bytes.Buffer
		code := Run(context.Background(), []string{"test", "--driver", "memory,mcp", testmodels.Dir(name)}, &out, &errOut)
		if code != 0 || !strings.Contains(out.String(), "tests: ") {
			t.Fatalf("%s: %d\n%s\n%s", name, code, out.String(), errOut.String())
		}
	}
}
