package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Issuers are the OpenID Connect providers the engine trusts (reasonr-auth
// plan 0035): one issuer, or a pattern with {tenant} where each tenant has
// its own (a Keycloak realm per tenant: https://sso/realms/{tenant}). A
// provider's endpoints and keys come from its discovery document, cached.
type Issuers struct {
	// Pattern is the issuer, with {tenant} at most once.
	Pattern string
	Client  *http.Client  // nil — http.DefaultClient
	TTL     time.Duration // the discovery document's cache; 0 — 1 h
	// Internal is the issuer's origin as the engine reaches it
	// (http://keycloak:8180) where it differs from the public one the
	// tokens name: the discovery, the keys and the token endpoint are
	// fetched there; the browser's endpoints stay public. "" — the
	// issuer's own.
	Internal string

	mu        sync.Mutex
	providers map[string]*Provider
}

// Provider is an issuer's discovery document (/.well-known/openid-configuration).
type Provider struct {
	Issuer string
	// Tenant is the tenant the issuer names; "" — a single issuer.
	Tenant        port.Tenant
	Authorization string // authorization_endpoint
	Token         string // token_endpoint
	EndSession    string // end_session_endpoint; "" — none
	Keys          *JWKS  // jwks_uri

	fetched time.Time
}

const tenantMark = "{tenant}"

// Tenant matches an issuer against the pattern: the tenant it names
// (letters, digits, '.', '_', '-'), "" for a single issuer.
func (is *Issuers) Tenant(iss string) (port.Tenant, bool) {
	before, after, ok := strings.Cut(is.Pattern, tenantMark)
	if !ok {
		return "", iss == is.Pattern
	}
	if !strings.HasPrefix(iss, before) || !strings.HasSuffix(iss, after) || len(iss) <= len(before)+len(after) {
		return "", false
	}
	t := iss[len(before) : len(iss)-len(after)]
	for _, r := range t {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return "", false
		}
	}
	return port.Tenant(t), true
}

// Issuer is the tenant's issuer.
func (is *Issuers) Issuer(t port.Tenant) string {
	return strings.Replace(is.Pattern, tenantMark, string(t), 1)
}

// PerTenant reports whether each tenant has its own issuer.
func (is *Issuers) PerTenant() bool { return strings.Contains(is.Pattern, tenantMark) }

// Provider returns the discovery document of a trusted issuer. An issuer
// that is unavailable keeps its previous document.
func (is *Issuers) Provider(ctx context.Context, iss string) (*Provider, error) {
	tenant, ok := is.Tenant(iss)
	if !ok {
		return nil, fmt.Errorf("issuer %q is not trusted", iss)
	}
	ttl := is.TTL
	if ttl == 0 {
		ttl = time.Hour
	}
	is.mu.Lock()
	defer is.mu.Unlock()
	p := is.providers[iss]
	if p != nil && time.Since(p.fetched) < ttl {
		return p, nil
	}
	fresh, err := is.discover(ctx, iss)
	if err != nil {
		if p != nil {
			return p, nil
		}
		return nil, err
	}
	fresh.Tenant = tenant
	if p != nil && p.Keys.URL == fresh.Keys.URL {
		fresh.Keys = p.Keys // the keys it has fetched stay
	}
	if is.providers == nil {
		is.providers = map[string]*Provider{}
	}
	is.providers[iss] = fresh
	return fresh, nil
}

// backchannel is a URL of the issuer iss as the engine reaches it.
func (is *Issuers) backchannel(u, iss string) string {
	if is.Internal == "" {
		return u
	}
	pu, err := url.Parse(iss)
	if err != nil {
		return u
	}
	public := pu.Scheme + "://" + pu.Host
	if rest, ok := strings.CutPrefix(u, public); ok {
		return strings.TrimSuffix(is.Internal, "/") + rest
	}
	return u
}

func (is *Issuers) discover(ctx context.Context, iss string) (*Provider, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, is.backchannel(strings.TrimSuffix(iss, "/")+"/.well-known/openid-configuration", iss), nil)
	if err != nil {
		return nil, err
	}
	client := is.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("OIDC discovery: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OIDC discovery of %s: HTTP %d", iss, resp.StatusCode)
	}
	var doc struct {
		Issuer        string `json:"issuer"`
		Authorization string `json:"authorization_endpoint"`
		Token         string `json:"token_endpoint"`
		EndSession    string `json:"end_session_endpoint"`
		JWKS          string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("OIDC discovery of %s: %w", iss, err)
	}
	if doc.Issuer != iss || doc.JWKS == "" || doc.Token == "" {
		return nil, fmt.Errorf("OIDC discovery of %s: the document names issuer %q, jwks_uri %q", iss, doc.Issuer, doc.JWKS)
	}
	return &Provider{Issuer: iss, Authorization: doc.Authorization, Token: is.backchannel(doc.Token, iss), EndSession: doc.EndSession,
		Keys: &JWKS{URL: is.backchannel(doc.JWKS, iss), Client: is.Client}, fetched: time.Now()}, nil
}

// OIDC authenticates by an OpenID Connect provider's access token
// (Authorization: Bearer): the token's issuer must be a trusted one, and
// with an issuer per tenant it names the tenant. The keys come from the
// issuer's discovery document; the claims map to the caller as with JWT.
type OIDC struct {
	Issuers  *Issuers
	Audience string // "" — not checked
	Claims   Claims // the actor and the roles; the tenant comes from the issuer
	// Machine is the claim of a service account's token (Keycloak's
	// client_id): such a caller is an external system with its roles, no
	// actor; "" — every token is a person's.
	Machine string
	Leeway  time.Duration
	Now     func() time.Time
	Catalog kind.Catalog
}

var _ ports.Authenticator = (*OIDC)(nil)

// Authenticate checks the token and builds the caller in its issuer's tenant.
func (o *OIDC) Authenticate(ctx context.Context, cred ports.Credentials, a *reasonr.Arena) (port.Tenant, reasonr.Caller, error) {
	claims, p, err := o.Verify(ctx, cred.Token)
	if err != nil {
		return "", reasonr.Caller{}, err
	}
	j := &JWT{Claims: o.Claims}
	id := j.identity(claims)
	if p.Tenant != "" {
		id.Tenant = p.Tenant
	}
	if o.Machine != "" && claims[o.Machine] != nil {
		id.ActorType, id.ActorID = "", ""
	}
	c, err := id.Caller(o.Catalog, a)
	return id.Tenant, c, err
}

// Verify checks a token of a trusted issuer: the signature by the issuer's
// keys, the times, the issuer and the audience.
func (o *OIDC) Verify(ctx context.Context, token string) (map[string]any, *Provider, error) {
	iss, err := unverifiedIssuer(token)
	if err != nil {
		return nil, nil, err
	}
	p, err := o.Issuers.Provider(ctx, iss)
	if err != nil {
		return nil, nil, unauthenticated("%v", err)
	}
	j := &JWT{Keys: p.Keys, Issuer: iss, Audience: o.Audience, Leeway: o.Leeway, Now: o.Now}
	claims, err := j.Verify(ctx, token)
	if err != nil {
		return nil, nil, err
	}
	return claims, p, nil
}

// unverifiedIssuer reads iss before the signature is checked: it only
// chooses whose keys check it.
func unverifiedIssuer(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", unauthenticated("the token is not a JWT")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", unauthenticated("a token part is not base64url")
	}
	var c struct {
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(b, &c); err != nil || c.Iss == "" {
		return "", unauthenticated("the token names no issuer")
	}
	return c.Iss, nil
}

// Either tries authenticators of one scheme in turn (jwt for the
// integration service and oidc for people both use Bearer): the first that
// accepts the credentials wins; otherwise the first one's error.
type Either []ports.Authenticator

var _ ports.Authenticator = Either(nil)

func (e Either) Authenticate(ctx context.Context, cred ports.Credentials, a *reasonr.Arena) (port.Tenant, reasonr.Caller, error) {
	var first error
	for _, au := range e {
		t, c, err := au.Authenticate(ctx, cred, a)
		if err == nil {
			return t, c, nil
		}
		if first == nil {
			first = err
		}
	}
	return "", reasonr.Caller{}, first
}
