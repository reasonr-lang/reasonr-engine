package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/bus"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/internal/pii"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// EventsConsumer is the name of the outbox consumer that writes the event
// store (Events): its cursor is the bus's read boundary.
const EventsConsumer = kind.EventsConsumer

// BusCursor is the bus cursor in the coordinator. The positions are the
// same as the outbox's, so the cursor of the previous bus consumer
// (publishing from the outbox) continues without publishing again.
const BusCursor = "bus"

// Bus publishes events to the bus from the event store (RFC §31): every
// event in position order, at least once, ordered within an entity. It
// reads only the positions the events consumer has already written (its
// cursor) — so the bus does not see a half-written unit of work. One
// instance runs the stream (lease dispatch:bus); on a bus fault the batch
// repeats from the cursor, and events are neither lost nor reordered.
type Bus struct {
	Feed      port.EventFeed
	Publisher port.Publisher
	Coord     port.Coordinator
	// Store is the number of a bounded context's own store the events are
	// of (compiler plan 0050); 0 — the default store.
	Store int
	// Keys are the keys of the store the events are of: an event's personal
	// values go to the framework's other processes as their ciphertexts
	// with the envelope of these keys (bus.SealedAttribute); nil — they do
	// not go.
	Keys *pii.Keyring
	// Holder is the instance name in the lease; "" — the host, the process
	// and a random suffix.
	Holder   string
	LeaseTTL time.Duration // 0 — 30 s
	Batch    int           // events per batch; 0 — 500
	// Poll is how often to check for new events without a Wake signal; 0 —
	// 500 ms.
	Poll    time.Duration
	Log     *slog.Logger
	Metrics port.Metrics
	// Pause is the pause before a retry after a fault; nil — RetryPause.
	Pause func(attempt int) time.Duration

	Meter *obs.Meter // nil — one over Metrics

	once sync.Once
	wake chan struct{}
}

func (b *Bus) init() {
	b.once.Do(func() {
		if b.LeaseTTL == 0 {
			b.LeaseTTL = 30 * time.Second
		}
		if b.Batch == 0 {
			b.Batch = 500
		}
		if b.Poll == 0 {
			b.Poll = 500 * time.Millisecond
		}
		if b.Log == nil {
			b.Log = slog.New(slog.DiscardHandler)
		}
		if b.Metrics == nil {
			b.Metrics = ports.Nop{}
		}
		if b.Pause == nil {
			b.Pause = RetryPause
		}
		if b.Holder == "" {
			b.Holder = holder()
		}
		b.wake = make(chan struct{}, 1)
		if b.Meter == nil {
			b.Meter = obs.New(b.Metrics, obs.Options{})
		}
	})
}

// Wake reports that the events consumer wrote new events.
func (b *Bus) Wake() {
	b.init()
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// Run publishes events until ctx is cancelled.
func (b *Bus) Run(ctx context.Context) error {
	b.init()
	renew := b.LeaseTTL / 3
	attempt := 0
	defer func() { release(b.Coord, "dispatch:"+BusCursor, b.Holder, time.Now()) }()
	for ctx.Err() == nil {
		ok, err := b.Coord.Acquire(ctx, "dispatch:"+BusCursor, b.Holder, time.Now(), b.LeaseTTL)
		if err != nil || !ok {
			if err != nil {
				b.Log.Warn("bus: the lease is not acquired", "error", err)
			}
			sleep(ctx, renew)
			continue
		}
		for deadline := time.Now().Add(renew); ctx.Err() == nil && time.Now().Before(deadline); {
			_, moved, err := b.publish(ctx)
			switch {
			case err != nil && ctx.Err() == nil:
				b.Meter.Add(obs.BusTotal, "", 1, "*", obs.Failed)
				level := slog.LevelWarn
				if errors.Is(err, port.ErrPermanent) {
					level = slog.LevelError
				}
				attempt++
				b.Log.Log(ctx, level, "bus: events not published, retrying", "attempt", attempt, "error", err)
				sleep(ctx, b.Pause(attempt-1))
			case !moved:
				attempt = 0
				t := time.NewTimer(b.Poll)
				select {
				case <-ctx.Done():
				case <-b.wake:
				case <-t.C:
				}
				t.Stop()
			default:
				attempt = 0
			}
		}
	}
	return nil
}

// PublishDue publishes every event written by now, without a lease (tests,
// like FireDue for timers), and returns their number.
func (b *Bus) PublishDue(ctx context.Context) (int, error) {
	b.init()
	total := 0
	for {
		n, moved, err := b.publish(ctx)
		total += n
		if err != nil || !moved {
			return total, err
		}
	}
}

// publish publishes one batch after the cursor and moves it: n — the
// number published, moved — the cursor moved (positions without events
// move it too).
func (b *Bus) publish(ctx context.Context) (n int, moved bool, err error) {
	cursor, err := b.Coord.Cursor(ctx, BusCursor)
	if err != nil {
		return 0, false, err
	}
	upto, err := b.Coord.Cursor(ctx, EventsConsumer)
	if err != nil || upto <= cursor {
		return 0, false, err
	}
	evs, err := b.Feed.ReadEvents(ctx, cursor, upto, b.Batch)
	if err != nil {
		return 0, false, err
	}
	next := upto
	if len(evs) == b.Batch { // the batch may have cut the last unit
		last := evs[len(evs)-1].Position
		if evs[0].Position == last {
			if evs, err = b.Feed.ReadEvents(ctx, last-1, last, 0); err != nil {
				return 0, false, err
			}
		} else {
			for evs[len(evs)-1].Position == last {
				evs = evs[:len(evs)-1]
			}
			last = evs[len(evs)-1].Position
		}
		next = last
	}
	msgs := make([]port.Message, len(evs))
	for i := range evs {
		msgs[i] = bus.FromEvent(&evs[i])
		if err := b.seal(ctx, &msgs[i], &evs[i]); err != nil {
			return 0, false, err
		}
		if b.Store > 0 {
			// A bounded context's own store's event (compiler plan 0050):
			// its position names the store, so its id is unique.
			msgs[i].Position = kind.StorePosition(b.Store, msgs[i].Position)
		}
	}
	if len(msgs) > 0 {
		start := time.Now()
		if err := b.Publisher.Publish(ctx, msgs); err != nil {
			return 0, false, err
		}
		b.Meter.Observe(obs.BusSeconds, "", time.Since(start).Seconds(), port.MessageEvent.String())
		for i := range msgs {
			b.Meter.Add(obs.BusTotal, "", 1, msgs[i].Channel(), "published")
		}
	}
	if err := b.Coord.SetCursor(ctx, BusCursor, next); err != nil {
		return 0, false, err
	}
	return len(msgs), true, nil
}

// seal adds an event's personal values to its message for the
// framework's other processes: its ciphertexts and their keys' envelope.
func (b *Bus) seal(ctx context.Context, m *port.Message, e *port.EventRecord) error {
	if b.Keys == nil || len(e.Sealed) == 0 {
		return nil
	}
	keys, err := storekit.SealedKeys(e.Sealed)
	if err != nil {
		return err
	}
	env, err := b.Keys.Envelope(ctx, e.Tenant, keys)
	if err != nil {
		return fmt.Errorf("bus: the envelope of %s.%s: %w", e.Type, e.Name, err)
	}
	return bus.WithSealed(m, bus.Sealed{Values: e.Sealed, Envelope: env})
}

// Notifier publishes notifications to the bus without guarantees (RFC
// §13): after commit the kernel passes them to Notify, they are encoded and
// wait in the process queue; Run publishes them in batches. If the queue
// is full or the bus answers with an error, the notifications are lost
// (reasonr_bus_messages_total, outcome dropped).
type Notifier struct {
	Publisher port.Publisher
	Catalog   kind.Catalog
	Buffer    int // notifications in the queue; 0 — 10000
	Batch     int // per batch; 0 — 500
	Log       *slog.Logger
	Metrics   port.Metrics
	Meter     *obs.Meter // nil — one over Metrics

	once  sync.Once
	queue chan queued
}

// queued is a notification waiting for the bus, with its unit's time.
type queued struct {
	m  port.Message
	at time.Time
}

// dropped counts notifications the bus did not get.
func (n *Notifier) dropped(count int, topic string) {
	n.Meter.Add(obs.BusTotal, "", float64(count), topic, "dropped")
}

func (n *Notifier) init() {
	n.once.Do(func() {
		if n.Buffer == 0 {
			n.Buffer = 10000
		}
		if n.Batch == 0 {
			n.Batch = 500
		}
		if n.Log == nil {
			n.Log = slog.New(slog.DiscardHandler)
		}
		if n.Metrics == nil {
			n.Metrics = ports.Nop{}
		}
		n.queue = make(chan queued, n.Buffer)
		if n.Meter == nil {
			n.Meter = obs.New(n.Metrics, obs.Options{})
		}
	})
}

// Notify queues the notifications of a committed unit of work
// (kernel.Config.Notify): it encodes them at once — the arena may be freed
// after it returns — and does not wait for the bus.
func (n *Notifier) Notify(tenant port.Tenant, pos port.Position, at time.Time, a *reasonr.Arena, ns []reasonr.Notification) {
	n.init()
	s, err := n.Catalog.Schema(tenant)
	var msgs []port.Message
	if err == nil {
		msgs, err = bus.NewEncoder(s).Notifications(tenant, pos, at, a, ns)
	}
	if err != nil {
		n.dropped(len(ns), "*")
		n.Log.Warn("bus: notifications not encoded", "tenant", string(tenant), "position", uint64(pos), "error", err)
		return
	}
	for _, m := range msgs {
		select {
		case n.queue <- queued{m, at}:
		default:
			n.dropped(1, m.Channel())
		}
	}
}

// Run publishes notifications from the queue until ctx is cancelled.
func (n *Notifier) Run(ctx context.Context) error {
	n.init()
	for {
		select {
		case <-ctx.Done():
			return nil
		case q := <-n.queue:
			n.send(ctx, q)
		}
	}
}

// Flush publishes the notifications already in the queue (tests).
func (n *Notifier) Flush(ctx context.Context) {
	n.init()
	for {
		select {
		case q := <-n.queue:
			n.send(ctx, q)
		default:
			return
		}
	}
}

// send publishes m and everything already waiting in the queue, up to Batch.
func (n *Notifier) send(ctx context.Context, q queued) {
	msgs, ats := []port.Message{q.m}, []time.Time{q.at}
more:
	for len(msgs) < n.Batch {
		select {
		case q := <-n.queue:
			msgs, ats = append(msgs, q.m), append(ats, q.at)
		default:
			break more
		}
	}
	start := time.Now()
	if err := n.Publisher.Publish(ctx, msgs); err != nil {
		for i := range msgs {
			n.dropped(1, msgs[i].Channel())
		}
		if ctx.Err() == nil {
			n.Log.Warn("bus: notifications not published", "count", len(msgs), "error", err)
		}
		return
	}
	n.Meter.Observe(obs.BusSeconds, "", time.Since(start).Seconds(), port.MessageNotification.String())
	now := time.Now()
	if !ats[0].IsZero() {
		n.Meter.Lag("notifications", "bus", now.Sub(ats[0]))
	}
	for i := range msgs {
		n.Meter.Add(obs.BusTotal, "", 1, msgs[i].Channel(), "published")
		if !ats[i].IsZero() {
			n.Meter.Observe(obs.NotificationSeconds, port.Tenant(""), max(now.Sub(ats[i]), 0).Seconds(), "bus")
		}
	}
}
