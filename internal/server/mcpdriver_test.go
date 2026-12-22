package server

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestMCPDriver: the bank's tests pass through the MCP server's tools, as
// an agent calls them (reasonrd test --driver mcp); the taxi's call
// methods hidden from agents (@mcp(hidden)), which have no tools.
func TestMCPDriver(t *testing.T) {
	for _, name := range []string{"bank"} {
		var out, errOut bytes.Buffer
		code := Run(context.Background(), []string{"test", "--driver", "memory,mcp", testmodels.Dir(name)}, &out, &errOut)
		if code != 0 || !strings.Contains(out.String(), "tests: ") {
			t.Fatalf("%s: %d\n%s\n%s", name, code, out.String(), errOut.String())
		}
	}
}
