// Package training keeps the tours' training tenants outside test mode
// (compiler plan 0059, R3): each person's own, of the model of the tenant
// they are in (their home), filled by the tour's demo, made new once a day.
//
// A training tenant's name says whose it is and of which day:
// training-<home>-<key>-<yyyymmdd>, the key a digest of the home and the
// person. So every process of the engine runs it with the home's model and
// knows whom it admits without a registry; the day the person's tenant was
// filled is a cursor of the main store's coordinator, and its lease lets
// one process fill it. A person's tenant of an earlier day is dropped when
// they train again, or by the sweep after the day's reset (Sweep), which
// reads those cursors.
package training

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/config"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Prefix begins the name of every training tenant.
const Prefix = config.TrainingPrefix

// Key is the person's part of their training tenants' names: a digest of
// the home and the person (the caller's subject), so the name tells no one
// who it is.
func Key(home port.Tenant, person string) string {
	h := sha256.Sum256([]byte(string(home) + "\x00" + person))
	return hex.EncodeToString(h[:6])
}

// Name is the training tenant of the person key in home of the day day (yyyymmdd).
func Name(home port.Tenant, key string, day int) port.Tenant {
	return port.Tenant(Prefix + string(home) + "-" + key + "-" + strconv.Itoa(day))
}

// Parse reads a training tenant's name; ok is false for another tenant.
func Parse(t port.Tenant) (home port.Tenant, key string, day int, ok bool) {
	rest, found := strings.CutPrefix(string(t), Prefix)
	if !found {
		return "", "", 0, false
	}
	i := strings.LastIndexByte(rest, '-')
	if i < 0 {
		return "", "", 0, false
	}
	day, err := strconv.Atoi(rest[i+1:])
	if err != nil || len(rest[i+1:]) != 8 {
		return "", "", 0, false
	}
	rest = rest[:i]
	j := strings.LastIndexByte(rest, '-')
	if j <= 0 || len(rest[j+1:]) != 12 {
		return "", "", 0, false
	}
	return port.Tenant(rest[:j]), rest[j+1:], day, true
}

// Is reports whether t is a training tenant.
func Is(t port.Tenant) bool {
	_, _, _, ok := Parse(t)
	return ok
}

// Day is the training day of the moment now: the date in zone, the one
// before until the reset time of day.
func Day(now time.Time, reset time.Duration, zone *time.Location) int {
	if zone == nil {
		zone = time.UTC
	}
	l := now.In(zone).Add(-reset)
	return l.Year()*10000 + int(l.Month())*100 + l.Day()
}

// Tenants makes and admits the training tenants.
type Tenants struct {
	Reset time.Duration
	Zone  *time.Location
	// Coord keeps each person's day filled (a cursor) and the fill's
	// lease: the main store's coordinator, there once the stores are.
	Coord func() port.Coordinator
	// Fill fills a new training tenant of home's model with the demo
	// scenario ("" — the model's first).
	Fill func(ctx context.Context, home, tenant port.Tenant, scenario string) error
	// Drop drops a tenant's data from every store.
	Drop func(ctx context.Context, tenant port.Tenant) error
	// Holder names this process in the fill's lease.
	Holder string
	// Now is the clock; nil — time.Now.
	Now func() time.Time
	// Wait is how long a call waits for another process's fill; 0 — two minutes.
	Wait time.Duration

	mu      sync.Mutex
	filling map[port.Tenant]chan struct{}
}

func (ts *Tenants) now() time.Time {
	if ts.Now != nil {
		return ts.Now()
	}
	return time.Now()
}

// FillTTL is the lease of a fill: a demo longer than that is taken over.
const FillTTL = 2 * time.Minute

// Ensure is the person's training tenant of today in home, filled by the
// demo scenario the first time today.
func (ts *Tenants) Ensure(ctx context.Context, home port.Tenant, person, scenario string) (port.Tenant, error) {
	if Is(home) {
		return "", errors.New("a training tenant has no training tenant of its own")
	}
	key := Key(home, person)
	day := Day(ts.now(), ts.Reset, ts.Zone)
	t := Name(home, key, day)
	cursor := cursorPrefix + string(home) + ":" + key
	// One fill a process: the others wait for it.
	for {
		ts.mu.Lock()
		if ts.filling == nil {
			ts.filling = map[port.Tenant]chan struct{}{}
		}
		ch, busy := ts.filling[t]
		if !busy {
			ch = make(chan struct{})
			ts.filling[t] = ch
			ts.mu.Unlock()
			break
		}
		ts.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	defer func() {
		ts.mu.Lock()
		close(ts.filling[t])
		delete(ts.filling, t)
		ts.mu.Unlock()
	}()
	wait := ts.Wait
	if wait == 0 {
		wait = 2 * time.Minute
	}
	deadline := ts.now().Add(wait)
	for {
		filled, err := ts.Coord().Cursor(ctx, cursor)
		if err != nil {
			return "", err
		}
		if int(filled) == day {
			return t, nil
		}
		ok, err := ts.Coord().Acquire(ctx, "training-fill:"+string(t), ts.Holder, ts.now(), FillTTL)
		if err != nil {
			return "", err
		}
		if ok {
			if filled != 0 {
				// The day before's, made new: its data goes.
				if err := ts.Drop(ctx, Name(home, key, int(filled))); err != nil {
					return "", fmt.Errorf("the training tenant of %d: %w", filled, err)
				}
			}
			// A fill that stopped halfway left some data: it starts again from none.
			if err := ts.Drop(ctx, t); err != nil {
				return "", err
			}
			if err := ts.Fill(ctx, home, t, scenario); err != nil {
				return "", err
			}
			if err := ts.Coord().SetCursor(ctx, cursor, port.Position(day)); err != nil {
				return "", err
			}
			return t, nil
		}
		// Another process fills it: wait for its cursor.
		if ts.now().After(deadline) {
			return "", fmt.Errorf("the training tenant %s: another process has been filling it for %s", t, wait)
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// cursorPrefix begins each person's cursor: training:<home>:<key>.
const cursorPrefix = "training:"

// SweepTTL is the sweep's lease: one process sweeps at a time.
const SweepTTL = 10 * time.Minute

// ErrNoList: the coordinator does not list its cursors (port.CursorLister).
var ErrNoList = errors.New("the main store's coordinator does not list its cursors: a training tenant stays until its person trains again")

// Sweep drops the training tenants of the days before today, a person's
// who did not come back too; dropped is how many. Each is dropped under
// its person's fill lease, so a fill of today's running at the same time
// keeps its cursor. One process sweeps at a time (its lease).
func (ts *Tenants) Sweep(ctx context.Context) (dropped int, err error) {
	coord := ts.Coord()
	l, ok := coord.(port.CursorLister)
	if !ok {
		return 0, ErrNoList
	}
	if ok, err := coord.Acquire(ctx, "training-sweep", ts.Holder, ts.now(), SweepTTL); err != nil || !ok {
		return 0, err
	}
	cursors, err := l.Cursors(ctx, cursorPrefix)
	if err != nil {
		return 0, err
	}
	today := Day(ts.now(), ts.Reset, ts.Zone)
	for c, pos := range cursors {
		if pos == 0 || int(pos) >= today {
			continue
		}
		rest := strings.TrimPrefix(c, cursorPrefix)
		i := strings.LastIndexByte(rest, ':')
		if i <= 0 {
			continue
		}
		home, key := port.Tenant(rest[:i]), rest[i+1:]
		ok, err := coord.Acquire(ctx, "training-fill:"+string(Name(home, key, today)), ts.Holder, ts.now(), FillTTL)
		if err != nil {
			return dropped, err
		}
		if !ok {
			continue // today's is being filled: its fill drops the old one
		}
		if now, err := coord.Cursor(ctx, c); err != nil || now != pos {
			continue
		}
		if err := ts.Drop(ctx, Name(home, key, int(pos))); err != nil {
			return dropped, fmt.Errorf("the training tenant of %s of %d: %w", home, pos, err)
		}
		if err := coord.SetCursor(ctx, c, 0); err != nil {
			return dropped, err
		}
		dropped++
	}
	return dropped, nil
}

// Sweeping sweeps every period until ctx ends; log says what it dropped.
func (ts *Tenants) Sweeping(ctx context.Context, period time.Duration, log func(dropped int, err error)) {
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		n, err := ts.Sweep(ctx)
		if ctx.Err() != nil {
			return
		}
		if log != nil && (n > 0 || err != nil) {
			log(n, err)
		}
		if errors.Is(err, ErrNoList) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Admits reports whether the person signed in to home may work in the
// training tenant t: it is their own, of any day.
func Admits(home port.Tenant, person string, t port.Tenant) bool {
	h, key, _, ok := Parse(t)
	return ok && h == home && person != "" && key == Key(home, person)
}
