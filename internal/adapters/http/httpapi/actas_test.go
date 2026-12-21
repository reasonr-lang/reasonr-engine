package httpapi_test

import (
	"encoding/base64"
	"net/http"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
)

// TestWSActAs: a browser names the actor a WebSocket acts as in a
// subprotocol, next to the credentials; without one the socket acts as the caller.
func TestWSActAs(t *testing.T) {
	h := http.Header{}
	h.Add("Sec-WebSocket-Protocol", "reasonr, test.cm9sZT1hZG1pbg, actas."+base64.RawURLEncoding.EncodeToString([]byte("Auth.User:u1")))
	if got := httpapi.WSActAs(h); got != "Auth.User:u1" {
		t.Fatalf("WSActAs = %q", got)
	}
	if got := httpapi.WSCredentials(h); got != "Test role=admin" {
		t.Fatalf("the credentials beside it: %q", got)
	}
	if got := httpapi.WSActAs(http.Header{"Sec-WebSocket-Protocol": {"reasonr, bearer.x"}}); got != "" {
		t.Fatalf("no actas subprotocol: %q", got)
	}
}
