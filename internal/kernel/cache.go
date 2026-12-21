package kernel

import (
	"context"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/entitycache"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The entity cache (compiler plan 0058): a command's or a query's read of a
// record by identifier comes from the instance's memory while the record
// has not changed. The kernel keeps it right:
//   - its own commit drops the versions it wrote at once, so its caller
//     reads its own writes;
//   - the change feed brings the other instances' commits: their keys and
//     versions, or the types when a unit wrote too many;
//   - a query with After reads the store until the feed has passed it;
//   - a command's records it writes are checked by the commit's versions —
//     a conflict drops them and the command runs again from the store —
//     and those it only read, by a version probe before it answers;
//   - a lost feed clears the cache, a forgotten subject drops its tenant's
//     records, a new program its tenant's.

// served is a record a unit read from the cache.
type served struct {
	key     string
	t       reasonr.TypeRef
	id      []byte // reasonr.AppendValue
	version uint64
}

// cacheable reports whether the records of type t are cached: entities
// and actors of the main store, but those whose counters are added to
// without a version (blind writes, sharded counters).
func (k *Kernel) cacheable(s *reasonr.Schema, t reasonr.TypeRef) bool {
	if k.cfg.Cache == nil {
		return false
	}
	by, ok := k.cacheTypes.Load(s)
	if !ok {
		m := map[reasonr.TypeRef]bool{}
		for i := range s.Types {
			ti := &s.Types[i]
			if ti.Kind != reasonr.TypeEntity && ti.Kind != reasonr.TypeActor || ti.Virtual || k.async(s, ti.Ref) != nil {
				continue
			}
			ok := true
			for _, f := range ti.Fields {
				if f.Shards > 0 {
					ok = false
				}
			}
			for _, mi := range ti.Methods {
				if mi.Blind {
					ok = false // its units add to the row without its version
				}
			}
			m[ti.Ref] = ok
		}
		by, _ = k.cacheTypes.LoadOrStore(s, m)
	}
	return by.(map[reasonr.TypeRef]bool)[t]
}

// cachedLoad reads a record through the cache; ok is false when the
// cache does not serve this read (the caller reads the store).
func (e *env) cachedLoad(ctx context.Context, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value) (rec reasonr.Record, version uint64, exists, ok bool, err error) {
	k := e.k
	c := k.cfg.Cache
	if !e.useCache || e.noCache || !k.cacheable(e.schema, t) || e.after > 0 && !c.Reached(e.tenant, e.after) {
		return reasonr.Record{}, 0, false, false, nil
	}
	c.Program(e.tenant, e.schema)
	key := entitycache.Key(e.tenant, a, t, id)
	if data, v, ex, hit := c.Get(key); hit {
		val, _, derr := reasonr.ReadValue(data, a)
		if derr == nil {
			e.served = append(e.served, served{key: key, t: t, id: reasonr.AppendValue(nil, a, id), version: v})
			return val.Record(), v, ex, true, nil
		}
		c.Drop(key, entitycache.DropStale)
	}
	epoch := c.Epoch()
	start := time.Now()
	rec, version, exists, err = k.cfg.Store.Load(ctx, e.tenant, a, t, id)
	k.meter.Dependency("main", "load", start, err)
	if err != nil {
		return rec, 0, false, true, err
	}
	c.Put(epoch, e.tenant, t, key, version, exists, reasonr.AppendValue(nil, a, rec.Value()))
	return rec, version, exists, true, nil
}

// probe confirms the records a command read from the cache and did not
// write with the store: stale is true when one changed — it is dropped,
// and the command runs again from the store.
func (k *Kernel) probe(ctx context.Context, e *env, out *reasonr.Outcome) (stale bool, err error) {
	if len(e.served) == 0 {
		return false, nil
	}
	written := map[string]bool{}
	if out.Work != nil {
		for i := range out.Work.Entities {
			ch := &out.Work.Entities[i]
			written[entitycache.Key(e.tenant, out.Arena, ch.Type, ch.ID)] = true
		}
	}
	a := reasonr.GetArena()
	defer reasonr.PutArena(a)
	for _, s := range e.served {
		if written[s.key] {
			continue // the commit checks its version
		}
		id, _, err := reasonr.ReadValue(s.id, a)
		if err != nil {
			return false, err
		}
		start := time.Now()
		_, v, _, err := k.cfg.Store.Load(ctx, e.tenant, a, s.t, id)
		k.meter.Dependency("main", "load", start, err)
		if err != nil {
			return false, err
		}
		if v != s.version {
			k.cfg.Cache.Drop(s.key, entitycache.DropStale)
			stale = true
		}
	}
	return stale, nil
}

// cacheCommitted updates the cache after a unit committed at pos: the
// records it wrote are put at their new versions, so the next command of
// the same entity reads it from memory; another instance's change drops
// them as any other.
func (k *Kernel) cacheCommitted(tenant port.Tenant, s *reasonr.Schema, pos port.Position, out *reasonr.Outcome) {
	c := k.cfg.Cache
	if c == nil || out.Work == nil {
		return
	}
	epoch := c.Epoch()
	for i := range out.Work.Entities {
		ch := &out.Work.Entities[i]
		key := entitycache.Key(tenant, out.Arena, ch.Type, ch.ID)
		c.Changed(key, ch.Version+1)
		if k.cacheable(s, ch.Type) && ch.State.Ref.Len > 0 {
			c.Put(epoch, tenant, ch.Type, key, ch.Version+1, true, reasonr.AppendValue(nil, out.Arena, ch.State.Value()))
		}
	}
	c.Reach(tenant, pos)
}

// cacheConflict drops a conflicting unit's records: its next run reads
// the store.
func (k *Kernel) cacheConflict(tenant port.Tenant, out *reasonr.Outcome) {
	c := k.cfg.Cache
	if c == nil || out.Work == nil {
		return
	}
	for i := range out.Work.Entities {
		ch := &out.Work.Entities[i]
		c.Drop(entitycache.Key(tenant, out.Arena, ch.Type, ch.ID), entitycache.DropConflict)
	}
}

// cacheFollow keeps the cache by the change feed and the forgotten
// subjects; without a feed the kernel caches nothing (another instance's
// commit would go unseen).
func (k *Kernel) cacheFollow() {
	if k.cfg.Cache == nil {
		return
	}
	if k.cfg.Changes == nil {
		k.cfg.Cache = nil
		return
	}
	if fh, ok := k.cfg.Hub.(ports.ForgetHub); ok {
		fh.OnForgotten(func(tenant port.Tenant, _ []port.SubjectRef) {
			k.cfg.Cache.DropTenant(tenant, entitycache.DropForget)
		})
	}
	ch, err := k.cfg.Changes.Changes(context.Background())
	if err != nil {
		k.cfg.Cache = nil
		return
	}
	var once sync.Once
	go func() {
		for {
			for b := range ch {
				k.cacheChanged(b)
			}
			// The feed is lost: what was missed may be cached.
			k.cfg.Cache.Clear()
			once.Do(func() { k.log.Warn("the entity cache cleared: the change feed closed; following it again") })
			for {
				time.Sleep(time.Second)
				if ch, err = k.cfg.Changes.Changes(context.Background()); err == nil {
					break
				}
			}
		}
	}()
}

// cacheChanged applies a change of another instance (or this one's, the
// feed brings both).
func (k *Kernel) cacheChanged(b port.ChangeBatch) {
	c := k.cfg.Cache
	interp, err := k.cfg.Programs.Interpreter(b.Tenant)
	if err != nil {
		c.DropTenant(b.Tenant, entitycache.DropEpoch)
		return
	}
	s := interp.Schema()
	if b.Keys == nil {
		types := map[reasonr.TypeRef]bool{}
		for _, name := range b.Types {
			if ti := s.Lookup(name); ti != nil {
				types[ti.Ref] = true
			}
		}
		if len(types) > 0 {
			c.DropTypes(b.Tenant, types)
		}
	} else {
		a := reasonr.GetArena()
		for _, key := range b.Keys {
			ti := s.Lookup(key.Type)
			if ti == nil {
				continue
			}
			id, _, err := reasonr.ReadValue(key.ID, a)
			if err != nil {
				c.DropTypes(b.Tenant, map[reasonr.TypeRef]bool{ti.Ref: true})
				continue
			}
			c.Changed(entitycache.Key(b.Tenant, a, ti.Ref, id), key.Version)
		}
		reasonr.PutArena(a)
	}
	c.Reach(b.Tenant, b.Position)
}
