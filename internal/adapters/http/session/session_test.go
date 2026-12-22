package session_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/session"
)

// provider is a fake OpenID Connect provider with a realm per tenant: the
// authorization endpoint signs Emma in at once, the token endpoint checks
// the engine's client assertion and PKCE and gives tokens that live a
// minute; refresh tokens rotate.
type provider struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	engine *auth.Signer

	mu       sync.Mutex
	codes    map[string]codeGrant
	refresh  map[string]bool // refresh tokens that are still good
	issued   atomic.Int32    // access tokens given
	lifetime time.Duration
	claims   map[string]any // more claims of the access tokens
}

type codeGrant struct{ client, challenge, nonce, realm string }

func newProvider(t *testing.T, engine *auth.Signer) *provider {
	p := &provider{t: t, engine: engine, codes: map[string]codeGrant{}, refresh: map[string]bool{}, lifetime: time.Minute}
	p.key, _ = rsa.GenerateKey(rand.Reader, 2048)
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *provider) issuer(realm string) string { return p.srv.URL + "/realms/" + realm }

func (p *provider) serve(w http.ResponseWriter, r *http.Request) {
	realm, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/realms/"), "/")
	iss := p.issuer(realm)
	switch rest {
	case ".well-known/openid-configuration":
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": iss, "jwks_uri": iss + "/certs", "authorization_endpoint": iss + "/auth",
			"token_endpoint": iss + "/token", "end_session_endpoint": iss + "/logout"})
	case "certs":
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kty": "RSA", "kid": "k",
			"n": base64.RawURLEncoding.EncodeToString(p.key.N.Bytes()), "e": "AQAB"}}})
	case "auth":
		q := r.URL.Query()
		code := "code-" + q.Get("state")
		p.mu.Lock()
		p.codes[code] = codeGrant{client: q.Get("client_id"), challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), realm: realm}
		p.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
	case "token":
		p.token(w, r, realm)
	default:
		http.NotFound(w, r)
	}
}

func (p *provider) token(w http.ResponseWriter, r *http.Request, realm string) {
	_ = r.ParseForm()
	f := r.PostForm
	// The engine's assertion, checked by the engine's JWKS (private_key_jwt).
	keys, err := auth.ParseJWKS(p.engine.JWKS())
	if err != nil {
		p.t.Fatal(err)
	}
	var kid string
	for k := range keys {
		kid = k
	}
	j := &auth.JWT{Keys: auth.StaticKey{K: keys[kid]}, Audience: p.issuer(realm) + "/token"}
	a, err := j.Verify(r.Context(), f.Get("client_assertion"))
	if err != nil || a["sub"] != f.Get("client_id") || f.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" {
		http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
		return
	}
	nonce := ""
	switch f.Get("grant_type") {
	case "authorization_code":
		p.mu.Lock()
		g, ok := p.codes[f.Get("code")]
		delete(p.codes, f.Get("code"))
		p.mu.Unlock()
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		if !ok || g.client != f.Get("client_id") || g.realm != realm || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		nonce = g.nonce
	case "refresh_token":
		p.mu.Lock()
		good := p.refresh[f.Get("refresh_token")]
		delete(p.refresh, f.Get("refresh_token"))
		p.mu.Unlock()
		if !good {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
	}
	p.issued.Add(1)
	now := time.Now()
	refresh := "refresh-" + base64.RawURLEncoding.EncodeToString(randomBytes())
	p.mu.Lock()
	p.refresh[refresh] = true
	p.mu.Unlock()
	access := p.sign(p.accessClaims(realm))
	id := p.sign(map[string]any{"iss": p.issuer(realm), "aud": f.Get("client_id"), "sub": emma, "nonce": nonce, "name": "Emma Moore",
		"exp": now.Add(p.lifetime).Unix()})
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": access, "refresh_token": refresh, "id_token": id,
		"expires_in": int(p.lifetime.Seconds())})
}

// accessClaims are the claims of Emma's access token in the realm.
func (p *provider) accessClaims(realm string) map[string]any {
	now := time.Now()
	c := map[string]any{"iss": p.issuer(realm), "sub": emma, "sid": "sid-1", "name": "Emma Moore", "roles": []string{"rider"},
		"exp": now.Add(p.lifetime).Unix(), "iat": now.Unix()}
	for k, v := range p.claims {
		c[k] = v
	}
	return c
}

func (p *provider) sign(claims map[string]any) string {
	tok, err := auth.SignWith("RS256", "k", claims, func(signed []byte) ([]byte, error) {
		d := sha256.Sum256(signed)
		return rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, d[:])
	})
	if err != nil {
		p.t.Fatal(err)
	}
	return tok
}

func randomBytes() []byte {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return b
}

const emma = "00000000-0000-0000-0000-0000000000e1"

// engine is the engine with sessions in front of a handler that echoes
// the Authorization it got.
func engine(t *testing.T) (*httptest.Server, *provider, *session.Sessions) {
	signer, err := auth.GenerateSigner("engine")
	if err != nil {
		t.Fatal(err)
	}
	p := newProvider(t, signer)
	s := &session.Sessions{Key: make([]byte, 32), Signer: signer,
		OIDC: &auth.OIDC{Issuers: &auth.Issuers{Pattern: p.srv.URL + "/realms/{tenant}"}}}
	_, _ = rand.Read(s.Key)
	mux := http.NewServeMux()
	mux.Handle("/auth/", s.Handler())
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Header.Get("Authorization")) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Authorize(w, r)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	s.Public = srv.URL
	return srv, p, s
}

func browser(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

func get(t *testing.T, c *http.Client, u string, hdr ...string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestSignIn: the code flow through the provider of the tenant's realm
// ends on the page asked for, signed in; requests carry the access token,
// cached; a token about to run out is refreshed once; sign-out goes
// through the provider.
func TestSignIn(t *testing.T) {
	srv, p, _ := engine(t)
	b := browser(t)
	code, body := get(t, b, srv.URL+"/auth/login?app=Rider&tenant=acme&back=/ui/Rider/Ride")
	if code != http.StatusOK || !strings.HasPrefix(body, "Bearer ") {
		t.Fatalf("back on the page, signed in: %d %q", code, body)
	}
	code, me := get(t, b, srv.URL+"/auth/me")
	var who map[string]string
	_ = json.Unmarshal([]byte(me), &who)
	if code != http.StatusOK || who["tenant"] != "acme" || who["app"] != "Rider" || who["me"] != emma || who["name"] != "Emma Moore" {
		t.Fatalf("me: %d %s", code, me)
	}
	_, first := get(t, b, srv.URL+"/api/x")
	_, again := get(t, b, srv.URL+"/api/x")
	if !strings.HasPrefix(first, "Bearer ") || first != again || p.issued.Load() != 1 {
		t.Fatalf("the access token, cached: %q %q, issued %d", first, again, p.issued.Load())
	}
	cookie := cookieOf(b, srv.URL)
	if strings.Contains(cookie, "refresh") || strings.Contains(cookie, "eyJ") {
		t.Fatal("the cookie shows the tokens")
	}

	// A request of another site cannot ride the cookie (CSRF): a POST
	// without the runtime's header gets no credentials.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/x", nil)
	resp, _ := b.Do(req)
	plain, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(plain) != "" {
		t.Fatalf("a POST without the header got %q", plain)
	}
	req.Header.Set(session.Header, "1")
	resp, _ = b.Do(req)
	plain, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(plain), "Bearer ") {
		t.Fatalf("a POST of the runtime: %q", plain)
	}
	// Credentials of its own win.
	if _, got := get(t, b, srv.URL+"/api/x", "Authorization", "Test role=admin"); got != "Test role=admin" {
		t.Fatalf("own credentials: %q", got)
	}

	// Sign-out: to the provider's end-session endpoint with the ID token, the cookie gone.
	nb := &http.Client{Jar: b.Jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := nb.Get(srv.URL + "/auth/logout?back=/ui/Rider/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if !strings.HasSuffix(loc.Path, "/realms/acme/logout") || loc.Query().Get("id_token_hint") == "" ||
		loc.Query().Get("post_logout_redirect_uri") != srv.URL+"/ui/Rider/" || loc.Query().Get("client_id") != "Rider" {
		t.Fatalf("sign-out: %s", loc)
	}
	if code, _ := get(t, b, srv.URL+"/auth/me"); code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d", code)
	}
}

// TestRefresh: an access token about to run out is refreshed once for
// requests in parallel, and the rotated refresh token reaches the cookie;
// a refresh the provider refuses ends the session.
func TestRefresh(t *testing.T) {
	srv, p, _ := engine(t)
	p.lifetime = 3 * time.Second // refreshed a second ahead
	b := browser(t)
	get(t, b, srv.URL+"/auth/login?app=Rider&tenant=acme")
	before := cookieOf(b, srv.URL)
	issued := p.issued.Load()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			get(t, b, srv.URL+"/api/x")
		}()
	}
	wg.Wait()
	if n := p.issued.Load() - issued; n != 0 {
		t.Fatalf("refreshes of a fresh token: %d", n)
	}
	time.Sleep(2100 * time.Millisecond) // a second left: refresh, once for the requests in parallel
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, got := get(t, b, srv.URL+"/api/x"); got == "" {
				t.Error("a request in parallel lost the session")
			}
		}()
	}
	wg.Wait()
	if n := p.issued.Load() - issued; n != 1 {
		t.Fatalf("refreshes: %d", n)
	}
	if code, _ := get(t, b, srv.URL+"/auth/me"); code != http.StatusOK || cookieOf(b, srv.URL) == before {
		t.Fatalf("the rotated refresh token reaches the cookie: %d", code)
	}
	// The provider forgets every refresh token: the session ends when its
	// access token needs refreshing.
	p.mu.Lock()
	clear(p.refresh)
	p.mu.Unlock()
	time.Sleep(2100 * time.Millisecond)
	if _, got := get(t, b, srv.URL+"/api/x"); got != "" {
		t.Fatalf("a refused refresh still signs in: %q", got)
	}
	if code, _ := get(t, b, srv.URL+"/auth/me"); code != http.StatusUnauthorized {
		t.Fatalf("the session after a refused refresh: %d", code)
	}
}

// TestBackchannelLogout: the provider ends a session; the engine stops
// serving it at once, though its tokens have not run out.
func TestBackchannelLogout(t *testing.T) {
	srv, p, _ := engine(t)
	b := browser(t)
	get(t, b, srv.URL+"/auth/login?app=Rider&tenant=acme")
	if _, got := get(t, b, srv.URL+"/api/x"); got == "" {
		t.Fatal("not signed in")
	}
	forged := p.sign(map[string]any{"iss": "https://evil.example/realms/acme", "sid": "sid-1",
		"events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}})
	resp, _ := http.PostForm(srv.URL+"/auth/backchannel-logout", url.Values{"logout_token": {forged}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a forged logout token: %d", resp.StatusCode)
	}
	if _, got := get(t, b, srv.URL+"/api/x"); got == "" {
		t.Fatal("a forged logout ended the session")
	}
	token := p.sign(map[string]any{"iss": p.issuer("acme"), "sid": "sid-1", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
		"events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}})
	resp, _ = http.PostForm(srv.URL+"/auth/backchannel-logout", url.Values{"logout_token": {token}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	if _, got := get(t, b, srv.URL+"/api/x"); got != "" {
		t.Fatalf("an ended session still signs in: %q", got)
	}
}

// TestLoginChecks: an app is needed; a callback without the sign-in's
// cookie or with another state is refused; back stays on this engine.
func TestLoginChecks(t *testing.T) {
	srv, _, _ := engine(t)
	b := browser(t)
	if code, _ := get(t, b, srv.URL+"/auth/login"); code != http.StatusBadRequest {
		t.Fatalf("no app: %d", code)
	}
	if code, _ := get(t, b, srv.URL+"/auth/callback?code=x&state=y"); code != http.StatusBadRequest {
		t.Fatalf("a callback without a sign-in: %d", code)
	}
	nb := &http.Client{Jar: b.Jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ := nb.Get(srv.URL + "/auth/login?app=Rider&back=//evil.example/x")
	resp.Body.Close()
	auth, _ := url.Parse(resp.Header.Get("Location"))
	state := auth.Query().Get("state")
	if code, _ := get(t, b, srv.URL+"/auth/callback?code=code-"+state+"&state=other"); code != http.StatusBadRequest {
		t.Fatalf("another state: %d", code)
	}
	resp, _ = nb.Get(srv.URL + "/auth/login?app=Rider&back=//evil.example/x")
	resp.Body.Close()
	resp, _ = nb.Get(resp.Header.Get("Location")) // the provider
	resp.Body.Close()
	resp, _ = nb.Get(resp.Header.Get("Location")) // the callback
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); loc != "/ui/Rider/" {
		t.Fatalf("back to another site: %q", loc)
	}
}

func cookieOf(c *http.Client, base string) string {
	u, _ := url.Parse(base)
	for _, k := range c.Jar.Cookies(u) {
		if k.Name == session.SessionCookie {
			return k.Value
		}
	}
	return ""
}
