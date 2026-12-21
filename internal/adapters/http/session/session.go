// Package session is the engine as the backend for the front end
// (reasonr-auth plan 0035, D2): it signs people in through an OpenID
// Connect provider with the authorization code and PKCE, as the app's
// client authenticated by the engine's key (private_key_jwt). Their tokens
// never reach the browser: the refresh and ID tokens live in an encrypted
// httpOnly cookie, so any instance of the engine serves the session; the
// access token is cached per instance and refreshed when it runs out. A
// request with the cookie and no credentials of its own gets the access
// token as Authorization.
package session

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Cookie names: the session (every path) and a sign-in under way (/auth/).
const (
	SessionCookie = "reasonr_session"
	loginCookie   = "reasonr_login"
)

// Header marks a request of the runtime that rides the session cookie: a
// page of another site cannot send it without the engine's consent
// (CORS), so a cookie never acts on its own (CSRF).
const Header = "X-Reasonr-Session"

// ClientSigner signs the engine's client assertion (auth.Signer).
type ClientSigner interface {
	Assertion(client, aud string) (string, error)
}

// Sessions are the sign-in endpoints (/auth/…) and the session cookie.
type Sessions struct {
	// Public is the engine's address as browsers see it: the redirect URI
	// is Public/auth/callback.
	Public string
	// Key encrypts the cookies (AES-256-GCM): 32 bytes, the same on every
	// instance.
	Key    []byte
	Signer ClientSigner
	// OIDC checks the provider's tokens; set by Use from the engine's
	// authentication (auth type oidc).
	OIDC   *auth.OIDC
	Client *http.Client // nil — http.DefaultClient
	Now    func() time.Time
	Log    *slog.Logger
	Meter  *obs.Meter // sign-ins and sessions; nil — not counted
	// OnSignIn runs after each sign-in with the access token and its
	// claims (SignedIn: the model learns the profile); its error is only
	// logged. nil — nothing.
	OnSignIn func(ctx context.Context, token string, claims map[string]any) error
	// Phone is the sign-in by phone on the app's own screens, which the
	// identity provider brokers to (/auth/phone/…); nil — none.
	Phone *Phone

	aead    cipher.AEAD
	once    sync.Once
	mu      sync.Mutex
	tokens  map[string]cached    // access tokens by the refresh token's hash
	revoked map[string]time.Time // sessions the provider ended (back-channel logout), by sid
	flights map[string]*flight   // refreshes under way
	used    map[string]time.Time // the phone sign-in's codes used, until they expire
}

type cached struct {
	token string
	exp   time.Time
	ahead time.Duration // refreshed this long before exp
	sid   string
	// next is the session a refresh made of this one: a request that
	// still carries the old cookie (requests in parallel) gets the new.
	next *state
}

type flight struct {
	done chan struct{}
	st   *state
	tok  string
	err  error
}

// state is what the session cookie keeps.
type state struct {
	Tenant  string `json:"t"`
	Client  string `json:"c"` // the app: the provider's client
	Refresh string `json:"r"`
	ID      string `json:"i,omitempty"` // the ID token: the hint of sign-out
	Sid     string `json:"s,omitempty"`
	Me      string `json:"m,omitempty"`
	Name    string `json:"n,omitempty"`
}

// login is what the sign-in cookie keeps between /auth/login and the callback.
type login struct {
	State    string `json:"s"`
	Verifier string `json:"v"`
	Nonce    string `json:"n"`
	App      string `json:"a"`
	Tenant   string `json:"t"`
	Back     string `json:"b"`
}

func (s *Sessions) init() error {
	var err error
	s.once.Do(func() {
		if len(s.Key) != 32 {
			err = errors.New("session: the key must be 32 bytes")
			return
		}
		var block cipher.Block
		if block, err = aes.NewCipher(s.Key); err != nil {
			return
		}
		s.aead, err = cipher.NewGCM(block)
		s.tokens, s.revoked, s.flights = map[string]cached{}, map[string]time.Time{}, map[string]*flight{}
	})
	if err == nil && s.aead == nil {
		err = errors.New("session: not initialized")
	}
	return err
}

func (s *Sessions) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Sessions) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return http.DefaultClient
}

// Handler serves /auth/login, /auth/callback, /auth/me, /auth/logout and
// /auth/backchannel-logout.
func (s *Sessions) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/login", s.login)
	mux.HandleFunc("GET /auth/callback", s.callback)
	mux.HandleFunc("GET /auth/me", s.me)
	mux.HandleFunc("GET /auth/logout", s.logout)
	mux.HandleFunc("POST /auth/backchannel-logout", s.backchannel)
	s.phoneRoutes(mux) // they answer 404 without Phone
	return mux
}

// login is GET /auth/login?app=&tenant=&back=&hint=: off to the provider.
func (s *Sessions) login(w http.ResponseWriter, r *http.Request) {
	if err := s.init(); err != nil || s.OIDC == nil {
		http.Error(w, "sign-in through the identity provider is not configured", http.StatusNotImplemented)
		return
	}
	q := r.URL.Query()
	app := q.Get("app")
	if app == "" {
		http.Error(w, "app: the app to sign in to is needed", http.StatusBadRequest)
		return
	}
	tenant := port.Tenant(q.Get("tenant"))
	if tenant == "" {
		tenant = port.DefaultTenant
	}
	p, err := s.OIDC.Issuers.Provider(r.Context(), s.OIDC.Issuers.Issuer(tenant))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	l := login{State: random(24), Verifier: random(48), Nonce: random(24), App: app, Tenant: string(tenant), Back: back(q.Get("back"), app)}
	if err := s.setCookie(w, loginCookie, "/auth/", 600, l); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sum := sha256.Sum256([]byte(l.Verifier))
	v := url.Values{
		"response_type":         {"code"},
		"client_id":             {app},
		"redirect_uri":          {s.redirectURI()},
		"scope":                 {"openid"},
		"state":                 {l.State},
		"nonce":                 {l.Nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	if h := q.Get("hint"); h != "" {
		v.Set("login_hint", h) // who signs in, as the app asked them: a phone number
	}
	http.Redirect(w, r, p.Authorization+"?"+v.Encode(), http.StatusFound)
}

// back is where a sign-in returns: a path of this engine, the app's root by default.
func back(b, app string) string {
	if strings.HasPrefix(b, "/") && !strings.HasPrefix(b, "//") && !strings.Contains(b, "\\") {
		return b
	}
	return "/ui/" + url.PathEscape(app) + "/"
}

func (s *Sessions) redirectURI() string { return strings.TrimSuffix(s.Public, "/") + "/auth/callback" }

// callback is GET /auth/callback: the code for the tokens, the session cookie.
func (s *Sessions) callback(w http.ResponseWriter, r *http.Request) {
	if err := s.init(); err != nil || s.OIDC == nil {
		http.Error(w, "sign-in through the identity provider is not configured", http.StatusNotImplemented)
		return
	}
	var l login
	if !s.readCookie(r, loginCookie, &l) {
		http.Error(w, "the sign-in has expired: start again", http.StatusBadRequest)
		return
	}
	s.clearCookie(w, loginCookie, "/auth/")
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		s.signIn(l.Tenant, obs.Failed)
		http.Error(w, "the identity provider refused: "+e+" "+q.Get("error_description"), http.StatusUnauthorized)
		return
	}
	if q.Get("state") != l.State {
		http.Error(w, "the sign-in's state does not match", http.StatusBadRequest)
		return
	}
	p, err := s.OIDC.Issuers.Provider(r.Context(), s.OIDC.Issuers.Issuer(port.Tenant(l.Tenant)))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	tok, err := s.exchange(r.Context(), p, l.App, url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")},
		"redirect_uri": {s.redirectURI()}, "code_verifier": {l.Verifier}})
	if err != nil {
		s.signIn(l.Tenant, obs.Failed)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	st, err := s.accept(r.Context(), p, l.App, tok, l.Nonce)
	if err != nil {
		s.signIn(l.Tenant, obs.Failed)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	s.signIn(l.Tenant, obs.OK)
	if s.OnSignIn != nil {
		claims, _, _ := s.OIDC.Verify(r.Context(), tok.Access)
		if err := s.OnSignIn(r.Context(), tok.Access, claims); err != nil {
			s.log().Warn("after the sign-in", "tenant", st.Tenant, "app", st.Client, "error", err.Error())
		}
	}
	if err := s.setCookie(w, SessionCookie, "/", 0, st); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, l.Back, http.StatusFound)
}

// tokens is the provider's token response.
type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	ID      string `json:"id_token"`
	Expires int    `json:"expires_in"`
}

// exchange calls the token endpoint as client app, authenticated by the
// engine's assertion.
func (s *Sessions) exchange(ctx context.Context, p *auth.Provider, app string, form url.Values) (*tokens, error) {
	assertion, err := s.Signer.Assertion(app, p.Token)
	if err != nil {
		return nil, err
	}
	form.Set("client_id", app)
	form.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
	form.Set("client_assertion", assertion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Token, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("the identity provider: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, &refused{status: resp.StatusCode, body: strings.TrimSpace(string(body))}
	}
	var t tokens
	if err := json.Unmarshal(body, &t); err != nil || t.Access == "" {
		return nil, fmt.Errorf("the identity provider's token response: %s", body)
	}
	return &t, nil
}

// refused is the provider's answer to a token request it refused: an
// invalid_grant on refresh ends the session.
type refused struct {
	status int
	body   string
}

func (e *refused) Error() string {
	return fmt.Sprintf("the identity provider refused: HTTP %d %s", e.status, e.body)
}

// accept checks the tokens of a sign-in or a refresh and makes the session:
// the access token is the provider's for the tenant, the ID token is for
// the app and carries the sign-in's nonce.
func (s *Sessions) accept(ctx context.Context, p *auth.Provider, app string, t *tokens, nonce string) (*state, error) {
	access, _, err := s.OIDC.Verify(ctx, t.Access)
	if err != nil {
		return nil, err
	}
	st := &state{Tenant: string(p.Tenant), Client: app, Refresh: t.Refresh}
	if st.Tenant == "" {
		st.Tenant = string(port.DefaultTenant)
	}
	st.Sid, _ = access["sid"].(string)
	st.Me, _ = access["sub"].(string)
	st.Name, _ = access["name"].(string)
	if t.ID != "" {
		j := &auth.JWT{Keys: p.Keys, Issuer: p.Issuer, Audience: app, Leeway: s.OIDC.Leeway, Now: s.OIDC.Now}
		id, err := j.Verify(ctx, t.ID)
		if err != nil {
			return nil, fmt.Errorf("the ID token: %w", err)
		}
		if nonce != "" && id["nonce"] != nonce {
			return nil, errors.New("the ID token's nonce does not match")
		}
		st.ID = t.ID
		if n, _ := id["name"].(string); n != "" {
			st.Name = n
		}
	}
	if st.Refresh == "" {
		return nil, errors.New("the identity provider gave no refresh token")
	}
	s.remember(st, t)
	return st, nil
}

// remember caches the access token of the session, refreshed 30 s
// before it runs out, or at a third of a shorter life.
func (s *Sessions) remember(st *state, t *tokens) {
	life := time.Duration(t.Expires) * time.Second
	if life <= 0 {
		life = time.Minute
	}
	c := cached{token: t.Access, exp: s.now().Add(life), ahead: min(30*time.Second, life/3), sid: st.Sid}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, c := range s.tokens {
		if now.After(c.exp) {
			delete(s.tokens, k)
		}
	}
	s.tokens[hash(st.Refresh)] = c
}

// succeed caches the result of refreshing old under the old refresh
// token as well, for the requests still carrying its cookie.
func (s *Sessions) succeed(old string, next *state, tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.tokens[hash(next.Refresh)]; ok && tok == c.token {
		c.next = next
		s.tokens[hash(old)] = c
	}
}

// Authorize gives a request with the session cookie and no credentials of
// its own the session's access token (Authorization: Bearer), refreshing it
// when it runs out. The cookie counts only on a safe request (GET, HEAD), a
// WebSocket of this engine's pages, or a request with the runtime's header.
// A session the provider ended or refused to refresh is dropped.
func (s *Sessions) Authorize(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" || s.init() != nil || s.OIDC == nil {
		return
	}
	var st state
	if !s.readCookie(r, SessionCookie, &st) || !s.trusted(r) {
		return
	}
	tok, err := s.token(r.Context(), w, &st)
	if err != nil {
		s.log().Info("session ended", "tenant", st.Tenant, "app", st.Client, "reason", err.Error())
		s.clearCookie(w, SessionCookie, "/")
		return
	}
	r.Header.Set("Authorization", "Bearer "+tok)
}

// trusted: the cookie may act for this request (CSRF).
func (s *Sessions) trusted(r *http.Request) bool {
	if r.Header.Get(Header) != "" {
		return true
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		o, err := url.Parse(r.Header.Get("Origin"))
		pub, _ := url.Parse(s.Public)
		return err == nil && (o.Host == r.Host || pub != nil && o.Host == pub.Host)
	}
	return true
}

// token is the session's access token: cached, or refreshed (one refresh
// per session at a time); a new refresh token goes to the cookie.
func (s *Sessions) token(ctx context.Context, w http.ResponseWriter, st *state) (string, error) {
	key := hash(st.Refresh)
	s.mu.Lock()
	if _, gone := s.revoked[st.Sid]; gone && st.Sid != "" {
		s.mu.Unlock()
		return "", errors.New("the identity provider ended the session")
	}
	if c, ok := s.tokens[key]; ok && s.now().Add(c.ahead).Before(c.exp) {
		s.mu.Unlock()
		if c.next != nil && c.next.Refresh != st.Refresh {
			_ = s.setCookie(w, SessionCookie, "/", 0, c.next)
		}
		return c.token, nil
	}
	f := s.flights[key]
	lead := f == nil
	if lead {
		f = &flight{done: make(chan struct{})}
		s.flights[key] = f
	}
	s.mu.Unlock()
	if lead {
		f.st, f.tok, f.err = s.refresh(ctx, st)
		if f.err == nil {
			s.succeed(st.Refresh, f.st, f.tok)
		}
		s.mu.Lock()
		delete(s.flights, key)
		s.mu.Unlock()
		close(f.done)
	} else {
		select {
		case <-f.done:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if f.err != nil {
		return "", f.err
	}
	if f.st.Refresh != st.Refresh || f.st.ID != st.ID {
		_ = s.setCookie(w, SessionCookie, "/", 0, f.st)
	}
	return f.tok, nil
}

func (s *Sessions) refresh(ctx context.Context, st *state) (*state, string, error) {
	p, err := s.OIDC.Issuers.Provider(ctx, s.OIDC.Issuers.Issuer(port.Tenant(st.Tenant)))
	if err != nil {
		return nil, "", err
	}
	t, err := s.exchange(ctx, p, st.Client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {st.Refresh}})
	if err != nil {
		return nil, "", err
	}
	if t.Refresh == "" {
		t.Refresh = st.Refresh
	}
	if t.ID == "" {
		t.ID = st.ID
	}
	next, err := s.accept(ctx, p, st.Client, t, "")
	if err != nil {
		return nil, "", err
	}
	s.Meter.Add(obs.SessionsTotal, port.Tenant(st.Tenant), 1, "refreshed")
	return next, t.Access, nil
}

// signIn counts a sign-in through the identity provider.
func (s *Sessions) signIn(tenant, outcome string) {
	s.Meter.Add(obs.SignInsTotal, port.Tenant(tenant), 1, "provider", outcome)
}

// me is GET /auth/me: who the session is, for the runtime; 401 without one.
func (s *Sessions) me(w http.ResponseWriter, r *http.Request) {
	var st state
	if s.init() != nil || !s.readCookie(r, SessionCookie, &st) {
		http.Error(w, "no session", http.StatusUnauthorized)
		return
	}
	if _, err := s.token(r.Context(), w, &st); err != nil {
		s.Meter.Add(obs.SessionsTotal, port.Tenant(st.Tenant), 1, "expired")
		s.clearCookie(w, SessionCookie, "/")
		http.Error(w, "the session has ended", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]string{"tenant": st.Tenant, "app": st.Client, "me": st.Me, "name": st.Name})
}

// logout is GET /auth/logout?back=: the cookie goes, then the provider
// ends its session and comes back.
func (s *Sessions) logout(w http.ResponseWriter, r *http.Request) {
	var st state
	ok := s.init() == nil && s.readCookie(r, SessionCookie, &st)
	s.clearCookie(w, SessionCookie, "/")
	to := back(r.URL.Query().Get("back"), cmpOr(st.Client, ""))
	if !ok || s.OIDC == nil {
		http.Redirect(w, r, to, http.StatusFound)
		return
	}
	s.mu.Lock()
	delete(s.tokens, hash(st.Refresh))
	s.mu.Unlock()
	s.Meter.Add(obs.SessionsTotal, port.Tenant(st.Tenant), 1, "revoked")
	p, err := s.OIDC.Issuers.Provider(r.Context(), s.OIDC.Issuers.Issuer(port.Tenant(st.Tenant)))
	if err != nil || p.EndSession == "" {
		http.Redirect(w, r, to, http.StatusFound)
		return
	}
	v := url.Values{"post_logout_redirect_uri": {strings.TrimSuffix(s.Public, "/") + to}, "client_id": {st.Client}}
	if st.ID != "" {
		v.Set("id_token_hint", st.ID)
	}
	http.Redirect(w, r, p.EndSession+"?"+v.Encode(), http.StatusFound)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// backchannel is POST /auth/backchannel-logout (OpenID Connect
// Back-Channel Logout): the provider names a session it ended; the engine
// stops serving it.
func (s *Sessions) backchannel(w http.ResponseWriter, r *http.Request) {
	if s.init() != nil || s.OIDC == nil {
		http.Error(w, "not configured", http.StatusNotImplemented)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	claims, _, err := s.OIDC.Verify(r.Context(), r.PostForm.Get("logout_token"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	events, _ := claims["events"].(map[string]any)
	sid, _ := claims["sid"].(string)
	if _, ok := events["http://schemas.openid.net/event/backchannel-logout"]; !ok || sid == "" {
		http.Error(w, "not a logout token with a session", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	now := s.now()
	for k, at := range s.revoked {
		if now.Sub(at) > 24*time.Hour {
			delete(s.revoked, k)
		}
	}
	s.revoked[sid] = now
	for k, c := range s.tokens {
		if c.sid == sid {
			delete(s.tokens, k)
		}
	}
	s.mu.Unlock()
	s.log().Info("session ended by the identity provider", "sid", sid)
	w.WriteHeader(http.StatusOK)
}

func (s *Sessions) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

// setCookie seals v into an httpOnly cookie; maxAge 0 — a session cookie.
func (s *Sessions) setCookie(w http.ResponseWriter, name, path string, maxAge int, v any) error {
	plain, err := json.Marshal(v)
	if err != nil {
		return err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	sealed := base64.RawURLEncoding.EncodeToString(s.aead.Seal(nonce, nonce, plain, []byte(name)))
	if len(sealed) > 4000 {
		return fmt.Errorf("session: the cookie is %d bytes, more than browsers keep", len(sealed))
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: sealed, Path: path, MaxAge: maxAge, HttpOnly: true,
		Secure: strings.HasPrefix(s.Public, "https:"), SameSite: http.SameSiteLaxMode})
	return nil
}

func (s *Sessions) readCookie(r *http.Request, name string, v any) bool {
	c, err := r.Cookie(name)
	if err != nil {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil || len(b) < s.aead.NonceSize() {
		return false
	}
	plain, err := s.aead.Open(nil, b[:s.aead.NonceSize()], b[s.aead.NonceSize():], []byte(name))
	return err == nil && json.Unmarshal(plain, v) == nil
}

func (s *Sessions) clearCookie(w http.ResponseWriter, name, path string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: path, MaxAge: -1, HttpOnly: true,
		Secure: strings.HasPrefix(s.Public, "https:"), SameSite: http.SameSiteLaxMode})
}

func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
