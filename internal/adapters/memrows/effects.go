package memrows

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

var (
	_ port.Transfer = (*Store)(nil)
	_ port.RowSink  = (*Store)(nil)
)

// ---------------------------------------------------------------------------
// Timers

// Lease takes the timers due by req.Now that no other lease holds, in the
// order of their moments and of their setting (port.TimerStore).
func (s *Store) Lease(_ context.Context, req port.LeaseRequest) ([]port.LeasedTimerRecord, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	now := req.Now.UnixNano()
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []timerKey
	for k, tm := range s.timers {
		if tm.dead != "" || req.Tenant != "" && k.tenant != req.Tenant {
			continue
		}
		off := int64(0)
		if req.Scenario {
			off = int64(tm.rec.Offset)
		}
		if tm.rec.At.UnixNano()+off <= now && tm.leaseUntil+off <= now {
			due = append(due, k)
		}
	}
	slices.SortFunc(due, func(a, b timerKey) int {
		x, y := s.timers[a], s.timers[b]
		if c := x.rec.At.Compare(y.rec.At); c != 0 {
			return c
		}
		return int(x.seq - y.seq)
	})
	if len(due) > limit {
		due = due[:limit]
	}
	out := make([]port.LeasedTimerRecord, 0, len(due))
	for _, k := range due {
		tm := s.timers[k]
		tm.attempts++
		tm.leaseUntil = req.Now.Add(req.TTL).UnixNano()
		if req.Scenario {
			tm.leaseUntil -= int64(tm.rec.Offset)
		}
		rec := tm.rec
		rec.Args, rec.Sealed, rec.EntityID = bytes.Clone(rec.Args), bytes.Clone(rec.Sealed), bytes.Clone(rec.EntityID)
		rec.At = rec.At.UTC()
		out = append(out, port.LeasedTimerRecord{Tenant: k.tenant, TimerRecord: rec, Attempts: tm.attempts})
	}
	if req.Scenario { // as they fire by the scenario's clock
		slices.SortStableFunc(out, func(a, b port.LeasedTimerRecord) int { return a.At.Add(a.Offset).Compare(b.At.Add(b.Offset)) })
	}
	return out, nil
}

// Retry leaves a timer to be leased again at at.
func (s *Store) Retry(_ context.Context, tenant port.Tenant, id [16]byte, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tm := s.timers[timerKey{tenant, id}]; tm != nil {
		tm.leaseUntil = at.UnixNano()
	}
	return nil
}

// Dead marks a timer dead: it is leased no more.
func (s *Store) Dead(_ context.Context, tenant port.Tenant, id [16]byte, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tm := s.timers[timerKey{tenant, id}]; tm != nil {
		tm.dead = reason
	}
	return nil
}

// Revive gives the dead timers of a tenant ("" — of every one) new attempts.
func (s *Store) Revive(_ context.Context, tenant port.Tenant) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k, tm := range s.timers {
		if tm.dead != "" && (tenant == "" || k.tenant == tenant) {
			tm.dead, tm.attempts, tm.leaseUntil = "", 0, 0
			n++
		}
	}
	return n, nil
}

// ExportTimers gives a tenant's timers and sequences (port.Transfer).
func (s *Store) ExportTimers(_ context.Context, tenant port.Tenant) (port.TimerExport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := port.TimerExport{Sequences: map[string]int64{}}
	var keys []timerKey
	for k := range s.timers {
		if k.tenant == tenant {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b timerKey) int { return int(s.timers[a].seq - s.timers[b].seq) })
	for _, k := range keys {
		out.Timers = append(out.Timers, s.timers[k].rec)
	}
	prefix := "seq:" + string(tenant) + ":"
	for k, v := range s.counters {
		if typ, ok := strings.CutPrefix(k, prefix); ok {
			out.Sequences[typ] = v
		}
	}
	return out, nil
}

// ImportSequences raises a tenant's sequences to at least seqs.
func (s *Store) ImportSequences(_ context.Context, tenant port.Tenant, seqs map[string]int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for typ, v := range seqs {
		k := "seq:" + string(tenant) + ":" + typ
		s.counters[k] = max(s.counters[k], v)
	}
	return nil
}

// ClearTimers deletes a tenant's timers.
func (s *Store) ClearTimers(_ context.Context, tenant port.Tenant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.timers {
		if k.tenant == tenant {
			delete(s.timers, k)
		}
	}
	return nil
}

// PutRows writes rows a kind keeps elsewhere, each only over an older
// version (port.RowSink).
func (s *Store) PutRows(_ context.Context, tenant port.Tenant, rows []port.RowWrite) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range rows {
		tb := s.tab(tenant, w.Table)
		if cur := tb.rows[port.ScalarKey(w.Row.ID)]; cur != nil && cur.Version >= w.Row.Version {
			continue
		}
		r := clone(&w.Row)
		tb.rows[port.ScalarKey(r.ID)] = &r
	}
	return nil
}

// ---------------------------------------------------------------------------
// The outbox

// Read gives the outbox's entries after from in position order (port.Outbox).
func (s *Store) Read(_ context.Context, from port.Position, limit int) ([]port.OutboxRecord, error) {
	if limit <= 0 {
		limit = 1000
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i, _ := slices.BinarySearchFunc(s.outbox, from+1, func(e outboxEntry, p port.Position) int { return int(e.rec.Position - p) })
	var out []port.OutboxRecord
	for ; i < len(s.outbox) && len(out) < limit; i++ {
		r := s.outbox[i].rec
		r.Payload = bytes.Clone(r.Payload)
		out = append(out, r)
	}
	return out, nil
}

// Wait returns once the outbox has an entry after after, or the context ends.
func (s *Store) Wait(ctx context.Context, after port.Position) error {
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.changed.Broadcast()
		s.mu.Unlock()
	})
	defer stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.pos <= int64(after) {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.changed.Wait()
	}
	return nil
}

// Trim deletes the entries up to upto written before before, but those a
// dead letter names (port.OutboxTrimmer).
func (s *Store) Trim(ctx context.Context, upto port.Position, before time.Time) (int64, error) {
	dead, err := s.DeadLetters(ctx, "")
	if err != nil {
		return 0, err
	}
	keep := map[port.Position]bool{}
	for _, d := range dead {
		keep[d.Position] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	s.outbox = slices.DeleteFunc(s.outbox, func(e outboxEntry) bool {
		gone := e.rec.Position <= upto && !keep[e.rec.Position] && e.at.Before(before)
		if gone {
			n++
		}
		return gone
	})
	return n, nil
}

// ---------------------------------------------------------------------------
// External requests

// LeaseRequests takes the requests due by now, each for ttl, in the order
// they were written (port.Requests); a request with a deadline timer gets
// its moment, or TimerGone when the timer fired or went.
func (s *Store) LeaseRequests(_ context.Context, now time.Time, limit int, ttl time.Duration) ([]port.QueuedRequest, error) {
	if limit <= 0 {
		limit = 100
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []*request
	for _, r := range s.requests {
		if r.nextAt <= now.UnixNano() {
			due = append(due, r)
		}
	}
	slices.SortFunc(due, func(a, b *request) int {
		if a.nextAt != b.nextAt {
			return int(a.nextAt - b.nextAt)
		}
		return int(a.seq - b.seq)
	})
	if len(due) > limit {
		due = due[:limit]
	}
	out := make([]port.QueuedRequest, 0, len(due))
	for _, r := range due {
		r.nextAt = now.Add(ttl).UnixNano()
		r.q.Attempts++
		q := r.q
		q.At = q.At.UTC()
		q.Request.Args, q.Request.Sealed = bytes.Clone(q.Request.Args), bytes.Clone(q.Request.Sealed)
		if q.Request.Timer != nil {
			if tm := s.timers[timerKey{q.Tenant, *q.Request.Timer}]; tm != nil {
				q.Deadline = tm.rec.At.UTC()
			} else {
				q.TimerGone = true
			}
		}
		out = append(out, q)
	}
	return out, nil
}

// RequestDone deletes a delivered request.
func (s *Store) RequestDone(_ context.Context, tenant port.Tenant, key [16]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.requests, timerKey{tenant, key})
	return nil
}

// RetryRequest leaves a request to be leased again at at.
func (s *Store) RetryRequest(_ context.Context, tenant port.Tenant, key [16]byte, at time.Time, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.requests[timerKey{tenant, key}]; r != nil {
		r.nextAt = at.UnixNano()
	}
	return nil
}

// ---------------------------------------------------------------------------
// The event store

// Append keeps events, each once by its position, entity and number (port.EventLog).
func (s *Store) Append(_ context.Context, events []port.EventRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range events {
		k := eventKey{e.Position, e.Entity, e.Seq}
		if _, ok := s.events[k]; !ok {
			s.events[k] = e
		}
	}
	return nil
}

// Events are the events kept, in position order: for tests.
func (s *Store) Events() []port.EventRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]port.EventRecord, 0, len(s.events))
	for _, e := range s.events {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b port.EventRecord) int {
		if a.Position != b.Position {
			return int(a.Position - b.Position)
		}
		if a.Entity != b.Entity {
			return a.Entity - b.Entity
		}
		return a.Seq - b.Seq
	})
	return out
}

// Dump is everything the store keeps as bytes — the rows, the outbox, the
// timers, the requests, the events, the kept responses — for the tests
// that look for plaintext personal data in it.
func (s *Store) Dump() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b bytes.Buffer
	for _, tb := range s.tables {
		for _, r := range tb.rows {
			b.Write(r.State)
			b.Write(r.Sealed)
			for _, k := range r.Keys {
				if v, ok := k.(string); ok {
					b.WriteString(v)
				}
			}
		}
	}
	for _, e := range s.outbox {
		b.Write(e.rec.Payload)
	}
	for _, tm := range s.timers {
		b.Write(tm.rec.Args)
		b.Write(tm.rec.Sealed)
	}
	for _, r := range s.requests {
		b.Write(r.q.Request.Args)
		b.Write(r.q.Request.Sealed)
	}
	for _, e := range s.events {
		b.Write(e.Args)
		b.Write(e.Sealed)
	}
	for _, r := range s.idem {
		b.Write(r.result)
	}
	return b.Bytes()
}

var _ port.EventFeed = (*Store)(nil)

// ReadEvents gives the events of the positions in (after, upto], in
// position, entity and number order (port.EventFeed).
func (s *Store) ReadEvents(_ context.Context, after, upto port.Position, limit int) ([]port.EventRecord, error) {
	var out []port.EventRecord
	for _, e := range s.Events() {
		if e.Position <= after || e.Position > upto {
			continue
		}
		e.Args, e.Sealed, e.ID = bytes.Clone(e.Args), bytes.Clone(e.Sealed), bytes.Clone(e.ID)
		out = append(out, e)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, nil
}
