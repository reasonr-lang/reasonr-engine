package session

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Sign-in by phone on the app's own screens (reasonr-auth plan 0035,
// §4.9, D5). The engine is a small OpenID Connect provider of verified
// phones; the identity provider (Keycloak) brokers a customer app's
// sign-in to it, so people never see the identity provider's pages:
//
//  1. the app asks the phone and goes to /auth/login with it as the hint;
//  2. the identity provider passes the person to /auth/phone/authorize;
//  3. the engine sends a code through an SMS verification service and
//     returns the person to the app, which asks the code
//     (/auth/phone/state, /auth/phone/start, /auth/phone/verify);
//  4. the identity provider exchanges the engine's code for an ID token
//     with the verified phone (/auth/phone/token), makes or finds the
//     user, and the sign-in ends as any other (/auth/callback).
//
// The provider's client is the identity provider: it authenticates with
// its own key (private_key_jwt, the realm's keys). The engine signs the ID
// tokens with its key (/.well-known/jwks.json).

// PhoneVerifier checks that a person has a phone: it makes a code, sends
// it, checks it and limits the attempts (Twilio Verify and the like).
type PhoneVerifier interface {
	Send(ctx context.Context, phone string) error
	Check(ctx context.Context, phone, code string) (bool, error)
}

// TestVerifier is test mode's: no text goes out, and the code is TestCode.
type TestVerifier struct{ Log *slog.Logger }

// TestCode is the code of every phone in test mode.
const TestCode = "000000"

func (v TestVerifier) Send(_ context.Context, phone string) error {
	if v.Log != nil {
		v.Log.Info("test mode: no text is sent; the code is "+TestCode, "phone", phone)
	}
	return nil
}

func (TestVerifier) Check(_ context.Context, _, code string) (bool, error) {
	return code == TestCode, nil
}

// TokenSigner signs the ID tokens of the phone sign-in (auth.Signer).
type TokenSigner interface {
	Sign(claims map[string]any) (string, error)
}

// Phone is the phone sign-in: the verifier and the identity provider's
// client id.
type Phone struct {
	Verifier PhoneVerifier
	Client   string // "keycloak" by default
}

const phoneCookie = "reasonr_phone"

// phoneFlow is a phone sign-in under way: what the identity provider asked
// and where the person is.
type phoneFlow struct {
	Redirect string `json:"r"`
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Tenant   string `json:"t"`
	App      string `json:"a"`
	Phone    string `json:"p,omitempty"`
	Sent     bool   `json:"x,omitempty"`
}

// phoneCode is the engine's authorization code to the identity provider.
type phoneCode struct {
	Tenant   string `json:"t"`
	Phone    string `json:"p"`
	Nonce    string `json:"n"`
	Redirect string `json:"r"`
	Exp      int64  `json:"e"`
	ID       string `json:"i"`
}

func (s *Sessions) phoneClientID() string {
	if s.Phone != nil && s.Phone.Client != "" {
		return s.Phone.Client
	}
	return "keycloak"
}

func (s *Sessions) phoneIssuer() string { return strings.TrimSuffix(s.Public, "/") + "/auth/phone" }

func (s *Sessions) phoneRoutes(mux *http.ServeMux) {
	on := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if s.Phone == nil || s.Phone.Verifier == nil {
				http.NotFound(w, r)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /auth/phone/.well-known/openid-configuration", on(s.phoneDiscovery))
	mux.HandleFunc("GET /auth/phone/authorize", on(s.phoneAuthorize))
	mux.HandleFunc("GET /auth/phone/state", on(s.phoneState))
	mux.HandleFunc("POST /auth/phone/start", on(s.phoneStart))
	mux.HandleFunc("POST /auth/phone/verify", on(s.phoneVerify))
	mux.HandleFunc("POST /auth/phone/token", on(s.phoneToken))
}

func (s *Sessions) phoneDiscovery(w http.ResponseWriter, _ *http.Request) {
	iss := s.phoneIssuer()
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer": iss, "authorization_endpoint": iss + "/authorize", "token_endpoint": iss + "/token",
		"jwks_uri":                              strings.TrimSuffix(s.Public, "/") + "/.well-known/jwks.json",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"ES256"},
		"token_endpoint_auth_methods_supported": []string{"private_key_jwt"},
		"claims_supported":                      []string{"sub", "phone_number", "phone_number_verified"},
	})
}

// phoneAuthorize is the identity provider's authorization request: the
// person goes to the app they started from, which asks the code. A hint
// is the phone the app asked; its code goes out at once.
func (s *Sessions) phoneAuthorize(w http.ResponseWriter, r *http.Request) {
	if s.init() != nil || s.OIDC == nil || s.Phone == nil {
		http.Error(w, "the phone sign-in is not configured", http.StatusNotImplemented)
		return
	}
	q := r.URL.Query()
	if q.Get("client_id") != s.phoneClientID() || q.Get("response_type") != "code" {
		http.Error(w, "an unknown client or response type", http.StatusBadRequest)
		return
	}
	redirect := q.Get("redirect_uri")
	iss, _, ok := strings.Cut(redirect, "/broker/")
	tenant, trusted := s.OIDC.Issuers.Tenant(iss)
	if !ok || !trusted {
		http.Error(w, "redirect_uri: not a broker endpoint of a trusted identity provider", http.StatusBadRequest)
		return
	}
	var l login
	if !s.readCookie(r, loginCookie, &l) {
		http.Error(w, "start signing in from the app", http.StatusBadRequest)
		return
	}
	f := phoneFlow{Redirect: redirect, State: q.Get("state"), Nonce: q.Get("nonce"), Tenant: string(cmpTenant(tenant, l.Tenant)), App: l.App}
	if p, ok := normalPhone(q.Get("login_hint")); ok {
		if err := s.Phone.Verifier.Send(r.Context(), p); err != nil {
			s.log().Warn("the code is not sent", "error", err.Error())
		} else {
			f.Phone, f.Sent = p, true
		}
	}
	if err := s.setCookie(w, phoneCookie, "/auth/", 600, f); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/ui/"+url.PathEscape(l.App)+"/?_phone=1", http.StatusFound)
}

func cmpTenant(t port.Tenant, fallback string) port.Tenant {
	if t != "" {
		return t
	}
	if fallback != "" {
		return port.Tenant(fallback)
	}
	return port.DefaultTenant
}

// phoneState is GET /auth/phone/state: the sign-in under way, for the app.
func (s *Sessions) phoneState(w http.ResponseWriter, r *http.Request) {
	var f phoneFlow
	if s.init() != nil || !s.readCookie(r, phoneCookie, &f) {
		http.Error(w, "no phone sign-in under way", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"app": f.App, "phone": f.Phone, "sent": f.Sent})
}

// phoneStart is POST /auth/phone/start {phone}: the code goes to the phone.
func (s *Sessions) phoneStart(w http.ResponseWriter, r *http.Request) {
	var f phoneFlow
	if s.init() != nil || r.Header.Get(Header) == "" || !s.readCookie(r, phoneCookie, &f) {
		http.Error(w, "no phone sign-in under way", http.StatusBadRequest)
		return
	}
	var in struct{ Phone string }
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&in)
	p, ok := normalPhone(in.Phone)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "phone"})
		return
	}
	if err := s.Phone.Verifier.Send(r.Context(), p); err != nil {
		s.log().Warn("the code is not sent", "error", err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "unsent"})
		return
	}
	f.Phone, f.Sent = p, true
	if err := s.setCookie(w, phoneCookie, "/auth/", 600, f); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"phone": p, "sent": true})
}

// phoneVerify is POST /auth/phone/verify {code}: a right code gives the
// identity provider's redirect with the engine's code.
func (s *Sessions) phoneVerify(w http.ResponseWriter, r *http.Request) {
	var f phoneFlow
	if s.init() != nil || r.Header.Get(Header) == "" || !s.readCookie(r, phoneCookie, &f) || !f.Sent {
		http.Error(w, "no code was sent", http.StatusBadRequest)
		return
	}
	var in struct{ Code string }
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&in)
	ok, err := s.Phone.Verifier.Check(r.Context(), f.Phone, strings.TrimSpace(in.Code))
	if err != nil {
		s.log().Warn("the code is not checked", "error", err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "unchecked"})
		return
	}
	if !ok {
		s.Meter.Add(obs.SignInsTotal, port.Tenant(f.Tenant), 1, "phone", obs.Failed)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "code"})
		return
	}
	s.Meter.Add(obs.SignInsTotal, port.Tenant(f.Tenant), 1, "phone", obs.OK)
	code, err := s.seal(phoneCode{Tenant: f.Tenant, Phone: f.Phone, Nonce: f.Nonce, Redirect: f.Redirect,
		Exp: s.now().Add(time.Minute).Unix(), ID: random(12)})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.clearCookie(w, phoneCookie, "/auth/")
	v := url.Values{"code": {code}}
	if f.State != "" {
		v.Set("state", f.State)
	}
	sep := "?"
	if strings.Contains(f.Redirect, "?") {
		sep = "&"
	}
	writeJSON(w, http.StatusOK, map[string]string{"redirect": f.Redirect + sep + v.Encode()})
}

// phoneToken is POST /auth/phone/token: the identity provider exchanges
// the code, authenticated by its realm's key, for the verified phone.
func (s *Sessions) phoneToken(w http.ResponseWriter, r *http.Request) {
	if s.init() != nil || s.OIDC == nil {
		http.Error(w, "not configured", http.StatusNotImplemented)
		return
	}
	if err := r.ParseForm(); err != nil {
		tokenError(w, "invalid_request")
		return
	}
	form := r.PostForm
	var c phoneCode
	if form.Get("grant_type") != "authorization_code" || !s.unseal(form.Get("code"), &c) || s.now().Unix() > c.Exp ||
		form.Get("redirect_uri") != c.Redirect {
		tokenError(w, "invalid_grant")
		return
	}
	if err := s.phoneClient(r.Context(), port.Tenant(c.Tenant), form); err != nil {
		s.log().Warn("the phone sign-in's client is refused", "error", err.Error())
		tokenError(w, "invalid_client")
		return
	}
	if !s.firstUse(c.ID, time.Unix(c.Exp, 0)) {
		tokenError(w, "invalid_grant")
		return
	}
	signer, ok := s.Signer.(TokenSigner)
	if !ok {
		http.Error(w, "the engine has no key to sign with", http.StatusInternalServerError)
		return
	}
	now := s.now()
	id, err := signer.Sign(map[string]any{"iss": s.phoneIssuer(), "sub": c.Phone, "aud": s.phoneClientID(), "nonce": c.Nonce,
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "phone_number": c.Phone, "phone_number_verified": true})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"access_token": id, "id_token": id, "token_type": "Bearer", "expires_in": 300})
}

// phoneClient checks the identity provider's client assertion: signed by
// the keys of the tenant's realm, for this client.
func (s *Sessions) phoneClient(ctx context.Context, tenant port.Tenant, form url.Values) error {
	if form.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" {
		return errors.New("a client assertion is needed")
	}
	p, err := s.OIDC.Issuers.Provider(ctx, s.OIDC.Issuers.Issuer(tenant))
	if err != nil {
		return err
	}
	j := &auth.JWT{Keys: p.Keys, Now: s.OIDC.Now, Leeway: time.Minute}
	claims, err := j.Verify(ctx, form.Get("client_assertion"))
	if err != nil {
		return err
	}
	if claims["iss"] != s.phoneClientID() || claims["sub"] != s.phoneClientID() {
		return fmt.Errorf("the assertion is of %v, not of %s", claims["sub"], s.phoneClientID())
	}
	return nil
}

// firstUse reports whether a code is used the first time (on this instance).
func (s *Sessions) firstUse(id string, until time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used == nil {
		s.used = map[string]time.Time{}
	}
	now := s.now()
	for k, t := range s.used {
		if now.After(t) {
			delete(s.used, k)
		}
	}
	if _, ok := s.used[id]; ok {
		return false
	}
	s.used[id] = until
	return true
}

func tokenError(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// normalPhone is a phone in E.164: "+" and 8 to 15 digits; spaces,
// dashes and brackets go.
func normalPhone(s string) (string, bool) {
	var b strings.Builder
	for i, r := range strings.TrimSpace(s) {
		switch {
		case r == '+' && i == 0:
			b.WriteRune(r)
		case unicode.IsDigit(r):
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '(' || r == ')' || r == '.':
		default:
			return "", false
		}
	}
	p := b.String()
	if !strings.HasPrefix(p, "+") || len(p) < 9 || len(p) > 16 {
		return "", false
	}
	return p, true
}

// seal encrypts a value into text (the engine's codes); unseal reads it.
func (s *Sessions) seal(v any) (string, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nonce, nonce, plain, []byte("reasonr_code"))), nil
}

func (s *Sessions) unseal(text string, v any) bool {
	b, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil || len(b) < s.aead.NonceSize() {
		return false
	}
	plain, err := s.aead.Open(nil, b[:s.aead.NonceSize()], b[s.aead.NonceSize():], []byte("reasonr_code"))
	return err == nil && json.Unmarshal(plain, v) == nil
}
