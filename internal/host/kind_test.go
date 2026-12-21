package host_test

import "github.com/reasonr-lang/reasonr-engine/kind/kindtest"

// The engine's tests run on the test kind of porttest: the stateless kind is
// another module (reasonr-stateless).
func init() { kindtest.UseKind() }
