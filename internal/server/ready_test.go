package server

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestReadiness: /readyz is ready while the main store is reached, and
// answers 503 naming the store once it is not — checked at most once a
// second —, then ready again.
func TestReadiness(t *testing.T) {
	e := newEnv(t, testmodels.Dir("bank"), "ingress:\n  - { type: http, listen: \"127.0.0.1:0\", drain: 0s }\n")
	base, stop := server(t, "--config", e.config, "--model", e.model)
	defer stop()
	ready := func() (int, string) {
		t.Helper()
		for range 100 {
			resp, err := http.Get(base + "/readyz")
			if err != nil {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return resp.StatusCode, string(b)
		}
		t.Fatal("the server does not answer")
		return 0, ""
	}
	if code, body := ready(); code != 200 {
		t.Fatalf("ready: %d %s", code, body)
	}
	e.store.SetUnreachable(errors.New("connection refused"))
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, body := ready()
		if code == 503 {
			if !strings.Contains(body, "the main store main cannot be reached: connection refused") {
				t.Fatalf("not ready: %s", body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still ready with the main store unreachable")
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.store.SetUnreachable(nil)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if code, _ := ready(); code == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not ready again with the main store reached")
		}
	}
}
