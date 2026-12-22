package server

import (
	"fmt"
	"io"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/push"
)

// pushCommand is reasonrd push keys (compiler plan 0053, U4): a new VAPID
// key pair for Web Push — the private key for integrations' push
// (vapid.private_env), the public one for ingress[].ui.push_key, which
// the browsers subscribe with.
func pushCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "keys" {
		fmt.Fprintln(stderr, "usage: reasonrd push keys")
		return 2
	}
	priv, pub, err := push.NewVAPID()
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "private: %s\npublic:  %s\n", priv, pub)
	return 0
}
