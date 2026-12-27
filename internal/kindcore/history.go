package kindcore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// History is a store that reads an entity's event history (compiler plan
// 0028): the engine's reasonr.HistoryEnv delegates to it.
type History interface {
	History(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value, size int, cursor string) ([]reasonr.HistoryEntry, string, error)
}

// EventLog is the event store (events:) the kernel reads entity histories
// from: the effect stream writes a unit's events there after its commit,
// and Reached reports whether the events of every unit up to the position
// after are written, so a query with After waits for it — the caller sees
// its own events.
type EventLog interface {
	History
	Reached(ctx context.Context, tenant port.Tenant, after port.Position) (bool, error)
}

// HistoryImporter is a store of entity histories (the event store, else the
// main store) that takes the history a logical import brings (RFC §32):
// reasonrd import archives it, histories read it after the tenant's own
// events, nothing reacts to it.
type HistoryImporter interface {
	ImportHistory(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, events []ImportedEvent) error
	// ExportHistory passes every event of the tenant to fn: the archive in
	// its order, then the tenant's own events by position.
	ExportHistory(ctx context.Context, tenant port.Tenant, fn func(port.EventRecord) error) error
}

// ImportedEvent is an event of an imported history: the entity, the event
// (a method of its type), its arguments (personal ones none), when, and
// its number in the archive (from 1, in the order of time).
type ImportedEvent struct {
	Type  reasonr.TypeRef
	ID    reasonr.Value
	Event reasonr.MethodRef
	Args  reasonr.Value
	At    time.Time
	Seq   int
	// By is who made it in the source; Moved when the import brought it;
	// Reconstructed — a fact the source kept only as a state; Start — the
	// start entry of a record without history, no event (compiler plan
	// 0068).
	By            string
	Moved         time.Time
	Reconstructed bool
	Start         bool
}

// EventsConsumer is the effect stream consumer that writes the event store:
// its cursor is the position up to which the events are written.
const EventsConsumer = "events"

// ProjectionsConsumer is the effect stream consumer that writes the
// asynchronous projections of a store: its cursor is the position up to
// which they are applied, for every tenant.
func ProjectionsConsumer(store string) string { return "projections:" + store }

// ParseHistoryCursor parses a cursor of HistoryPage; "" is the newest end.
func ParseHistoryCursor(s string) (port.HistoryCursor, error) {
	if s == "" {
		return port.HistoryCursor{}, nil
	}
	p, q, ok := strings.Cut(s, ".")
	pos, err1 := strconv.ParseUint(p, 10, 64)
	seq, err2 := strconv.Atoi(q)
	if !ok || err1 != nil || err2 != nil || seq < 0 || pos == 0 && seq == 0 {
		return port.HistoryCursor{}, fmt.Errorf("invalid history cursor %q", s)
	}
	return port.HistoryCursor{Position: port.Position(pos), Seq: seq}, nil
}

// HistoryPage turns event records, newest first, into history entries: at
// most size of them, and the cursor of the next page ("" when recs has no
// more than size records — the caller reads size+1 to know).
func HistoryPage(recs []port.EventRecord, size int) ([]reasonr.HistoryEntry, string, error) {
	next := ""
	if len(recs) > size {
		recs = recs[:size]
		last := recs[size-1]
		next = strconv.FormatUint(uint64(last.Position), 10) + "." + strconv.Itoa(last.Seq)
	}
	out := make([]reasonr.HistoryEntry, len(recs))
	for i, r := range recs {
		args, err := historyArgs(r.Args)
		if err != nil {
			return nil, "", fmt.Errorf("history: %s.%s: %w", r.Type, r.Name, err)
		}
		out[i] = reasonr.HistoryEntry{Event: r.Name, At: r.At, Args: args, By: r.By, Moved: r.Moved, Reconstructed: r.Reconstructed}
	}
	return out, next, nil
}

// historyArgs reads the arguments of an event in their JSON order: a string
// as it is, null (a personal argument) as empty, other values as JSON.
func historyArgs(data []byte) ([]reasonr.HistoryArg, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("arguments are not an object")
	}
	var out []reasonr.HistoryArg
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, _ := t.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		v := string(raw)
		switch {
		case v == "null":
			v = ""
		case strings.HasPrefix(v, `"`):
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return nil, err
			}
			v = s
		}
		out = append(out, reasonr.HistoryArg{Name: name, Value: v})
	}
	return out, nil
}

// UnitEvent is an event read for a replay (compiler plan 0051, G2): its
// unit's position, its number, the event with its personal arguments open
// where their keys are kept, and Missing — the personal arguments it had
// that are not here (no key, a forgotten subject).
type UnitEvent struct {
	Position port.Position
	Seq      int
	Event    reasonr.Event
	Missing  []string
}

// EventReader reads an entity's events oldest first, those of the units
// before a position (0 — every one), for a replay to fold its state.
// open: false — the personal arguments stay sealed, as a package without
// the keys has them.
type EventReader interface {
	EntityEvents(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value, before port.Position, open bool) ([]UnitEvent, error)
}
