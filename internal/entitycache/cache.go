// Package entitycache is the engine's cache of entity records by
// identifier (compiler plan 0058), shared by the engine kinds: the
// stateless kind's kernel reads through it, the other kind's gateways keep
// it in front of their nodes.
//
// (tenant, type, id) → (version, encoded record), an LRU by memory. The
// changes committed elsewhere arrive as (key, version) — a record older
// than a change is dropped, the next miss reads a fresh one — or as the
// types of a tenant a unit wrote, when the change came without its keys.
//
// The read–change race: a read of version v may cross a change to v+1
// that arrived before its answer. So the versions of the changes are kept
// for a while (tombs), and what was read is put only if its version is not
// less than the known one. Clearing the cache (a lost change feed, a new
// program) starts an epoch that cuts off the reads begun before.
package entitycache

import (
	"container/list"
	"fmt"
	"hash/maphash"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// DefaultSize is the cache's size by default: 256 MB.
const DefaultSize = 256 << 20

// shards splits the cache so that its instances' reads do not contend.
const shards = 16

// TombAge is how long the versions of the changes are remembered: longer
// than any read that crossed a change.
var TombAge = 10 * time.Second

// Reasons a record leaves the cache, the label of reasonr_cache_dropped_total.
const (
	DropChange   = "change"   // a newer version committed
	DropConflict = "conflict" // a command found it stale at its commit
	DropStale    = "stale"    // the version probe found it stale
	DropForget   = "forget"   // a subject of the tenant forgotten
	DropEpoch    = "epoch"    // the feed lost, a new program: everything
	DropSize     = "size"     // the least recently used, for room
)

var reasons = []string{DropChange, DropConflict, DropStale, DropForget, DropEpoch, DropSize}

// Cache is the cache; a nil *Cache caches nothing.
type Cache struct {
	limit  int64 // bytes for all shards
	seed   maphash.Seed
	shards [shards]shard
	epoch  atomic.Uint64

	hits, misses atomic.Uint64
	dropped      [6]atomic.Uint64 // by reasons

	mu       sync.Mutex
	reached  map[port.Tenant]port.Position // the highest position the feed brought, by tenant
	programs map[port.Tenant]any           // the program a tenant's records were encoded by
}

type shard struct {
	mu    sync.Mutex
	items map[string]*list.Element
	lru   list.List // the recent ones at the front
	size  int64
	// tombs are the versions from the changes: two generations, the old
	// one dropped every TombAge.
	tombs, old map[string]uint64
	rotated    time.Time
}

type entry struct {
	key     string
	tenant  port.Tenant
	typ     reasonr.TypeRef
	version uint64
	exists  bool
	data    []byte // the encoded record (reasonr.AppendValue)
}

func (e *entry) cost() int64 { return int64(len(e.key) + len(e.data) + 112) }

// New returns a cache of limit bytes; limit <= 0 — no cache (nil).
func New(limit int64) *Cache {
	if limit <= 0 {
		return nil
	}
	c := &Cache{limit: limit, seed: maphash.MakeSeed(), reached: map[port.Tenant]port.Position{}, programs: map[port.Tenant]any{}}
	for i := range c.shards {
		c.shards[i].items = map[string]*list.Element{}
		c.shards[i].tombs, c.shards[i].old = map[string]uint64{}, map[string]uint64{}
	}
	live.mu.Lock()
	live.caches = slices.DeleteFunc(live.caches, func(w weak.Pointer[Cache]) bool { return w.Value() == nil })
	live.caches = append(live.caches, weak.Make(c))
	live.mu.Unlock()
	return c
}

// live are the process's caches: the metrics are their sums.
var live struct {
	mu     sync.Mutex
	caches []weak.Pointer[Cache]
}

// Totals are the counters of every cache of the process, summed.
func Totals() Stats {
	live.mu.Lock()
	caches := slices.Clone(live.caches)
	live.mu.Unlock()
	out := Stats{Dropped: map[string]uint64{}}
	for _, w := range caches {
		if c := w.Value(); c != nil {
			st := c.Stats()
			out.Hits += st.Hits
			out.Misses += st.Misses
			out.Bytes += st.Bytes
			for r, n := range st.Dropped {
				out.Dropped[r] += n
			}
		}
	}
	return out
}

// Key is the key of a record: its tenant, type and identifier. An
// identifier's own type number is t's, whichever program wrote it.
func Key(tenant port.Tenant, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value) string {
	if id.Kind == reasonr.KindID {
		id.Type = t
	}
	b := make([]byte, 0, len(tenant)+24)
	b = strconv.AppendInt(b, int64(len(tenant)), 10)
	b = append(b, ':')
	b = append(b, tenant...)
	b = strconv.AppendUint(b, uint64(t), 10)
	b = append(b, ':')
	return string(reasonr.AppendValue(b, a, id))
}

func (c *Cache) shard(key string) *shard {
	return &c.shards[maphash.String(c.seed, key)%shards]
}

// Epoch is the cache's epoch: a read takes it before it starts and gives
// it to Put.
func (c *Cache) Epoch() uint64 { return c.epoch.Load() }

// Get returns a record by key: its encoded state, version and whether it
// exists; ok is false on a miss.
func (c *Cache) Get(key string) (data []byte, version uint64, exists, ok bool) {
	s := c.shard(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	el := s.items[key]
	if el == nil {
		c.misses.Add(1)
		return nil, 0, false, false
	}
	s.lru.MoveToFront(el)
	c.hits.Add(1)
	e := el.Value.(*entry)
	return e.data, e.version, e.exists, true
}

// Put puts a record read from the store, unless the cache was cleared
// since the read began (epoch) or a change brought a newer version.
func (c *Cache) Put(epoch uint64, tenant port.Tenant, t reasonr.TypeRef, key string, version uint64, exists bool, data []byte) {
	if c.epoch.Load() != epoch {
		return
	}
	s := c.shard(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.tomb(key); ok && v > version {
		return
	}
	if el := s.items[key]; el != nil {
		if el.Value.(*entry).version > version {
			return
		}
		s.remove(el)
	}
	e := &entry{key: key, tenant: tenant, typ: t, version: version, exists: exists, data: data}
	s.items[key] = s.lru.PushFront(e)
	s.size += e.cost()
	for s.size > c.limit/shards && s.lru.Len() > 1 {
		s.remove(s.lru.Back())
		c.dropped[5].Add(1)
	}
}

// Changed is a change: the record got the version version; an older one
// cached is dropped.
func (c *Cache) Changed(key string, version uint64) {
	s := c.shard(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if now.Sub(s.rotated) > TombAge {
		s.old, s.tombs, s.rotated = s.tombs, map[string]uint64{}, now
	}
	if v, ok := s.tomb(key); !ok || version > v {
		s.tombs[key] = version
	}
	if el := s.items[key]; el != nil && el.Value.(*entry).version < version {
		s.remove(el)
		c.dropped[0].Add(1)
	}
}

// Drop drops a record whatever its version, for a reason (DropConflict,
// DropStale).
func (c *Cache) Drop(key, reason string) {
	s := c.shard(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if el := s.items[key]; el != nil {
		s.remove(el)
		c.count(reason)
	}
}

func (c *Cache) count(reason string) {
	for i, r := range reasons {
		if r == reason {
			c.dropped[i].Add(1)
		}
	}
}

func (s *shard) tomb(key string) (uint64, bool) {
	if v, ok := s.tombs[key]; ok {
		return v, true
	}
	v, ok := s.old[key]
	return v, ok
}

func (s *shard) remove(el *list.Element) {
	e := el.Value.(*entry)
	s.lru.Remove(el)
	delete(s.items, e.key)
	s.size -= e.cost()
}

// DropTypes drops a tenant's records of the types: a change that came
// without its keys.
func (c *Cache) DropTypes(tenant port.Tenant, types map[reasonr.TypeRef]bool) {
	c.dropWhere(DropChange, func(e *entry) bool { return e.tenant == tenant && types[e.typ] })
}

// DropTenant drops a tenant's records (a subject forgotten, a test
// tenant deleted).
func (c *Cache) DropTenant(tenant port.Tenant, reason string) {
	c.dropWhere(reason, func(e *entry) bool { return e.tenant == tenant })
}

// dropWhere starts a new epoch, so a read begun before puts nothing, and
// drops the records match takes.
func (c *Cache) dropWhere(reason string, match func(*entry) bool) {
	c.epoch.Add(1)
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		for el := s.lru.Front(); el != nil; {
			next := el.Next()
			if match(el.Value.(*entry)) {
				s.remove(el)
				c.count(reason)
			}
			el = next
		}
		s.mu.Unlock()
	}
}

// Clear clears the cache: the change feed was lost. The versions of the
// changes stay: they hold whatever the cache missed.
func (c *Cache) Clear() {
	c.epoch.Add(1)
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		c.dropped[4].Add(uint64(s.lru.Len()))
		s.items = map[string]*list.Element{}
		s.lru.Init()
		s.size = 0
		s.mu.Unlock()
	}
	c.mu.Lock()
	clear(c.reached)
	c.mu.Unlock()
}

// Program records the program a tenant's records are read by (its schema):
// a new one drops the tenant's records, encoded by the old one's types.
func (c *Cache) Program(tenant port.Tenant, program any) {
	c.mu.Lock()
	prev, ok := c.programs[tenant]
	c.programs[tenant] = program
	c.mu.Unlock()
	if ok && prev != program {
		c.DropTenant(tenant, DropEpoch)
	}
}

// Reach records that the feed brought a tenant's changes up to pos.
func (c *Cache) Reach(tenant port.Tenant, pos port.Position) {
	c.mu.Lock()
	if pos > c.reached[tenant] {
		c.reached[tenant] = pos
	}
	c.mu.Unlock()
}

// Reached reports whether the feed brought a tenant's changes up to pos: a
// read after pos may be served from the cache.
func (c *Cache) Reached(tenant port.Tenant, pos port.Position) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reached[tenant] >= pos
}

// Stats are the cache's counters.
type Stats struct {
	Hits, Misses uint64
	Bytes        int64
	Dropped      map[string]uint64 // by reason
}

// Stats returns the counters.
func (c *Cache) Stats() Stats {
	st := Stats{Hits: c.hits.Load(), Misses: c.misses.Load(), Dropped: map[string]uint64{}}
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		st.Bytes += s.size
		s.mu.Unlock()
	}
	for i, r := range reasons {
		st.Dropped[r] = c.dropped[i].Load()
	}
	return st
}

// Reasons are the reasons a record leaves the cache.
func Reasons() []string { return append([]string(nil), reasons...) }

// ParseSize reads a size in bytes: 256MB, 1GB, 64KB, 1000; 0 is no cache.
func ParseSize(s string) (int64, error) {
	units := []struct {
		suffix string
		mul    int64
	}{{"KB", 1 << 10}, {"MB", 1 << 20}, {"GB", 1 << 30}, {"B", 1}}
	mul := int64(1)
	s = strings.TrimSpace(s)
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			s, mul = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.mul
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("size %q: a number with KB, MB or GB", s)
	}
	return n * mul, nil
}
