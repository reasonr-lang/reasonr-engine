package host

import (
	"context"
	"fmt"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Querier is a request transport that also answers external queries
// (compiler plan 0026): the HTTP integration does.
type Querier interface {
	Query(ctx context.Context, tenant port.Tenant, s *reasonr.Schema, a *reasonr.Arena, system reasonr.TypeRef, query reasonr.MethodRef, args reasonr.Record) (reasonr.Value, error)
}

// externals routes external queries to the systems' integrations and keeps
// the answers of @cache queries per tenant and arguments.
type externals struct {
	def     ports.Transport
	systems map[string]ports.Transport
	mu      sync.Mutex
	cache   map[string]cached
}

type cached struct {
	a       *reasonr.Arena
	v       reasonr.Value
	expires time.Time
}

func newExternals(def ports.Transport, systems map[string]ports.Transport) *externals {
	return &externals{def: def, systems: systems, cache: map[string]cached{}}
}

var _ kind.ExternalQuerier = (*externals)(nil)

// ExternalQuery answers an external query through the system's integration.
func (x *externals) ExternalQuery(ctx context.Context, tenant port.Tenant, s *reasonr.Schema, a *reasonr.Arena, system reasonr.TypeRef, query reasonr.MethodRef, args reasonr.Record) (reasonr.Value, error) {
	ti := s.Type(system)
	if ti == nil || int(query) >= len(ti.Methods) {
		return reasonr.None, fmt.Errorf("unknown external query %d.%d", system, query)
	}
	mi := &ti.Methods[query]
	t := x.systems[ti.Short()]
	if t == nil {
		t = x.def
	}
	q, ok := t.(Querier)
	if !ok {
		return reasonr.None, fmt.Errorf("the integration of %s does not answer queries", ti.Name)
	}
	key := ""
	if mi.Cache > 0 {
		body, err := codecs.JSONOf(s, codecs.Options{}).AppendFields(nil, a, mi.Params, args)
		if err != nil {
			return reasonr.None, err
		}
		key = string(tenant) + "\x00" + ti.Name + "." + mi.Name + "\x00" + string(body)
		x.mu.Lock()
		c, hit := x.cache[key]
		x.mu.Unlock()
		if hit && time.Now().Before(c.expires) {
			return a.Copy(c.a, c.v), nil
		}
	}
	v, err := q.Query(ctx, tenant, s, a, system, query, args)
	if err != nil || key == "" {
		return v, err
	}
	ca := reasonr.NewArena()
	x.mu.Lock()
	if len(x.cache) > 10000 {
		x.cache = map[string]cached{} // a crude bound: the cache is an optimization
	}
	x.cache[key] = cached{a: ca, v: ca.Copy(a, v), expires: time.Now().Add(mi.Cache)}
	x.mu.Unlock()
	return v, nil
}
