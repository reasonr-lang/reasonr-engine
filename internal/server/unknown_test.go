package server

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// TestCommandsRefused: an unknown command lists the commands; a
// test-worker without its coordinator, or with a driver no binary has, is
// refused.
func TestCommandsRefused(t *testing.T) {
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"fly"}, 2, `unknown command "fly" (serve, dev, migrate`},
		{[]string{"test-worker"}, 2, "set --coordinator"},
		{[]string{"test-worker", "--coordinator", "http://127.0.0.1:1", "--drivers", "pigeon"}, 2, `unknown driver "pigeon"`},
		{[]string{"test-worker", "--slots", "many"}, 2, "slots"},
		{[]string{"debug", "x"}, 2, "reasonrd debug: the debugger an editor starts"},
		{[]string{"push"}, 2, "usage: reasonrd push keys"},
	} {
		var out, errOut bytes.Buffer
		if code := Run(context.Background(), c.args, &out, &errOut); code != c.code || !strings.Contains(errOut.String(), c.want) {
			t.Errorf("reasonrd %v: %d %q", c.args, code, errOut.String())
		}
	}
}
