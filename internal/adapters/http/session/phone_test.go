package session_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/session"
)

// TestPhone: the identity provider brokers a customer app's sign-in to the
// engine's phone provider: the person comes back to the app, which asks
// the code; a right code goes back to the provider, which exchanges it,
// authenticated by its realm's key, for an ID token of the verified phone.
func TestPhone(t *testing.T) {
	srv, p, s := engine(t)
	s.Phone = &session.Phone{Verifier: session.TestVerifier{}}
	b := browser(t)
	nb := &http.Client{Jar: b.Jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	// The sign-in starts in the app: the engine remembers the app.
	resp, _ := nb.Get(srv.URL + "/auth/login?app=Rider&tenant=acme&hint=%2B15125550101")
	resp.Body.Close()
	broker := p.issuer("acme") + "/broker/phone/endpoint"
	q := url.Values{"client_id": {"keycloak"}, "response_type": {"code"}, "redirect_uri": {broker}, "state": {"s1"}, "nonce": {"n1"},
		"login_hint": {"+1 (512) 555-0101"}}
	resp, _ = nb.Get(srv.URL + "/auth/phone/authorize?" + q.Encode())
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/ui/Rider/?_phone=1" {
		t.Fatalf("authorize: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	var st struct {
		App, Phone string
		Sent       bool
	}
	if code, body := get(t, b, srv.URL+"/auth/phone/state"); code != http.StatusOK || json.Unmarshal([]byte(body), &st) != nil ||
		st.App != "Rider" || st.Phone != "+15125550101" || !st.Sent {
		t.Fatalf("state: %d %s", code, body)
	}

	post := func(path, body string) (int, map[string]string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		req.Header.Set(session.Header, "1")
		resp, err := b.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if code, out := post("/auth/phone/verify", `{"code":"123456"}`); code != http.StatusBadRequest || out["error"] != "code" {
		t.Fatalf("a wrong code: %d %v", code, out)
	}
	code, out := post("/auth/phone/verify", `{"code":"000000"}`)
	back, _ := url.Parse(out["redirect"])
	if code != http.StatusOK || !strings.HasPrefix(out["redirect"], broker+"?") || back.Query().Get("state") != "s1" {
		t.Fatalf("the right code: %d %v", code, out)
	}

	// The identity provider exchanges the code: its assertion is signed by the realm's key.
	exchange := func(key *rsa.PrivateKey, code string) (int, map[string]any) {
		t.Helper()
		now := time.Now()
		assertion, _ := auth.SignWith("RS256", "k", map[string]any{"iss": "keycloak", "sub": "keycloak", "aud": srv.URL + "/auth/phone/token",
			"jti": code[:8], "exp": now.Add(time.Minute).Unix(), "iat": now.Unix()}, func(signed []byte) ([]byte, error) {
			d := sha256.Sum256(signed)
			return rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, d[:])
		})
		resp, err := http.PostForm(srv.URL+"/auth/phone/token", url.Values{"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {broker}, "client_id": {"keycloak"},
			"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"}, "client_assertion": {assertion}})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		return resp.StatusCode, m
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	if status, m := exchange(other, back.Query().Get("code")); status != http.StatusBadRequest || m["error"] != "invalid_client" {
		t.Fatalf("another key: %d %v", status, m)
	}
	status, m := exchange(p.key, back.Query().Get("code"))
	if status != http.StatusOK {
		t.Fatalf("the exchange: %d %v", status, m)
	}
	signer := s.Signer.(*auth.Signer)
	keys, _ := auth.ParseJWKS(signer.JWKS())
	var key any
	for _, k := range keys {
		key = k
	}
	j := &auth.JWT{Keys: auth.StaticKey{K: key}, Issuer: srv.URL + "/auth/phone", Audience: "keycloak"}
	claims, err := j.Verify(t.Context(), m["id_token"].(string))
	if err != nil || claims["sub"] != "+15125550101" || claims["phone_number"] != "+15125550101" || claims["phone_number_verified"] != true || claims["nonce"] != "n1" {
		t.Fatalf("the ID token: %v %v", claims, err)
	}
	if status, m := exchange(p.key, back.Query().Get("code")); status != http.StatusBadRequest || m["error"] != "invalid_grant" {
		t.Fatalf("a code twice: %d %v", status, m)
	}

	// Only a broker endpoint of a trusted provider, from a sign-in the app started.
	q.Set("redirect_uri", "https://evil.example/realms/acme/broker/phone/endpoint")
	resp, _ = nb.Get(srv.URL + "/auth/phone/authorize?" + q.Encode())
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("an untrusted redirect: %d", resp.StatusCode)
	}
	var disc map[string]any
	if code, body := get(t, b, srv.URL+"/auth/phone/.well-known/openid-configuration"); code != http.StatusOK ||
		json.Unmarshal([]byte(body), &disc) != nil || disc["issuer"] != srv.URL+"/auth/phone" || disc["jwks_uri"] != srv.URL+"/.well-known/jwks.json" {
		t.Fatalf("discovery: %d %s", code, body)
	}
}
