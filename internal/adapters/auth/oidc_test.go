package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// realms is a fake identity provider with a realm per tenant: each realm
// its own discovery document and key (Keycloak's layout).
type realms struct {
	srv       *httptest.Server
	keys      map[string]*rsa.PrivateKey
	discovery atomic.Int32
	// public is the origin the tokens and the discovery name, when it is not
	// the server's (a split horizon); "" — the server's.
	public string
}

func newRealms(t *testing.T, names ...string) *realms {
	r := &realms{keys: map[string]*rsa.PrivateKey{}}
	for _, n := range names {
		r.keys[n], _ = rsa.GenerateKey(rand.Reader, 2048)
	}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		realm, rest, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/realms/"), "/")
		key := r.keys[realm]
		if key == nil {
			http.NotFound(w, req)
			return
		}
		iss := r.issuer(realm)
		switch rest {
		case ".well-known/openid-configuration":
			r.discovery.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": iss, "jwks_uri": iss + "/certs",
				"authorization_endpoint": iss + "/auth", "token_endpoint": iss + "/token", "end_session_endpoint": iss + "/logout"})
		case "certs":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kty": "RSA", "kid": realm, "n": b64(key.N.Bytes()), "e": "AQAB"}}})
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *realms) issuer(realm string) string {
	if r.public != "" {
		return r.public + "/realms/" + realm
	}
	return r.srv.URL + "/realms/" + realm
}

// token is an access token of the realm signed with the key of signer.
func (r *realms) token(realm, signer string, extra map[string]any) string {
	c := claims(map[string]any{"iss": r.issuer(realm), "actor_type": nil})
	for k, v := range extra {
		c[k] = v
	}
	return must(SignWith("RS256", signer, c, func(signed []byte) ([]byte, error) {
		d := sha256.Sum256(signed)
		return rsa.SignPKCS1v15(rand.Reader, r.keys[signer], crypto.SHA256, d[:])
	}))
}

// TestOIDC: with a realm per tenant the token's issuer names the tenant;
// the keys come from that realm's discovery, read once; tokens of
// another realm's key, of an untrusted issuer or with a malformed tenant
// are refused.
func TestOIDC(t *testing.T) {
	r := newRealms(t, "default", "acme")
	o := &OIDC{Issuers: &Issuers{Pattern: r.srv.URL + "/realms/{tenant}"}, Claims: Claims{FixedActor: "Keeper"},
		Now: func() time.Time { return now }, Catalog: catalog(t)}
	a := reasonr.NewArena()
	for _, realm := range []string{"acme", "default", "acme"} {
		tenant, c, err := o.Authenticate(context.Background(), ParseAuthorization("Bearer "+r.token(realm, realm, nil)), a)
		if err != nil || tenant != port.Tenant(realm) || c.Subject.Kind != reasonr.KindID || len(c.Roles) != 1 {
			t.Fatalf("%s: %q %+v %v", realm, tenant, c, err)
		}
	}
	if n := r.discovery.Load(); n != 2 {
		t.Errorf("discovery read %d times, want once per realm", n)
	}
	if p, _ := o.Issuers.Provider(context.Background(), r.issuer("acme")); p == nil || p.Token != r.issuer("acme")+"/token" || p.EndSession == "" {
		t.Errorf("the provider's endpoints: %+v", p)
	}
	if got := o.Issuers.Issuer("acme"); got != r.issuer("acme") {
		t.Errorf("the tenant's issuer: %s", got)
	}

	for name, tok := range map[string]string{
		"another realm's key": r.token("acme", "default", nil),
		"no such realm":       r.token("acme", "acme", map[string]any{"iss": r.issuer("nobody")}),
		"untrusted issuer":    r.token("acme", "acme", map[string]any{"iss": "https://evil.example/realms/acme"}),
		"tenant with a slash": r.token("acme", "acme", map[string]any{"iss": r.srv.URL + "/realms/a/b"}),
		"expired":             r.token("acme", "acme", map[string]any{"exp": now.Add(-time.Minute).Unix()}),
		"no issuer":           r.token("acme", "acme", map[string]any{"iss": ""}),
	} {
		if _, _, err := o.Authenticate(context.Background(), ports.Credentials{Scheme: "Bearer", Token: tok}, a); !errors.Is(err, ports.ErrUnauthenticated) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A service account's token (client_id): an external system, roles and no actor.
	machine := &OIDC{Issuers: o.Issuers, Claims: Claims{FixedActor: "Keeper"}, Machine: "client_id", Now: o.Now, Catalog: o.Catalog}
	tenant, c, err := machine.Authenticate(context.Background(), ParseAuthorization("Bearer "+r.token("acme", "acme", map[string]any{"client_id": "system-stripe"})), a)
	if err != nil || tenant != "acme" || c.Subject.Kind != reasonr.KindNone || len(c.Roles) != 1 {
		t.Fatalf("a service account: %q %+v %v", tenant, c, err)
	}
	if _, c, _ := machine.Authenticate(context.Background(), ParseAuthorization("Bearer "+r.token("acme", "acme", nil)), a); c.Subject.Kind != reasonr.KindID {
		t.Fatalf("a person's token is a person's: %+v", c)
	}

	// A single issuer: the tenant comes from nowhere else, the default one.
	single := &OIDC{Issuers: &Issuers{Pattern: r.issuer("acme")}, Claims: Claims{FixedActor: "Keeper"}, Now: o.Now, Catalog: o.Catalog}
	if tenant, _, err := single.Authenticate(context.Background(), ParseAuthorization("Bearer "+r.token("acme", "acme", nil)), a); err != nil || tenant != port.DefaultTenant {
		t.Fatalf("a single issuer: %q %v", tenant, err)
	}
	if _, _, err := single.Authenticate(context.Background(), ParseAuthorization("Bearer "+r.token("default", "default", nil)), a); err == nil {
		t.Fatal("a single issuer trusts another realm")
	}
}

// TestEither: authenticators of one scheme in turn; the first error.
func TestEither(t *testing.T) {
	r := newRealms(t, "acme")
	secret := []byte("integrations")
	e := Either{
		&JWT{Keys: StaticKey{secret}, Claims: Claims{ActorType: "actor_type"}, Now: func() time.Time { return now }, Catalog: catalog(t)},
		&OIDC{Issuers: &Issuers{Pattern: r.srv.URL + "/realms/{tenant}"}, Claims: Claims{FixedActor: "Keeper"}, Now: func() time.Time { return now }, Catalog: catalog(t)},
	}
	a := reasonr.NewArena()
	if tenant, _, err := e.Authenticate(context.Background(), ParseAuthorization("Bearer "+r.token("acme", "acme", nil)), a); err != nil || tenant != "acme" {
		t.Fatalf("the second accepts: %q %v", tenant, err)
	}
	if _, _, err := e.Authenticate(context.Background(), ParseAuthorization("Bearer "+must(Sign(claims(nil), secret))), a); err != nil {
		t.Fatalf("the first accepts: %v", err)
	}
	if _, _, err := e.Authenticate(context.Background(), ParseAuthorization("Bearer x.y.z"), a); !errors.Is(err, ports.ErrUnauthenticated) {
		t.Fatalf("neither: %v", err)
	}
}

// TestOIDCInternal: the tokens name the public issuer, which does not
// resolve inside; the engine reads the discovery, the keys and the token
// endpoint at the internal origin, and sends browsers to the public one.
func TestOIDCInternal(t *testing.T) {
	r := newRealms(t, "acme")
	r.public = "http://sso.example.test"
	o := &OIDC{Issuers: &Issuers{Pattern: r.public + "/realms/{tenant}", Internal: r.srv.URL}, Claims: Claims{FixedActor: "Keeper"},
		Now: func() time.Time { return now }, Catalog: catalog(t)}
	tenant, _, err := o.Authenticate(context.Background(), ParseAuthorization("Bearer "+r.token("acme", "acme", nil)), reasonr.NewArena())
	if err != nil || tenant != "acme" {
		t.Fatalf("the public issuer's token: %q %v", tenant, err)
	}
	p, err := o.Issuers.Provider(context.Background(), r.issuer("acme"))
	if err != nil || p.Token != r.srv.URL+"/realms/acme/token" || p.Authorization != r.public+"/realms/acme/auth" {
		t.Fatalf("the endpoints: %+v %v", p, err)
	}
}
