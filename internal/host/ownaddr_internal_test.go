package host

import "testing"

// TestOwnAddr: the process reaches its listener on the loopback when it
// listens on every interface.
func TestOwnAddr(t *testing.T) {
	for in, want := range map[string]string{":8080": "127.0.0.1:8080", "0.0.0.0:9000": "127.0.0.1:9000", "[::]:80": "127.0.0.1:80", "10.0.0.2:8080": "10.0.0.2:8080"} {
		if got := ownAddr(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
