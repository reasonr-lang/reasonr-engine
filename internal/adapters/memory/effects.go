package memory

import (
	"context"
	"sort"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Read returns the units of work from the outbox after the position from
// (port.EffectSource). The values are valid while the outbox entry lives.
func (s *Store) Read(ctx context.Context, from port.Position, limit int) ([]kind.CommittedUnit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Outbox positions go in a row from 1, but units of work without model
	// effects get no position: a binary search.
	lo, hi := 0, len(s.outbox)
	for lo < hi {
		m := (lo + hi) / 2
		if s.outbox[m].unit.Position <= from {
			lo = m + 1
		} else {
			hi = m
		}
	}
	end := len(s.outbox)
	if limit > 0 && end-lo > limit {
		end = lo + limit
	}
	out := make([]kind.CommittedUnit, 0, end-lo)
	for i := lo; i < end; i++ {
		cu, err := s.openEntry(ctx, &s.outbox[i])
		if err != nil {
			return nil, err
		}
		out = append(out, cu)
	}
	return out, nil
}

// Wait waits for an outbox entry with a position greater than after (port.EffectSource).
func (s *Store) Wait(ctx context.Context, after port.Position) error {
	for {
		s.mu.Lock()
		if s.position > after {
			s.mu.Unlock()
			return nil
		}
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Position returns the position of the last committed unit of work.
func (s *Store) Position() port.Position {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.position
}

// Apply applies projection operations from the effect stream
// (port.ProjectionStore): this is how Store serves as an asynchronous
// projection store. The row version is the entry position (RFC §16): an
// operation applies only if pos is greater than the row version or its
// deletion mark, so positions apply in any order and a repeat changes
// nothing. A deletion leaves a mark with the version.
func (s *Store) Apply(ctx context.Context, tenant port.Tenant, pos port.Position, a *reasonr.Arena, ops []reasonr.ProjectionOp,
	keys []port.KeyVersion, forget kind.Forget) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.space(tenant)
	if err != nil {
		return err
	}
	seal := s.ring.Resealer(tenant, keys)
	// The unit's arena is shared with the other consumers of the effect
	// stream, which read it at the same time, and building and sealing a
	// row writes to its arena: the delivery works on copies in its own.
	a, ops, forget.Subjects = storekit.Own(a, ops, forget.Subjects)
	for _, op := range storekit.LastOps(a, ops) {
		r, k, err := sp.row(a, op.Projection, op.ID)
		if err != nil {
			return err
		}
		rk := rowKey{op.Projection, k}
		version := sp.deleted[rk]
		if r != nil {
			version = max(version, r.version)
		}
		if uint64(pos) <= version {
			continue
		}
		p := &pending{t: op.Projection, key: k, id: op.ID, deleted: true}
		if op.Kind == reasonr.ProjectionUpsert {
			if p.state, err = storekit.ProjectionRow(sp.codec, a, &op); err != nil {
				return err
			}
			p.deleted = false
			if err := sp.sealPending(ctx, seal, a, p); err != nil {
				return err
			}
		}
		if err := sp.apply(a, p, pos, time.Time{}, ""); err != nil {
			return err
		}
		if p.deleted {
			sp.deleted[rk] = uint64(pos)
			continue
		}
		delete(sp.deleted, rk)
		sp.rows[p.t][k].version = uint64(pos)
	}
	if len(forget.Subjects) > 0 {
		refs, err := sp.refs(a, forget.Subjects)
		if err != nil {
			return err
		}
		if err := sp.erase(refs, forget.Types); err != nil {
			return err
		}
	}
	sp.applied = max(sp.applied, pos)
	return nil
}

// Applied returns the last applied position (port.ProjectionStore).
func (s *Store) Applied(_ context.Context, tenant port.Tenant) (port.Position, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.space(tenant)
	if err != nil {
		return 0, err
	}
	return sp.applied, nil
}

// Events is an in-memory event store (ports.EventStore): the events of units
// of work by tenant; a repeated unit by position is skipped. The store
// journal (Store.Append) keeps personal arguments as none and their
// ciphertexts next to them, and does not decrypt them (RFC §20).
type Events struct {
	mu     sync.Mutex
	units  map[port.Tenant][]kind.CommittedUnit
	seen   map[port.Position]bool
	sealed [][]byte // the ciphertexts of personal arguments
	// byEvent are an event's ciphertexts (storekit's sealed JSON) by its
	// place: the bus carries them to the framework's other processes.
	byEvent map[eventPlace][]byte
}

// eventPlace is an event's place in the journal.
type eventPlace struct {
	tenant port.Tenant
	pos    port.Position
	entity int
	seq    uint32
}

// sealedOf returns the ciphertexts of an event; nil — none.
func (j *Events) sealedOf(p eventPlace) []byte {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.byEvent[p]
}

var _ ports.EventStore = (*Events)(nil)

// NewEvents returns an empty journal.
func NewEvents() *Events {
	return &Events{units: map[port.Tenant][]kind.CommittedUnit{}, seen: map[port.Position]bool{}, byEvent: map[eventPlace][]byte{}}
}

// Append appends the events of units of work (ports.EventStore).
func (j *Events) Append(_ context.Context, units []kind.CommittedUnit) error {
	j.append(units, nil, nil)
	return nil
}

// append appends the events of units of work and the ciphertexts of their
// personal arguments (sealed — by unit; byEvent — by event).
func (j *Events) append(units []kind.CommittedUnit, sealed [][]byte, byEvent map[eventPlace][]byte) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for ui, u := range units {
		if j.seen[u.Position] || len(u.Entities) == 0 {
			continue
		}
		j.seen[u.Position] = true
		if sealed != nil && sealed[ui] != nil {
			j.sealed = append(j.sealed, sealed[ui])
		}
		for p, b := range byEvent {
			if p.tenant == u.Tenant && p.pos == u.Position {
				j.byEvent[p] = b
			}
		}
		a := reasonr.NewArena()
		cu := kind.CommittedUnit{Tenant: u.Tenant, Position: u.Position, At: u.At, Arena: a, By: u.By}
		cu.Call = copyUnitCall(a, u.Arena, nil, u.Call, true) // its personal arguments none
		for _, ee := range u.Entities {
			ee.ID = a.Copy(u.Arena, ee.ID)
			evs := make([]reasonr.Event, len(ee.Events))
			for i, ev := range ee.Events {
				ev.Args = a.Copy(u.Arena, ev.Args.Value()).Record()
				evs[i] = ev
			}
			ee.Events = evs
			cu.Entities = append(cu.Entities, ee)
		}
		j.units[u.Tenant] = append(j.units[u.Tenant], cu)
	}
}

// dump appends to b everything the journal keeps.
func (j *Events) dump(b []byte) []byte {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, us := range j.units {
		for _, u := range us {
			for _, ee := range u.Entities {
				for _, ev := range ee.Events {
					b = u.Arena.AppendFormat(b, ev.Args.Value())
				}
			}
		}
	}
	for _, x := range j.sealed {
		b = append(b, x...)
	}
	return b
}

// between returns the units of work of every tenant with positions in
// (after, upto] in position order.
func (j *Events) between(after, upto port.Position) []kind.CommittedUnit {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []kind.CommittedUnit
	for _, us := range j.units {
		for _, u := range us {
			if u.Position > after && u.Position <= upto {
				out = append(out, u)
			}
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Position < out[k].Position })
	return out
}

// Units returns the tenant's written units of work in order.
func (j *Events) Units(tenant port.Tenant) []kind.CommittedUnit {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]kind.CommittedUnit(nil), j.units[tenant]...)
}

// Clock is an in-memory clock: one per tenant, set by hand (port.Clock). A
// tenant without its own clock sees the start time.
type Clock struct {
	mu    sync.Mutex
	start time.Time
	now   map[port.Tenant]time.Time
}

var _ port.Clock = (*Clock)(nil)

// NewClock returns a clock showing start (in UTC).
func NewClock(start time.Time) *Clock {
	return &Clock{start: start.UTC(), now: map[port.Tenant]time.Time{}}
}

// Now returns the tenant's time.
func (c *Clock) Now(t port.Tenant) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now, ok := c.now[t]; ok {
		return now
	}
	return c.start
}

// Set sets the tenant's clock.
func (c *Clock) Set(t port.Tenant, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now[t] = now.UTC()
}

var _ kind.CallJournal = (*Events)(nil)

// Calls reads the journaled calls (kind.CallJournal, compiler plan 0051):
// the memory journal keeps their personal arguments as none. A query by
// entity compares the canonical JSON of its id, by the tenant's schema
// (nil — by position only).
func (j *Events) Calls(_ context.Context, tenant port.Tenant, a *reasonr.Arena, q port.CallQuery) ([]kind.JournaledCall, error) {
	return j.calls(tenant, a, q, nil)
}

func (j *Events) calls(tenant port.Tenant, a *reasonr.Arena, q port.CallQuery, sc *reasonr.Schema) ([]kind.JournaledCall, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	var c *codecs.Values
	if sc != nil {
		c = codecs.JSONOf(sc, codecs.Options{})
	}
	units := j.units[tenant]
	var out []kind.JournaledCall
	for i := len(units) - 1; i >= 0 && len(out) < limit; i-- {
		u := &units[i]
		if u.Call == nil || q.Position != 0 && u.Position != q.Position {
			continue
		}
		if q.Type != "" {
			if c == nil {
				continue
			}
			ti := sc.Type(u.Call.Entity)
			if ti == nil || ti.Name != q.Type {
				continue
			}
			if len(q.ID) > 0 {
				id, err := c.Append(nil, u.Arena, storekit.IDType(u.Call.Entity), u.Call.ID)
				if err != nil || string(id) != string(q.ID) {
					continue
				}
			}
		}
		uc := copyUnitCall(a, u.Arena, nil, u.Call, false)
		jc := kind.JournaledCall{Position: u.Position, At: u.At, By: u.By, Call: uc}
		if ti := schemaType(sc, uc.Entity); ti != nil && int(uc.Method) < len(ti.Methods) {
			for _, p := range ti.Methods[uc.Method].Params {
				if p.Personal != nil {
					jc.Missing = append(jc.Missing, p.Name) // the memory journal keeps none
				}
			}
		}
		out = append(out, jc)
	}
	return out, nil
}

// DropCalls forgets the calls of the units before the moment.
func (j *Events) DropCalls(_ context.Context, before time.Time) (int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var n int64
	for t, units := range j.units {
		for i := range units {
			if units[i].Call != nil && units[i].At.Before(before) {
				units[i].Call = nil
				n++
			}
		}
		j.units[t] = units
	}
	return n, nil
}
