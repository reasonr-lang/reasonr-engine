package httpapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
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
