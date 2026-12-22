package host

import (
	"context"
	"errors"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// tenantAnalytics are the analytics of tenants placed apart (compiler plan
// 0047, A8): a tenant named in tenants.<t>.analytics has its rows in a
// store of its own — a large client's cluster — and the others in the
// store of analytics:. The effect stream's units go each to its tenant's
// store; a search, a rebuild and a check read the tenant's.
type tenantAnalytics struct {
	def kind.Analytics // the tenants without their own; nil — none
	by  map[port.Tenant]kind.Analytics
}

var (
	_ kind.Analytics                      = (*tenantAnalytics)(nil)
	_ kind.AnalyticsRebuilder             = (*tenantAnalytics)(nil)
	_ interface{ UseReader(kind.Reader) } = (*tenantAnalytics)(nil)
)

// ForTenant is the store of a tenant's analytics; nil — none.
func (x *tenantAnalytics) ForTenant(t port.Tenant) kind.Analytics {
	if an, ok := x.by[t]; ok {
		return an
	}
	return x.def
}

func (x *tenantAnalytics) of(t port.Tenant) (kind.Analytics, error) {
	an := x.ForTenant(t)
	if an == nil {
		return nil, errors.New("an aggregate search needs the analytics store: set analytics in engine.yaml")
	}
	return an, nil
}

// AppendRows writes each unit's rows to its tenant's store, the units of a
// store in their order.
func (x *tenantAnalytics) AppendRows(ctx context.Context, units []kind.CommittedUnit) error {
	var order []kind.Analytics
	parts := map[kind.Analytics][]kind.CommittedUnit{}
	for _, u := range units {
		an := x.ForTenant(u.Tenant)
		if an == nil {
			continue
		}
		if _, seen := parts[an]; !seen {
			order = append(order, an)
		}
		parts[an] = append(parts[an], u)
	}
	for _, an := range order {
		if err := an.AppendRows(ctx, parts[an]); err != nil {
			return err
		}
	}
	return nil
}

func (x *tenantAnalytics) Aggregate(ctx context.Context, t port.Tenant, a *reasonr.Arena, s *reasonr.AggSpec) (reasonr.AggRows, error) {
	an, err := x.of(t)
	if err != nil {
		return reasonr.AggRows{}, err
	}
	return an.Aggregate(ctx, t, a, s)
}

func (x *tenantAnalytics) AggregateStream(ctx context.Context, t port.Tenant, a *reasonr.Arena, s *reasonr.AggSpec, fn func(ga *reasonr.Arena, group reasonr.Value) error) error {
	an, err := x.of(t)
	if err != nil {
		return err
	}
	return an.AggregateStream(ctx, t, a, s, fn)
}

// ReplaceRows takes a tenant's rows anew in its store.
func (x *tenantAnalytics) ReplaceRows(ctx context.Context, t port.Tenant, a *reasonr.Arena, events []kind.AnalyticsEvent, upto port.Position) error {
	an, err := x.of(t)
	if err != nil {
		return err
	}
	rb, ok := an.(kind.AnalyticsRebuilder)
	if !ok {
		return errors.New("the analytics store cannot be rebuilt")
	}
	return rb.ReplaceRows(ctx, t, a, events, upto)
}

// CheckRollups compares a tenant's rollups with its rows.
func (x *tenantAnalytics) CheckRollups(ctx context.Context, t port.Tenant) ([]string, error) {
	an, err := x.of(t)
	if err != nil {
		return nil, err
	}
	ck, ok := an.(interface {
		CheckRollups(ctx context.Context, tenant port.Tenant) ([]string, error)
	})
	if !ok {
		return nil, errors.New("the analytics store keeps no rollups to check")
	}
	return ck.CheckRollups(ctx, t)
}

// DropTenant drops a tenant's analytics from its store.
func (x *tenantAnalytics) DropTenant(ctx context.Context, t port.Tenant) error {
	if d, ok := x.ForTenant(t).(interface {
		DropTenant(ctx context.Context, tenant port.Tenant) error
	}); ok {
		return d.DropTenant(ctx, t)
	}
	return nil
}

// UseReader gives every store the entities' current fields.
func (x *tenantAnalytics) UseReader(r kind.Reader) {
	for _, an := range x.stores() {
		if u, ok := an.(interface{ UseReader(kind.Reader) }); ok {
			u.UseReader(r)
		}
	}
}

func (x *tenantAnalytics) stores() []kind.Analytics {
	seen := map[kind.Analytics]bool{}
	var out []kind.Analytics
	for _, an := range append([]kind.Analytics{x.def}, mapValues(x.by)...) {
		if an != nil && !seen[an] {
			seen[an] = true
			out = append(out, an)
		}
	}
	return out
}

func mapValues(m map[port.Tenant]kind.Analytics) []kind.Analytics {
	out := make([]kind.Analytics, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}
