package memrows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// tx is a unit of work in progress: each change it makes leaves its undo,
// run in reverse when the unit fails.
type tx struct {
	s      *Store
	tenant port.Tenant
	undo   []func()
	// guarded are the subjects ("Type:id") of rows the unit replaced with
	// a version check: their keys need no check of their own.
	guarded map[string]bool
}

func (t *tx) rollback() {
	for i := len(t.undo) - 1; i >= 0; i-- {
		t.undo[i]()
	}
}

// put stores a row of a table, its previous one kept for the undo.
func (t *tx) put(tb *table, r port.Row) {
	k := port.ScalarKey(r.ID)
	old, had := tb.rows[k]
	tb.rows[k] = &r
	t.undo = append(t.undo, func() {
		if had {
			tb.rows[k] = old
		} else {
			delete(tb.rows, k)
		}
	})
}

func (t *tx) del(tb *table, id port.Scalar) {
	k := port.ScalarKey(id)
	old, had := tb.rows[k]
	if !had {
		return
	}
	delete(tb.rows, k)
	t.undo = append(t.undo, func() { tb.rows[k] = old })
}

// Commit writes a unit of work atomically (port.RowStore).
func (s *Store) Commit(ctx context.Context, tenant port.Tenant, u *port.UnitRecord) (port.Position, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenced(tenant, u.Fences...); err != nil {
		return 0, err
	}
	t := &tx{s: s, tenant: tenant}
	pos, err := t.run(ctx, u)
	if err != nil {
		t.rollback()
		return 0, err
	}
	if u.Outbox != nil {
		s.changed.Broadcast()
	}
	return pos, nil
}

func (t *tx) run(ctx context.Context, u *port.UnitRecord) (port.Position, error) {
	s := t.s
	if err := t.newKeys(u.NewKeys); err != nil {
		return 0, err
	}
	if u.Fired != nil {
		k := timerKey{t.tenant, *u.Fired}
		old, ok := s.timers[k]
		if !ok {
			return 0, port.ErrTimerGone
		}
		delete(s.timers, k)
		t.undo = append(t.undo, func() { s.timers[k] = old })
	}
	ik := string(t.tenant) + "\x00" + u.Idempotency
	if u.Idempotency != "" && u.Result != nil {
		if r, ok := s.idem[ik]; ok && r.expires.After(u.Now) {
			return 0, port.ErrDuplicateKey
		}
	}
	var pos port.Position
	if u.Outbox != nil {
		for i := range u.Writes {
			if err := t.write(&u.Writes[i]); err != nil {
				return 0, err
			}
		}
		for _, d := range u.Deletes {
			t.del(s.tab(t.tenant, d.Table), d.ID)
		}
		t.timers(u)
		if err := t.checkKeys(u.Keys); err != nil {
			return 0, err
		}
		if len(u.Forget) > 0 {
			t.destroyKeys(u.Forget)
			if err := t.erase(ctx, u.Forget, u.ForgetTables, u.Rewrite); err != nil {
				return 0, err
			}
		}
		s.pos++
		pos = port.Position(s.pos)
		s.outbox = append(s.outbox, outboxEntry{rec: port.OutboxRecord{Tenant: t.tenant, Position: pos, Payload: bytes.Clone(u.Outbox)}, at: time.Now()})
		t.undo = append(t.undo, func() { s.pos--; s.outbox = s.outbox[:len(s.outbox)-1] })
		t.requests(u, pos)
	}
	if u.Idempotency != "" && u.Result != nil {
		result, err := u.Result(pos)
		if err != nil {
			return 0, err
		}
		old, had := s.idem[ik]
		s.idem[ik] = remembered{result: bytes.Clone(result), expires: u.Expires}
		t.undo = append(t.undo, func() {
			if had {
				s.idem[ik] = old
			} else {
				delete(s.idem, ik)
			}
		})
	}
	return pos, nil
}

// write writes a row whole, a projection row, a blind write's increments or
// a row that must only exist.
func (t *tx) write(w *port.RowWrite) error {
	tb := t.s.tab(t.tenant, w.Table)
	cur := tb.rows[port.ScalarKey(w.Row.ID)]
	r := clone(&w.Row)
	switch {
	case w.Ensure:
		if cur != nil {
			return nil
		}
		r.Version = 1
	case len(w.Increments) > 0:
		if cur == nil {
			r.Version = 1
			break
		}
		sum, err := addState(cur.State, w.Increments)
		if err != nil {
			return fmt.Errorf("memrows: the increments of %s: %w", w.Table.Type, err)
		}
		r = clone(cur)
		r.State = sum.text
		r.Version = cur.Version + 1
		for _, inc := range w.Increments {
			for i, k := range w.Table.Keys {
				if k.Name == inc.Column && i < len(r.Keys) {
					r.Keys[i] = sum.sums[inc.Field]
				}
			}
		}
	case w.Projection:
		r.Version = 1
		if cur != nil {
			r.Version = cur.Version + 1
		}
	default:
		switch {
		case w.Row.Version == 0 && cur != nil:
			return port.ErrConflict // another made it first
		case w.Row.Version > 0 && (cur == nil || cur.Version != w.Row.Version):
			return port.ErrConflict
		}
		if cur != nil && w.Table.Personal {
			for _, sub := range cur.Subjects {
				if t.guarded == nil {
					t.guarded = map[string]bool{}
				}
				t.guarded[sub.Type+":"+sub.ID] = true
			}
		}
		r.Version = w.Row.Version + 1
	}
	if err := t.unique(w.Table, tb, &r); err != nil {
		return err
	}
	t.put(tb, r)
	return nil
}

// unique checks the table's unique indexes for the row r.
func (t *tx) unique(tt *port.Table, tb *table, r *port.Row) error {
	for i := range tt.Indexes {
		ix := &tt.Indexes[i]
		if !ix.Unique {
			continue
		}
		key, ok := indexKey(tt, ix, r)
		if !ok {
			continue
		}
		for k, o := range tb.rows {
			if k == port.ScalarKey(r.ID) {
				continue
			}
			if ok2, _ := indexKey(tt, ix, o); ok2 == key {
				return &port.UniqueKeyViolation{Type: tt.Type, Index: ix.Name}
			}
		}
	}
	return nil
}

// timers sets and deletes the unit's timers.
func (t *tx) timers(u *port.UnitRecord) {
	s := t.s
	for _, id := range u.DeleteTimers {
		k := timerKey{t.tenant, id}
		if old, ok := s.timers[k]; ok {
			delete(s.timers, k)
			t.undo = append(t.undo, func() { s.timers[k] = old })
		}
	}
	for _, rec := range u.Timers {
		k := timerKey{t.tenant, rec.ID}
		old, had := s.timers[k]
		s.timerSeq++
		s.timers[k] = &timer{rec: rec, seq: s.timerSeq}
		t.undo = append(t.undo, func() {
			if had {
				s.timers[k] = old
			} else {
				delete(s.timers, k)
			}
		})
	}
}

// requests queues the unit's external requests, each once by its key.
func (t *tx) requests(u *port.UnitRecord, pos port.Position) {
	s := t.s
	for i, r := range u.Requests {
		k := timerKey{t.tenant, r.Key}
		if _, ok := s.requests[k]; ok {
			continue
		}
		s.requests[k] = &request{q: port.QueuedRequest{Tenant: t.tenant, Position: pos, At: u.Now, Request: r},
			seq: int64(pos)<<16 | int64(i)}
		t.undo = append(t.undo, func() { delete(s.requests, k) })
	}
}

// ---------------------------------------------------------------------------
// Keys and forget (RFC §20)

func (t *tx) newKeys(keys []port.WrappedKey) error {
	s := t.s
	for _, k := range keys {
		sk := subjectKey{t.tenant, k.Subject}
		cur := s.skeys[sk]
		switch {
		case k.Version == 1 && cur != nil, k.Version > 1 && (cur == nil || cur.version != k.Version-1 || cur.wrapped != nil):
			return fmt.Errorf("%w: the subject key %s %s was created concurrently", port.ErrConflict, k.Subject.Type, k.Subject.ID)
		}
		s.skeys[sk] = &subjectKeyRec{version: k.Version, wrapped: bytes.Clone(k.Wrapped)}
		t.undo = append(t.undo, func() {
			if cur != nil {
				s.skeys[sk] = cur
			} else {
				delete(s.skeys, sk)
			}
		})
	}
	return nil
}

func (t *tx) checkKeys(used []port.KeyVersion) error {
	for _, kv := range used {
		if t.guarded[kv.Subject.Type+":"+kv.Subject.ID] {
			continue
		}
		k := t.s.skeys[subjectKey{t.tenant, kv.Subject}]
		if k == nil || k.version != kv.Version || k.wrapped == nil {
			return fmt.Errorf("%w: the subject key was destroyed before the commit", port.ErrConflict)
		}
	}
	return nil
}

func (t *tx) destroyKeys(refs []port.SubjectRef) {
	for _, ref := range refs {
		k := t.s.skeys[subjectKey{t.tenant, ref}]
		if k == nil || k.wrapped == nil {
			continue
		}
		old := k.wrapped
		k.wrapped = nil
		t.undo = append(t.undo, func() { k.wrapped = old })
	}
}

// erase rewrites the rows of the tables with the subjects' values.
func (t *tx) erase(ctx context.Context, refs []port.SubjectRef, tables []*port.Table, rewrite port.Rewriter) error {
	if rewrite == nil {
		return nil
	}
	for _, tt := range tables {
		if !tt.Personal {
			continue
		}
		tb := t.s.tab(t.tenant, tt)
		for _, r := range rowsOf(tb) {
			if !slices.ContainsFunc(r.Subjects, func(sub port.SubjectRef) bool { return slices.Contains(refs, sub) }) {
				continue
			}
			out, changed, err := rewrite(ctx, t.tenant, tt, clone(r))
			if err != nil {
				return err
			}
			if changed {
				out.Version = r.Version + 1
				t.put(tb, out)
			}
		}
	}
	return nil
}

// rowsOf is a table's rows in a stable order (by id).
func rowsOf(tb *table) []*port.Row {
	out := make([]*port.Row, 0, len(tb.rows))
	for _, r := range tb.rows {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *port.Row) int { return compare(0, a.ID, b.ID) })
	return out
}

// TenantKey is the tenant's wrapped key; nil — none yet (port.KeyStore).
func (s *Store) TenantKey(_ context.Context, tenant port.Tenant) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Clone(s.tkeys[tenant]), nil
}

// CreateTenantKey keeps wrapped as the tenant's key unless it has one: the
// kept one is returned.
func (s *Store) CreateTenantKey(_ context.Context, tenant port.Tenant, wrapped []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k, ok := s.tkeys[tenant]; ok {
		return bytes.Clone(k), nil
	}
	s.tkeys[tenant] = bytes.Clone(wrapped)
	return bytes.Clone(wrapped), nil
}

// SubjectKeys are the subjects' keys there are, tombstones too.
func (s *Store) SubjectKeys(_ context.Context, tenant port.Tenant, refs []port.SubjectRef) ([]port.WrappedKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []port.WrappedKey
	for _, ref := range refs {
		if k := s.skeys[subjectKey{tenant, ref}]; k != nil {
			out = append(out, port.WrappedKey{Subject: ref, Version: k.version, Wrapped: bytes.Clone(k.wrapped)})
		}
	}
	return out, nil
}

// CreateSubjectKey keeps a subject's key: a new one at version 1, the next
// version over a tombstone; a live key stays and is returned.
func (s *Store) CreateSubjectKey(_ context.Context, tenant port.Tenant, ref port.SubjectRef, wrapped []byte) (port.WrappedKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sk := subjectKey{tenant, ref}
	k := s.skeys[sk]
	switch {
	case k == nil:
		k = &subjectKeyRec{version: 1, wrapped: bytes.Clone(wrapped)}
		s.skeys[sk] = k
	case k.wrapped == nil:
		k.version++
		k.wrapped = bytes.Clone(wrapped)
	}
	return port.WrappedKey{Subject: ref, Version: k.version, Wrapped: bytes.Clone(k.wrapped)}, nil
}

// ---------------------------------------------------------------------------
// Asynchronous projections

// Apply applies a unit's projection rows at position pos: a row older than
// its stored version or its deletion mark is left as it is.
func (s *Store) Apply(ctx context.Context, tenant port.Tenant, pos port.Position, writes []port.RowWrite, deletes []port.RowDelete,
	forget []port.SubjectRef, forgetTables []*port.Table, rewrite port.Rewriter) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := &tx{s: s, tenant: tenant}
	for i := range writes {
		t.applyRow(pos, writes[i].Table, writes[i].Key, writes[i].Row, false)
	}
	for _, d := range deletes {
		t.applyRow(pos, d.Table, d.Key, port.Row{ID: d.ID}, true)
	}
	if len(forget) > 0 {
		if err := t.erase(ctx, forget, forgetTables, rewrite); err != nil {
			t.rollback()
			return err
		}
	}
	if pos > s.applied[tenant] {
		s.applied[tenant] = pos
	}
	return nil
}

var _ port.BatchProjections = (*Store)(nil)

// ApplyBatch applies the rows of several units of work at once, each at
// its position by the rules of Apply, and records each tenant's position.
func (s *Store) ApplyBatch(_ context.Context, batch []port.ProjectionBatch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range batch {
		t := &tx{s: s, tenant: b.Tenant}
		for _, r := range b.Rows {
			t.applyRow(r.Pos, r.Table, r.Key, r.Row, r.Delete)
		}
		if b.Position > s.applied[b.Tenant] {
			s.applied[b.Tenant] = b.Position
		}
	}
	return nil
}

func (t *tx) applyRow(pos port.Position, tt *port.Table, key string, r port.Row, del bool) {
	s := t.s
	tb := s.tab(t.tenant, tt)
	if key == "" {
		key = fmt.Sprint(port.ScalarKey(r.ID))
	}
	mark := tableKey(t.tenant, tt.Type) + "\x00" + key
	var version uint64
	if cur := tb.rows[port.ScalarKey(r.ID)]; cur != nil {
		version = cur.Version
	}
	if uint64(pos) <= max(version, s.deleted[mark]) {
		return
	}
	if del {
		t.del(tb, r.ID)
		s.deleted[mark] = uint64(pos)
		return
	}
	r = clone(&r)
	r.Version = uint64(pos)
	t.put(tb, r)
	delete(s.deleted, mark)
}

// Applied is the last position applied for a tenant.
func (s *Store) Applied(_ context.Context, tenant port.Tenant) (port.Position, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applied[tenant], nil
}

// ---------------------------------------------------------------------------
// The increments of a blind write (compiler plan 0032)

type summed struct {
	text []byte
	sums map[string]port.Scalar
}

// addState adds the increments to a state's fields, the other fields as they are.
func addState(state []byte, incs []port.Increment) (summed, error) {
	out := summed{sums: map[string]port.Scalar{}}
	dec := json.NewDecoder(bytes.NewReader(state))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return out, errors.New("the state is not an object")
	}
	byField := map[string]*port.Increment{}
	for i := range incs {
		byField[incs[i].Field] = &incs[i]
	}
	var b bytes.Buffer
	b.WriteByte('{')
	seen := map[string]bool{}
	field := func(name string, raw []byte) {
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		key, _ := json.Marshal(name)
		b.Write(key)
		b.WriteByte(':')
		b.Write(raw)
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return out, err
		}
		name, _ := tok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return out, err
		}
		if inc := byField[name]; inc != nil {
			seen[name] = true
			sum, err := add(raw, inc)
			if err != nil {
				return out, fmt.Errorf("%s: %w", name, err)
			}
			raw, out.sums[name] = sum.json, sum.scalar
		}
		field(name, raw)
	}
	for i := range incs {
		if inc := &incs[i]; !seen[inc.Field] {
			sum, err := add(nil, inc)
			if err != nil {
				return out, err
			}
			out.sums[inc.Field] = sum.scalar
			field(inc.Field, sum.json)
		}
	}
	b.WriteByte('}')
	out.text = b.Bytes()
	return out, nil
}

type sum struct {
	json   []byte
	scalar port.Scalar
}

func add(raw json.RawMessage, inc *port.Increment) (sum, error) {
	none := len(raw) == 0 || string(raw) == "null"
	switch inc.Kind {
	case port.ColInt:
		var cur int64
		if !none {
			n, err := strconv.ParseInt(string(raw), 10, 64)
			if err != nil {
				return sum{}, err
			}
			cur = n
		}
		d, _ := inc.Delta.(int64)
		s := cur + d
		if (d > 0 && s < cur) || (d < 0 && s > cur) || inc.Small && (s > math.MaxInt32 || s < math.MinInt32) {
			return sum{}, errors.New("the sum overflows")
		}
		return sum{json: strconv.AppendInt(nil, s, 10), scalar: s}, nil
	case port.ColFloat:
		var cur float64
		if !none {
			f, err := strconv.ParseFloat(string(raw), 64)
			if err != nil {
				return sum{}, err
			}
			cur = f
		}
		d, _ := inc.Delta.(float64)
		s := cur + d
		return sum{json: strconv.AppendFloat(nil, s, 'g', -1, 64), scalar: s}, nil
	case port.ColNumeric:
		cur := "0"
		if !none {
			if err := json.Unmarshal(raw, &cur); err != nil {
				return sum{}, err
			}
		}
		d, _ := inc.Delta.(string)
		s, err := addDecimal(cur, d)
		if err != nil {
			return sum{}, err
		}
		text, _ := json.Marshal(s)
		return sum{json: text, scalar: s}, nil
	}
	return sum{}, fmt.Errorf("an increment of a column of kind %d", inc.Kind)
}

// addDecimal adds two decimals exactly, without the fraction's trailing zeros.
func addDecimal(a, b string) (string, error) {
	x, ok := new(big.Rat).SetString(a)
	if !ok {
		return "", fmt.Errorf("decimal %q", a)
	}
	y, ok := new(big.Rat).SetString(b)
	if !ok {
		return "", fmt.Errorf("decimal %q", b)
	}
	scale := max(fraction(a), fraction(b))
	s := new(big.Rat).Add(x, y).FloatString(scale)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if s == "-0" {
		s = "0"
	}
	return s, nil
}

func fraction(s string) int {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		return len(s) - i - 1
	}
	return 0
}
