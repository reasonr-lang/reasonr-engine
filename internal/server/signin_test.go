package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSignInThroughProvider: the engine's sessions find the identity
// provider of auth (type oidc) behind the authenticators that wrap it —
// the sign-ins' counter, the training tenants' — so /auth/login sends the
// person to the provider's page. With the provider not found it answered
// 501 (0.7.11, found on the pilot's staging).
func TestSignInThroughProvider(t *testing.T) {
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realms/default/.well-known/openid-configuration":
			iss := idp.URL + "/realms/default"
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer": iss, "authorization_endpoint": iss + "/protocol/openid-connect/auth",
				"token_endpoint": iss + "/protocol/openid-connect/token", "jwks_uri": iss + "/protocol/openid-connect/certs",
			})
		case "/realms/default/protocol/openid-connect/certs":
			fmt.Fprint(w, `{"keys":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()
	t.Setenv("TEST_SESSION_KEY", "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	// The engine's key signs its client's assertions to the provider.
	ek, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(ek)
	t.Setenv("TEST_ENGINE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	for _, training := range []string{"", `training: { reset: "04:00", zone: Europe/Berlin }`} {
		dir := t.TempDir()
		model := filepath.Join(dir, "model")
		if err := os.MkdirAll(model, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(model, "notes.rr"), []byte(trainingModel), 0o644); err != nil {
			t.Fatal(err)
		}
		key := filepath.Join(dir, "kms.key")
		if err := os.WriteFile(key, []byte("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		ln.Close()
		cfg := filepath.Join(dir, "engine.yaml")
		if err := os.WriteFile(cfg, []byte(fmt.Sprintf(`engine: stateless
stores:
  main: { type: memory }
state: main
ingress:
  - type: http
    listen: "%s"
    ui:
      auth:
        session: { public: "http://%s", key_env: TEST_SESSION_KEY }
auth:
  - type: oidc
    issuer: %s/realms/{tenant}
    actor: { type: Staff }
integrations:
  auth: { key_env: TEST_ENGINE_KEY, kid: k1 }
crypto:
  kms: { type: local, key_file: %s }
%s
`, addr, addr, idp.URL, key, training)), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int)
		var log strings.Builder
		go func() { done <- serve(ctx, []string{"--config", cfg, "--model", model}, &syncWriter{w: &log}, nil) }()
		base := "http://" + addr
		if !waitHealthy(base, nil) {
			cancel()
			<-done
			t.Fatalf("the engine did not start:\n%s", log.String())
		}
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Get(base + "/auth/login?app=Office")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if to := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || !strings.HasPrefix(to, idp.URL+"/realms/default/protocol/openid-connect/auth?") {
			t.Errorf("sign-in (%q): %d to %q", training, resp.StatusCode, to)
		}
		cancel()
		<-done
	}
}
