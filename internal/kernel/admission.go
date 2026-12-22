package kernel

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// DefaultAdmissionTTL bounds how long a cached admission result lives when
// the change feed lost a batch (delivery is at most once).
const DefaultAdmissionTTL = 10 * time.Second

// admission caches what admission computes per caller (compiler plan
// 0029 §1.5): a configurable actor's grants and the filters of its scopes.
// An entry keeps the read set of the queries that built it, and a change
// batch of one of those types drops it. The cache is on only with a change
// feed (Config.Changes); while the kernel is not subscribed, nothing is
// cached, so a lost subscription never leaves a stale entry for longer
// than the TTL.
type admission struct {
	feed port.ChangeFeed
	ttl  time.Duration
	now  func() time.Time

	mu         sync.Mutex
	subscribed bool
	gen        uint64 // counts the change batches: an entry built across one is not kept
	grants     map[callerKey]*grantEntry
	filters    map[filterKey]*filterEntry
}

// callerKey is a caller of one model in one tenant.
type callerKey struct {
	schema  *reasonr.Schema
	tenant  port.Tenant
	actor   reasonr.TypeRef
	subject string
}

type filterKey struct {
	callerKey
	t reasonr.TypeRef
}

// grantEntry is a configurable actor's grants: its permissions and groups,
// and the granted scopes it holds.
type grantEntry struct {
	perms, scopes map[string]bool
	reads         []string
	at            time.Time
}

type filterEntry struct {
	f     *filter
	reads []string
	at    time.Time
}

func newAdmission(feed port.ChangeFeed, ttl time.Duration, now func() time.Time) *admission {
	if feed == nil {
		return nil
	}
	if ttl <= 0 {
		ttl = DefaultAdmissionTTL
	}
	return &admission{feed: feed, ttl: ttl, now: now, grants: map[callerKey]*grantEntry{}, filters: map[filterKey]*filterEntry{}}
}

// key returns the cache key of a caller; ok is false for a caller whose
// subject is not a scalar.
func (c *admission) key(s *reasonr.Schema, tenant port.Tenant, caller reasonr.Caller, a *reasonr.Arena) (callerKey, bool) {
	if c == nil {
		return callerKey{}, false
	}
	v := caller.Subject
	if v.Kind == reasonr.KindRecord || v.Kind == reasonr.KindList || v.Kind == reasonr.KindSet || v.Kind == reasonr.KindMap {
		return callerKey{}, false
	}
	subject := fmt.Sprintf("%d/%d/%d", v.Kind, v.Lo, v.Hi)
	if v.Ref.Len > 0 {
		subject += "/" + a.Text(v)
	}
	return callerKey{schema: s, tenant: tenant, actor: caller.Actor, subject: subject}, true
}

// begin is called before the queries that build an entry: it subscribes
// to the change feed once and returns a token for put; ok is false when
// the cache is off.
func (c *admission) begin() (token uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.subscribed {
		ch, err := c.feed.Changes(context.Background())
		if err != nil {
			return 0, false
		}
		c.subscribed = true
		go c.follow(ch)
	}
	return c.gen, true
}

// keeps reports whether an entry begun with token may be kept: no change
// batch arrived meanwhile, and the feed is still followed; c.mu is held.
func (c *admission) keeps(token uint64) bool { return c.subscribed && c.gen == token }

// follow drops the entries a change touches; when the feed closes, it
// drops everything and stops caching until the next subscription.
func (c *admission) follow(ch <-chan port.ChangeBatch) {
	for b := range ch {
		c.drop(b)
	}
	c.mu.Lock()
	c.subscribed = false
	c.gen++
	clear(c.grants)
	clear(c.filters)
	c.mu.Unlock()
}

// drop drops the entries change batch b touches.
func (c *admission) drop(b port.ChangeBatch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	for k, e := range c.grants {
		if k.tenant == b.Tenant && touches(e.reads, b.Types) {
			delete(c.grants, k)
		}
	}
	for k, e := range c.filters {
		if k.tenant == b.Tenant && touches(e.reads, b.Types) {
			delete(c.filters, k)
		}
	}
}

func touches(reads, changed []string) bool {
	for _, t := range changed {
		if slices.Contains(reads, t) {
			return true
		}
	}
	return false
}

func (c *admission) grant(k callerKey) *grantEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.grants[k]
	if e != nil && c.now().Sub(e.at) > c.ttl {
		delete(c.grants, k)
		return nil
	}
	return e
}

func (c *admission) putGrant(k callerKey, e *grantEntry, token uint64) {
	e.at = c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.keeps(token) {
		c.grants[k] = e
	}
}

func (c *admission) filter(k filterKey) (*filter, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.filters[k]
	if e == nil {
		return nil, false
	}
	if c.now().Sub(e.at) > c.ttl {
		delete(c.filters, k)
		return nil, false
	}
	return e.f, true
}

func (c *admission) putFilter(k filterKey, f *filter, reads []string, token uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.keeps(token) {
		c.filters[k] = &filterEntry{f: f, reads: reads, at: c.now()}
	}
}

// grantsOf runs a configurable actor's grants query, or takes its result
// from the cache; nil when the caller's actor is not configurable.
func (k *Kernel) grantsOf(ctx context.Context, interp reasonr.Interpreter, e reasonr.Env, tenant port.Tenant,
	caller reasonr.Caller, a *reasonr.Arena, now time.Time) (*grantEntry, error) {
	s := interp.Schema()
	at := s.Type(caller.Actor)
	if at == nil || at.Grants == "" {
		return nil, nil
	}
	q := at.Method(at.Grants)
	if q == nil {
		return &grantEntry{}, nil
	}
	key, cached := k.admission.key(s, tenant, caller, a)
	var token uint64
	if cached {
		if g := k.admission.grant(key); g != nil {
			return g, nil
		}
		token, cached = k.admission.begin()
	}
	c := caller
	c.Kind = reasonr.CallerMigration // the grants query is private
	out, err := interp.Query(ctx, reasonr.QueryCall{Type: caller.Actor, Query: q.Ref, Args: a.Record(0, caller.Subject), Arena: a, Caller: c, Now: now}, e)
	if err != nil {
		return nil, err
	}
	defer out.Release()
	g := &grantEntry{perms: map[string]bool{}, scopes: map[string]bool{}, reads: q.Reads}
	if len(out.Errors) == 0 && out.Result.Kind == reasonr.KindRecord {
		if vt := s.Type(out.Result.Type); vt != nil {
			fields := out.Arena.Elems(out.Result)
			if f := vt.Field("permissions"); f != nil {
				for _, p := range out.Arena.Elems(fields[f.Ref]) {
					g.perms[out.Arena.Text(p)] = true
				}
			}
			if f := vt.Field("scopes"); f != nil {
				for _, p := range out.Arena.Elems(fields[f.Ref]) {
					g.scopes[out.Arena.Text(p)] = true
				}
			}
		}
	}
	if cached {
		k.admission.putGrant(key, g, token)
	}
	return g, nil
}

// Changed drops what the kernel cached of a change committed elsewhere
// (kind.ChangeSink): a gateway calls it with the units its commands
// committed, so a revoke takes effect on the next call.
func (k *Kernel) Changed(b port.ChangeBatch) {
	if k.admission != nil {
		k.admission.drop(b)
	}
}
