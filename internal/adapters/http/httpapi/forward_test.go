package httpapi

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/ports"
)

// TestForwardWrites: a gateway serves the reads and forwards the writes,
// with their headers and body, to the api role.
func TestForwardWrites(t *testing.T) {
	var got *http.Request
	var body string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		_, _ = w.Write([]byte("api"))
	}))
	defer api.Close()
	u, _ := url.Parse(api.URL)
	h := forwardWrites(u, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("local")) }))
	srv := httptest.NewServer(h)
	defer srv.Close()
	do := func(method string) string {
		req, _ := http.NewRequest(method, srv.URL+"/api/Job/1/Open", nil)
		if method == http.MethodPost {
			req, _ = http.NewRequest(method, srv.URL+"/api/Job/1/Open", strings.NewReader(`{"at":"north"}`))
		}
		req.Header.Set("Authorization", "Test role=admin")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if r := do(http.MethodGet); r != "local" {
		t.Fatalf("a read: %q", r)
	}
	if r := do(http.MethodPost); r != "api" || got.Header.Get("Authorization") != "Test role=admin" || body != `{"at":"north"}` || got.URL.Path != "/api/Job/1/Open" {
		t.Fatalf("a write: %q %v %q", r, got, body)
	}
	api.Close()
	if r := do(http.MethodPost); r == "api" {
		t.Fatal("a write with the api role down")
	}
}

// TestForwardTLS: a call of a context another process serves goes to its
// https address and is verified by the peers' authority (contexts.<C>.ca);
// without it the peer's certificate is refused.
func TestForwardTLS(t *testing.T) {
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("billing " + r.URL.Path)) }))
	defer peer.Close()
	u, _ := url.Parse(peer.URL)
	pool := x509.NewCertPool()
	pool.AddCert(peer.Certificate())
	call := func(s *Server) (int, string) {
		w := httptest.NewRecorder()
		if !s.forwarded(w, httptest.NewRequest(http.MethodPost, "/api/Billing.Invoice/1/Pay", nil), "Billing.Invoice") {
			t.Fatal("not forwarded")
		}
		return w.Code, w.Body.String()
	}
	if code, body := call(&Server{deps: ports.EdgeDeps{Peers: map[string]*url.URL{"Billing": u}, PeerTLS: &tls.Config{RootCAs: pool}}}); code != 200 || body != "billing /api/Billing.Invoice/1/Pay" {
		t.Fatalf("with the authority: %d %q", code, body)
	}
	if code, _ := call(&Server{deps: ports.EdgeDeps{Peers: map[string]*url.URL{"Billing": u}}}); code != http.StatusServiceUnavailable {
		t.Fatalf("an unknown authority: %d", code)
	}
}
