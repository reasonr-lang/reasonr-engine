// Package auth holds the transport authenticators (RFC §30–31): JWT
// (HS256, RS256, ES256; static keys or keys from JWKS with a cache), static
// API keys of external systems and the test scheme (only in the server's
// test mode). Each determines the data tenant and the caller: an actor
// (type and id) and roles.
package auth

import (
	"context"
	"fmt"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Chain chooses an authenticator by the credentials scheme: Bearer — JWT,
// ApiKey — keys, Test — the test one. A scheme without an authenticator is
// ports.ErrUnauthenticated.
type Chain map[string]ports.Authenticator

var _ ports.Authenticator = Chain(nil)

// Authenticate passes the credentials to the authenticator of their scheme.
func (c Chain) Authenticate(ctx context.Context, cred ports.Credentials, a *reasonr.Arena) (port.Tenant, reasonr.Caller, error) {
	for scheme, au := range c {
		if strings.EqualFold(scheme, cred.Scheme) {
			return au.Authenticate(ctx, cred, a)
		}
	}
	return "", reasonr.Caller{}, unauthenticated("scheme %q is not supported", cred.Scheme)
}

// ParseAuthorization parses the Authorization header: "Scheme token".
func ParseAuthorization(h string) ports.Credentials {
	scheme, token, _ := strings.Cut(strings.TrimSpace(h), " ")
	return ports.Credentials{Scheme: scheme, Token: strings.TrimSpace(token)}
}

func unauthenticated(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ports.ErrUnauthenticated, fmt.Sprintf(format, args...))
}

// Identity is what the authenticator learned about the caller, before
// resolving it by the tenant's model.
type Identity struct {
	Tenant    port.Tenant
	ActorType string // the actor type name; "" — not an actor
	ActorID   string // the actor id in text form (jsonv.DecodeIDText)
	Roles     []string
}

// Caller builds the caller by the tenant's model from the catalog: the
// actor must be an actor type of the model, its id readable by the type's strategy.
func (id *Identity) Caller(catalog kind.Catalog, a *reasonr.Arena) (reasonr.Caller, error) {
	c := reasonr.Caller{Kind: reasonr.CallerUser, Subject: reasonr.None, Roles: id.Roles, Tenant: string(id.Tenant)}
	s, err := catalog.Schema(id.Tenant)
	if err == nil && len(id.Roles) > 0 {
		// Model roles are shared by the project (admin); a name from
		// authentication is checked against the schema (Schema.Role).
		c.Roles = make([]string, len(id.Roles))
		for i, r := range id.Roles {
			c.Roles[i] = s.Role(r)
		}
	}
	if id.ActorType == "" {
		return c, nil
	}
	if err != nil {
		return c, unauthenticated("%v", err)
	}
	ti := s.Lookup(id.ActorType)
	if ti == nil || ti.Kind != reasonr.TypeActor {
		return c, unauthenticated("%q is not an actor of the model", id.ActorType)
	}
	v, err := codecs.JSONOf(s, codecs.Options{}).DecodeIDText(a, ti.Ref, id.ActorID)
	if err != nil {
		return c, unauthenticated("actor id of %s: %v", ti.Name, err)
	}
	c.Actor, c.Subject = ti.Ref, v
	return c, nil
}

// ZoneHeader carries the time zone of the caller's app: its browser's or
// its phone's (compiler plan 0047), callerZone in the model.
const ZoneHeader = "Reasonr-Zone"

// Zone is the caller's zone of a request: the header's, if it names an
// IANA zone; "" (UTC) otherwise.
func Zone(h string) string {
	if h == "" || len(h) > 64 {
		return ""
	}
	if _, err := time.LoadLocation(h); err != nil {
		return ""
	}
	return h
}

// Counted counts the authentications of an authenticator in
// reasonr_signins_total: Bearer tokens as token, API keys as machine;
// the test scheme is not counted.
type Counted struct {
	ports.Authenticator
	Meter *obs.Meter
}

// Unwrap is the authenticator counted.
func (c Counted) Unwrap() ports.Authenticator { return c.Authenticator }

// Authenticate authenticates and counts the outcome.
func (c Counted) Authenticate(ctx context.Context, cred ports.Credentials, a *reasonr.Arena) (port.Tenant, reasonr.Caller, error) {
	t, caller, err := c.Authenticator.Authenticate(ctx, cred, a)
	method := ""
	switch strings.ToLower(cred.Scheme) {
	case "bearer":
		method = "token"
	case "apikey":
		method = "machine"
	}
	if method != "" {
		outcome := obs.OK
		if err != nil {
			outcome = obs.Failed
		}
		c.Meter.Add(obs.SignInsTotal, t, 1, method, outcome)
	}
	return t, caller, err
}
