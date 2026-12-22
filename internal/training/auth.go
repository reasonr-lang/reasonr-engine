package training

import (
	"context"
	"fmt"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Person is the caller's part of their training tenants' names: the actor
// they are, "Type:id"; "" — a caller with no actor (roles alone), who has
// no training tenant.
func Person(s *reasonr.Schema, a *reasonr.Arena, c reasonr.Caller) string {
	if c.Subject.Kind != reasonr.KindID || s == nil {
		return ""
	}
	ti := s.Type(c.Subject.Type)
	if ti == nil {
		return ""
	}
	b, err := codecs.JSONOf(s, codecs.Options{}).Append(nil, a, reasonr.Type{Kind: reasonr.KindID, Ref: c.Subject.Type}, c.Subject)
	if err != nil {
		return ""
	}
	return ti.Name + ":" + string(b)
}

// Auth admits a person to their own training tenant: the request names it
// (X-Reasonr-Tenant, a WebSocket's tenant.<name>) with the person's own
// credentials of their home tenant. Any other request goes to Next as is.
type Auth struct {
	Next    ports.Authenticator
	Catalog kind.Catalog
}

var _ ports.Authenticator = Auth{}

// Unwrap is the authentication at home.
func (au Auth) Unwrap() ports.Authenticator { return au.Next }

// Authenticate authenticates the caller at home, then moves them to the
// training tenant they named when it is theirs.
func (au Auth) Authenticate(ctx context.Context, cred ports.Credentials, a *reasonr.Arena) (port.Tenant, reasonr.Caller, error) {
	want := cred.Tenant
	if !Is(want) {
		return au.Next.Authenticate(ctx, cred, a)
	}
	cred.Tenant = ""
	home, c, err := au.Next.Authenticate(ctx, cred, a)
	if err != nil || home == want {
		return home, c, err
	}
	s, err := au.Catalog.Schema(home)
	if err != nil {
		return "", reasonr.Caller{}, err
	}
	if !Admits(home, Person(s, a, c), want) {
		return "", reasonr.Caller{}, fmt.Errorf("%w: the training tenant %s is not the caller's", ports.ErrForbidden, want)
	}
	c.Tenant = string(want)
	return want, c, nil
}
