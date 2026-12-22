package auth

import (
	"context"
	"fmt"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Impersonation lets a caller with one of Roles act as an actor of the
// model (X-Reasonr-Act-As: Type:id): an administrator works in an app as
// one of its users. The actor gets no roles, so acting as someone never
// gives more than that person has; a caller already acting as someone
// never gets here again. In the server's test mode (Any) any caller may:
// the test sign-in lets them be anyone anyway.
type Impersonation struct {
	Catalog kind.Catalog
	Roles   []string // impersonation.roles
	Any     bool
}

var _ ports.Impersonator = (*Impersonation)(nil)

// ActAs checks that by may act as someone and builds the actor's caller in
// by's tenant.
func (m *Impersonation) ActAs(_ context.Context, tenant port.Tenant, by reasonr.Caller, actor string, a *reasonr.Arena) (reasonr.Caller, error) {
	if !m.Any && !m.allowed(tenant, by) {
		return reasonr.Caller{}, fmt.Errorf("%w: acting as another actor needs one of the roles %s", ports.ErrForbidden, strings.Join(m.Roles, ", "))
	}
	typ, ident, ok := strings.Cut(actor, ":")
	if !ok || typ == "" || ident == "" {
		return reasonr.Caller{}, unauthenticated("%s: expected Type:id", ports.ActAsHeader)
	}
	id := Identity{Tenant: tenant, ActorType: typ, ActorID: ident}
	return id.Caller(m.Catalog, a)
}

// May reports whether by may act as someone in the tenant.
func (m *Impersonation) May(tenant port.Tenant, by reasonr.Caller) bool {
	return m.Any || m.allowed(tenant, by)
}

// allowed: by has one of the roles, compared by the tenant's model as the
// caller's roles are (Schema.Role).
func (m *Impersonation) allowed(tenant port.Tenant, by reasonr.Caller) bool {
	if len(m.Roles) == 0 {
		return false
	}
	s, err := m.Catalog.Schema(tenant)
	for _, r := range by.Roles {
		for _, want := range m.Roles {
			if err == nil {
				want = s.Role(want)
			}
			if r == want {
				return true
			}
		}
	}
	return false
}

// ActingText is how a log names an actor acting for another caller.
func ActingText(a *reasonr.Arena, actor, by reasonr.Caller) string {
	return CallerText(a, actor) + " (acting: " + CallerText(a, by) + ")"
}

// CallerText is a caller in a log: the actor id and the roles.
func CallerText(a *reasonr.Arena, c reasonr.Caller) string {
	var b strings.Builder
	if c.Subject.Kind != reasonr.KindNone {
		b.WriteString(a.Format(c.Subject))
	}
	for _, r := range c.Roles {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("role=" + r)
	}
	return b.String()
}
