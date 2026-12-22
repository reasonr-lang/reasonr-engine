// Package memrows is a byte-level row store in memory (compiler plan 0064,
// E1): every store port of package port on maps under one lock, a unit of
// work atomic by an undo log. It is the reference an adapter's author reads
// beside port/porttest, and the store the engine's tests run its rows
// layer (internal/rows) on — the layer the SQL and document stores share.
// Not for production: nothing is durable.
package memrows

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Store is a row store in memory.
type Store struct {
	port.Coordinator // the memory coordinator: cursors, leases, dead letters

	mu      sync.Mutex
	changed *sync.Cond // the outbox grew

	tables    map[string]*table // by tenant + "\x00" + type
	counters  map[string]int64
	schemas   map[string][]schemaVersion // by model
	timers    map[timerKey]*timer
	timerSeq  int64
	outbox    []outboxEntry
	pos       int64
	requests  map[timerKey]*request
	idem      map[string]remembered // by tenant + "\x00" + key
	applied   map[port.Tenant]port.Position
	deleted   map[string]uint64 // projection deletion marks: tenant, type, key → position
	events    map[eventKey]port.EventRecord
	archive   map[port.Tenant][]port.EventRecord // history.go: by number
	calls     map[callKey]port.CallRecord        // history.go
	fences    map[port.Tenant]string             // placement.go
	tkeys     map[port.Tenant][]byte
	skeys     map[subjectKey]*subjectKeyRec
	analytics map[port.Tenant]*anTenant // analytics.go

	metaOnce    sync.Once
	metaStore   *memory.Store         // meta.go
	unreachable atomic.Pointer[error] // meta.go: Ping's error
}

var (
	_ port.RowStore         = (*Store)(nil)
	_ port.RowBatchReader   = (*Store)(nil)
	_ port.Schemas          = (*Store)(nil)
	_ port.TimerStore       = (*Store)(nil)
	_ port.Outbox           = (*Store)(nil)
	_ port.OutboxTrimmer    = (*Store)(nil)
	_ port.Requests         = (*Store)(nil)
	_ port.AsyncProjections = (*Store)(nil)
	_ port.EventLog         = (*Store)(nil)
	_ port.KeyStore         = (*Store)(nil)
	_ port.Coordinator      = (*Store)(nil)
	_ port.CursorLister     = (*Store)(nil)
)

// New is an empty store.
func New() *Store {
	s := &Store{
		Coordinator: memory.NewCoordinator(),
		tables:      map[string]*table{}, counters: map[string]int64{}, schemas: map[string][]schemaVersion{},
		timers: map[timerKey]*timer{}, requests: map[timerKey]*request{}, idem: map[string]remembered{},
		applied: map[port.Tenant]port.Position{}, deleted: map[string]uint64{}, events: map[eventKey]port.EventRecord{}, archive: map[port.Tenant][]port.EventRecord{}, calls: map[callKey]port.CallRecord{}, fences: map[port.Tenant]string{},
		tkeys: map[port.Tenant][]byte{}, skeys: map[subjectKey]*subjectKeyRec{},
	}
	s.changed = sync.NewCond(&s.mu)
	return s
}

// Capabilities are every one the ports name: the store reads its maps
// itself.
func (s *Store) Capabilities() port.Capabilities {
	return port.Capabilities{Transactions: true, Unique: true, Conds: port.AllConds | port.TextConds, SortDesc: true, Pages: true,
		Scan: true, FullText: true, Personal: true, OpaqueBytes: true, Increments: true}
}

// Close does nothing: the maps go with the store.
func (s *Store) Close() error { return nil }

type table struct {
	rows map[any]*port.Row // by port.ScalarKey of the id
	cols []string          // the key columns' names the rows' Keys follow
}

// align puts the rows' key values in the order of t's key columns, by
// their names: a column a layout added is none until a rewrite fills it.
func (tb *table) align(t *port.Table) {
	if len(tb.cols) == len(t.Keys) && slices.EqualFunc(tb.cols, t.Keys, func(n string, c port.Column) bool { return n == c.Name }) {
		return
	}
	at := map[string]int{}
	for i, n := range tb.cols {
		at[n] = i
	}
	for _, r := range tb.rows {
		keys := make([]port.Scalar, len(t.Keys))
		for i, c := range t.Keys {
			if j, ok := at[c.Name]; ok && j < len(r.Keys) {
				keys[i] = r.Keys[j]
			}
		}
		r.Keys = keys
	}
	tb.cols = tb.cols[:0]
	for _, c := range t.Keys {
		tb.cols = append(tb.cols, c.Name)
	}
}

type schemaVersion struct {
	hash   string
	schema []byte
}

type timerKey struct {
	tenant port.Tenant
	id     [16]byte
}

type timer struct {
	rec        port.TimerRecord
	seq        int64
	leaseUntil int64 // Unix nanoseconds by the real clock
	attempts   int
	dead       string
}

type outboxEntry struct {
	rec port.OutboxRecord
	at  time.Time
}

type request struct {
	q      port.QueuedRequest
	seq    int64
	nextAt int64
}

type remembered struct {
	result  []byte
	expires time.Time
}

type eventKey struct {
	pos         port.Position
	entity, seq int
}

type subjectKey struct {
	tenant port.Tenant
	ref    port.SubjectRef
}

type subjectKeyRec struct {
	version uint32
	wrapped []byte // nil — destroyed (a tombstone of version)
}

func tableKey(tenant port.Tenant, typ string) string { return string(tenant) + "\x00" + typ }

// tbl is a tenant's table of type typ, made on first use.
func (s *Store) tbl(tenant port.Tenant, typ string) *table {
	k := tableKey(tenant, typ)
	t := s.tables[k]
	if t == nil {
		t = &table{rows: map[any]*port.Row{}}
		s.tables[k] = t
	}
	return t
}

// tab is a tenant's table of t, its rows' keys in t's order.
func (s *Store) tab(tenant port.Tenant, t *port.Table) *table {
	tb := s.tbl(tenant, t.Type)
	tb.align(t)
	return tb
}

// clone is a row its reader may keep: the store's own stays apart.
func clone(r *port.Row) port.Row {
	out := *r
	out.State = bytes.Clone(r.State)
	out.Sealed = bytes.Clone(r.Sealed)
	out.Subjects = slices.Clone(r.Subjects)
	out.Keys = slices.Clone(r.Keys)
	return out
}

// ---------------------------------------------------------------------------
// Reading

// Load reads a row by its id (port.RowReader).
func (s *Store) Load(_ context.Context, tenant port.Tenant, t *port.Table, id port.Scalar) (port.Row, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.tab(tenant, t).rows[port.ScalarKey(id)]
	if r == nil {
		return port.Row{}, false, nil
	}
	return clone(r), true, nil
}

// LoadRows reads rows by their ids in their order (port.RowBatchReader).
func (s *Store) LoadRows(_ context.Context, tenant port.Tenant, t *port.Table, ids []port.Scalar) ([]port.Row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tb := s.tab(tenant, t)
	var found []port.Row
	for _, id := range ids {
		if r := tb.rows[port.ScalarKey(id)]; r != nil {
			found = append(found, clone(r))
		}
	}
	return port.InOrder(found, ids), nil
}

// Find searches rows by their key columns (port.RowReader).
func (s *Store) Find(_ context.Context, tenant port.Tenant, q *port.Query) ([]port.Row, error) {
	if q.Limit == 0 {
		return nil, nil
	}
	cols := map[string]int{"id": -1}
	kinds := map[string]port.ColumnKind{"id": q.Table.ID}
	for i, k := range q.Table.Keys {
		cols[k.Name], kinds[k.Name] = i, k.Kind
	}
	for _, c := range q.Conds {
		if _, ok := cols[c.Column]; !ok {
			return nil, fmt.Errorf("memrows: %s has no column %s", q.Table.Type, c.Column)
		}
	}
	for _, o := range q.Order {
		if _, ok := cols[o.Column]; !ok {
			return nil, fmt.Errorf("memrows: %s has no column %s", q.Table.Type, o.Column)
		}
	}
	col := func(r *port.Row, name string) port.Scalar {
		i := cols[name]
		if i < 0 {
			return r.ID
		}
		if i < len(r.Keys) {
			return r.Keys[i]
		}
		return nil
	}
	s.mu.Lock()
	var hits []*port.Row
	for _, r := range s.tab(tenant, q.Table).rows {
		ok := true
		for _, c := range q.Conds {
			if !match(kinds[c.Column], col(r, c.Column), c) {
				ok = false
				break
			}
		}
		if ok && q.After != nil {
			ok = after(q.Order, kinds, func(name string) port.Scalar { return col(r, name) }, q.After) > 0
		}
		if ok {
			hits = append(hits, r)
		}
	}
	// The order asked, then the id: a page's next starts where it ended.
	slices.SortFunc(hits, func(a, b *port.Row) int {
		for _, o := range q.Order {
			c := compare(kinds[o.Column], col(a, o.Column), col(b, o.Column))
			if o.Desc {
				c = -c
			}
			if c != 0 {
				return c
			}
		}
		return compare(q.Table.ID, a.ID, b.ID)
	})
	if q.Limit > 0 && len(hits) > q.Limit {
		hits = hits[:q.Limit]
	}
	out := make([]port.Row, len(hits))
	for i, r := range hits {
		out[i] = clone(r)
	}
	s.mu.Unlock()
	return out, nil
}

// after compares a row's values of the order's columns with the page's
// last ones: > 0 — the row comes after them.
func after(order []port.Order, kinds map[string]port.ColumnKind, col func(string) port.Scalar, last []port.Scalar) int {
	for i, o := range order {
		if i >= len(last) {
			return 0
		}
		c := compare(kinds[o.Column], col(o.Column), last[i])
		if o.Desc {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

// match reports whether a column's value v meets the condition c.
func match(k port.ColumnKind, v port.Scalar, c port.Cond) bool {
	switch c.Op {
	case port.OpIn:
		for _, x := range c.Values {
			if equal(k, v, x) {
				return true
			}
		}
		return false
	case port.OpMatches:
		s, _ := v.(string)
		words := strings.Fields(s)
		for _, x := range c.Values {
			w, _ := x.(string)
			if !slices.ContainsFunc(words, func(word string) bool { return strings.HasPrefix(word, w) }) {
				return false
			}
		}
		return true
	}
	var x port.Scalar
	if len(c.Values) > 0 {
		x = c.Values[0]
	}
	if c.Op == port.OpEq {
		return equal(k, v, x)
	}
	if c.Op == port.OpNe {
		return !equal(k, v, x)
	}
	if v == nil || x == nil {
		return false // none is neither less nor greater: SQL's null
	}
	d := compare(k, v, x)
	switch c.Op {
	case port.OpLt:
		return d < 0
	case port.OpLe:
		return d <= 0
	case port.OpGt:
		return d > 0
	case port.OpGe:
		return d >= 0
	}
	return false
}

func equal(k port.ColumnKind, a, b port.Scalar) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return compare(k, a, b) == 0
}

// compare orders two values of a column of kind k as the model does: none
// first, numbers by value (a decimal's digits and a timestamp's
// nanoseconds too), strings and bytes bytewise, false before true.
func compare(k port.ColumnKind, a, b port.Scalar) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	switch x := a.(type) {
	case int64:
		y, _ := b.(int64)
		return cmp.Compare(x, y)
	case float64:
		y, _ := b.(float64)
		return cmp.Compare(x, y)
	case bool:
		y, _ := b.(bool)
		switch {
		case x == y:
			return 0
		case !x:
			return -1
		}
		return 1
	case string:
		y, _ := b.(string)
		if k == port.ColNumeric || k == port.ColNanos {
			p, ok1 := new(big.Rat).SetString(x)
			q, ok2 := new(big.Rat).SetString(y)
			if ok1 && ok2 {
				return p.Cmp(q)
			}
		}
		return strings.Compare(x, y)
	case []byte:
		y, _ := b.([]byte)
		return bytes.Compare(x, y)
	case [16]byte:
		y, _ := b.([16]byte)
		return bytes.Compare(x[:], y[:])
	}
	return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
}

// NextSequence issues n numbers of a type's sequence: the first is returned.
func (s *Store) NextSequence(_ context.Context, tenant port.Tenant, typ string, n int) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenced(tenant, typeContext(typ)); err != nil {
		return 0, err
	}
	k := "seq:" + string(tenant) + ":" + typ
	s.counters[k] += int64(n)
	return s.counters[k] - int64(n) + 1, nil
}

// Remembered is the response kept by an idempotency key, until it expires.
func (s *Store) Remembered(_ context.Context, tenant port.Tenant, key string, now time.Time) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.idem[string(tenant)+"\x00"+key]
	if !ok || !r.expires.After(now) {
		return nil, nil
	}
	return bytes.Clone(r.result), nil
}

// ---------------------------------------------------------------------------
// The schema

// LastSchema is the schema of a model written last; nil — none.
func (s *Store) LastSchema(_ context.Context, model string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vs := s.schemas[model]
	if len(vs) == 0 {
		return nil, nil
	}
	return bytes.Clone(vs[len(vs)-1].schema), nil
}

// EnsureSchema records the layout's schema; a changed one has the rows of
// every table rewritten for the tenants (new key columns filled, the
// Rewrite tables' rows re-encrypted), a unique index over repeated values
// refused.
func (s *Store) EnsureSchema(ctx context.Context, l *port.Layout, tenants []port.Tenant, rewrite port.Rewriter) error {
	sum := sha256.Sum256(l.Schema)
	hash := hex.EncodeToString(sum[:])
	// The rows a schema change rewrites are copied under the lock and
	// rewritten without it: the rewriter reads the keys of this store.
	type stored struct {
		tenant port.Tenant
		table  *port.Table
		row    port.Row
	}
	s.mu.Lock()
	vs := s.schemas[l.Model]
	changed := len(vs) == 0 || vs[len(vs)-1].hash != hash
	var old []stored
	if changed && len(vs) > 0 && rewrite != nil {
		for i := range l.Tables {
			t := &l.Tables[i]
			for _, tn := range tenants {
				for _, r := range s.tab(tn, t).rows {
					old = append(old, stored{tn, t, clone(r)})
				}
			}
		}
	}
	s.mu.Unlock()
	var out []stored
	for _, o := range old {
		r, ch, err := rewrite(ctx, o.tenant, o.table, o.row)
		if err != nil {
			return err
		}
		if ch {
			out = append(out, stored{o.tenant, o.table, r})
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range out {
		if cur := s.tab(o.tenant, o.table).rows[port.ScalarKey(o.row.ID)]; cur != nil {
			*cur = o.row
		}
	}
	for i := range l.Tables {
		t := &l.Tables[i]
		for j := range t.Indexes {
			ix := &t.Indexes[j]
			if !ix.Unique {
				continue
			}
			for _, tn := range tenants {
				seen := map[string]bool{}
				for _, r := range s.tab(tn, t).rows {
					key, ok := indexKey(t, ix, r)
					if !ok {
						continue
					}
					if seen[key] {
						return fmt.Errorf("memrows: model %s: the unique index %s.%s cannot be made: repeated values in tenant %s", l.Model, t.Type, ix.Name, tn)
					}
					seen[key] = true
				}
			}
		}
	}
	if changed {
		s.schemas[l.Model] = append(vs, schemaVersion{hash: hash, schema: bytes.Clone(l.Schema)})
	}
	return nil
}

// indexKey is a row's values of a unique index's columns; false — one is
// none, so the row takes no part in it.
func indexKey(t *port.Table, ix *port.Index, r *port.Row) (string, bool) {
	var b strings.Builder
	for _, c := range ix.Columns {
		var v port.Scalar
		if c == "id" {
			v = r.ID
		} else {
			for i, k := range t.Keys {
				if k.Name == c && i < len(r.Keys) {
					v = r.Keys[i]
				}
			}
		}
		if v == nil {
			return "", false
		}
		fmt.Fprintf(&b, "%T:%v\x00", v, port.ScalarKey(v))
	}
	return b.String(), true
}

// DropTenant removes a tenant's rows, timers, requests, keys and marks.
func (s *Store) DropTenant(_ context.Context, tenant port.Tenant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := string(tenant) + "\x00"
	for k := range s.tables {
		if strings.HasPrefix(k, prefix) {
			delete(s.tables, k)
		}
	}
	for k := range s.timers {
		if k.tenant == tenant {
			delete(s.timers, k)
		}
	}
	for k := range s.requests {
		if k.tenant == tenant {
			delete(s.requests, k)
		}
	}
	for k := range s.skeys {
		if k.tenant == tenant {
			delete(s.skeys, k)
		}
	}
	for k := range s.deleted {
		if strings.HasPrefix(k, prefix) {
			delete(s.deleted, k)
		}
	}
	delete(s.tkeys, tenant)
	delete(s.archive, tenant)
	delete(s.analytics, tenant)
	delete(s.applied, tenant)
	return nil
}

// Cursors lists the memory coordinator's cursors by a prefix (port.CursorLister).
func (s *Store) Cursors(ctx context.Context, prefix string) (map[string]port.Position, error) {
	return s.Coordinator.(port.CursorLister).Cursors(ctx, prefix)
}
