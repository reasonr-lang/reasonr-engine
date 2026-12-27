package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The files of a logical backup (RFC §32): an export carries the content of
// every file its entities refer to, a line per file after the entities, and
// an import puts them back into the file store with their identifiers, so
// the values in the states keep pointing at them.

// exportFile is a file's line: its value and its content (base64).
type exportFile struct {
	File fileValue `json:"file"`
	Data []byte    `json:"data"`
}

// fileValue is a file's value in canonical JSON.
type fileValue struct {
	ID    string `json:"id"`
	Media string `json:"media"`
	Size  int64  `json:"size"`
	Name  string `json:"name,omitempty"`
}

func (f fileValue) file() reasonr.File {
	return reasonr.File{ID: f.ID, Media: f.Media, Size: f.Size, Name: f.Name}
}

// fieldFiles collects the files a state (canonical JSON of the fields)
// refers to, by their identifiers.
func fieldFiles(sc *reasonr.Schema, fields []reasonr.FieldInfo, raw []byte, out map[string]fileValue) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return err
	}
	for i := range fields {
		if v, ok := obj[fields[i].Name]; ok {
			if err := valueFiles(sc, fields[i].Type, v, out); err != nil {
				return fmt.Errorf("%s: %w", fields[i].Name, err)
			}
		}
	}
	return nil
}

// valueFiles collects the files of a value of type t.
func valueFiles(sc *reasonr.Schema, t reasonr.Type, raw json.RawMessage, out map[string]fileValue) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	switch t.Kind {
	case reasonr.KindString:
		if t.Format != reasonr.FormatFile {
			return nil
		}
		var f fileValue
		if err := json.Unmarshal(raw, &f); err != nil {
			return err
		}
		if f.ID != "" {
			out[f.ID] = f
		}
	case reasonr.KindRecord:
		ti := sc.Type(t.Ref)
		if ti == nil {
			return nil
		}
		return fieldFiles(sc, ti.Fields, raw, out)
	case reasonr.KindList, reasonr.KindSet:
		if t.Elem == nil {
			return nil
		}
		var xs []json.RawMessage
		if err := json.Unmarshal(raw, &xs); err != nil {
			return err
		}
		for _, x := range xs {
			if err := valueFiles(sc, *t.Elem, x, out); err != nil {
				return err
			}
		}
	case reasonr.KindMap:
		if t.Elem == nil || t.Key == nil {
			return nil
		}
		if raw[0] == '{' { // string keys
			var m map[string]json.RawMessage
			if err := json.Unmarshal(raw, &m); err != nil {
				return err
			}
			for _, x := range m {
				if err := valueFiles(sc, *t.Elem, x, out); err != nil {
					return err
				}
			}
			return nil
		}
		var pairs [][2]json.RawMessage
		if err := json.Unmarshal(raw, &pairs); err != nil {
			return err
		}
		for _, p := range pairs {
			if err := valueFiles(sc, *t.Key, p[0], out); err != nil {
				return err
			}
			if err := valueFiles(sc, *t.Elem, p[1], out); err != nil {
				return err
			}
		}
	}
	return nil
}

// exportFiles writes the content of the files: a line per file in the
// order of their identifiers. A file the store has not (or a test's,
// without content) is missing: its identifier is returned, the export goes
// on.
func exportFiles(ctx context.Context, store kind.FileStore, tenant port.Tenant, files map[string]fileValue, enc *json.Encoder) (n int, missing []string, err error) {
	ids := make([]string, 0, len(files))
	for id := range files {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if store == nil {
			missing = append(missing, id)
			continue
		}
		rc, f, err := store.Open(ctx, tenant, id)
		if errors.Is(err, kind.ErrNoFile) || errors.Is(err, kind.ErrTestFile) {
			missing = append(missing, id)
			continue
		}
		if err != nil {
			return n, missing, fmt.Errorf("the file %s: %w", id, err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return n, missing, fmt.Errorf("the file %s: %w", id, err)
		}
		line := exportFile{File: fileValue{ID: id, Media: f.Media, Size: int64(len(data)), Name: f.Name}, Data: data}
		if err := enc.Encode(line); err != nil {
			return n, missing, err
		}
		n++
	}
	return n, missing, nil
}

// importFile puts a file's line into the store.
func importFile(ctx context.Context, store kind.FileStore, tenant port.Tenant, raw []byte) error {
	var line exportFile
	if err := json.Unmarshal(raw, &line); err != nil {
		return err
	}
	f := line.File
	if f.ID == "" || f.Media == "" {
		return errors.New("a file has an id and a media type")
	}
	if int64(len(line.Data)) != f.Size {
		return fmt.Errorf("the file %s has %d bytes, its value says %d", f.ID, len(line.Data), f.Size)
	}
	r, ok := store.(kind.FileRestorer)
	if !ok {
		return errors.New("the file store takes no restored files (files:)")
	}
	return r.Restore(ctx, tenant, f.file(), line.Data)
}

func sortedFileIDs(m map[string]fileValue) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// The history of a logical backup (RFC §32): an export carries every
// event of the tenant, a line per event in the order of time; an import
// archives them (kind.HistoryImporter): the entities' histories show them
// before the tenant's own events, nothing reacts to them. Personal
// arguments are not carried (the history shows them empty).

// exportEvent is an event's line: "Type.event", the entity, the arguments,
// when.
type exportEvent struct {
	Event string          `json:"event"`
	ID    json.RawMessage `json:"id"`
	Args  json.RawMessage `json:"args"`
	At    time.Time       `json:"at"`
	// By is who made it; Moved when an import brought it from another
	// system; Reconstructed — a fact the source kept only as a state
	// (compiler plan 0068). An import from such a system writes them.
	By            string     `json:"by,omitempty"`
	Moved         *time.Time `json:"moved,omitempty"`
	Reconstructed bool       `json:"reconstructed,omitempty"`
}

// exportHistory writes the tenant's history; no history store — none.
func exportHistory(ctx context.Context, store any, tenant port.Tenant, enc *json.Encoder) (int, error) {
	h, ok := store.(kind.HistoryImporter)
	if !ok {
		return 0, nil
	}
	n := 0
	err := h.ExportHistory(ctx, tenant, func(r port.EventRecord) error {
		args := r.Args
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		n++
		line := exportEvent{Event: r.Type + "." + r.Name, ID: r.ID, Args: args, At: r.At.UTC(), By: r.By, Reconstructed: r.Reconstructed}
		if !r.Moved.IsZero() {
			m := r.Moved.UTC()
			line.Moved = &m
		}
		return enc.Encode(line)
	})
	return n, err
}

// historyLine reads an event's line as an imported event of the model.
func historyLine(vals *codecs.Values, byName map[string]*reasonr.TypeInfo, a *reasonr.Arena, raw []byte) (kind.ImportedEvent, error) {
	var line exportEvent
	if err := json.Unmarshal(raw, &line); err != nil {
		return kind.ImportedEvent{}, err
	}
	i := strings.LastIndexByte(line.Event, '.')
	if i < 0 {
		return kind.ImportedEvent{}, fmt.Errorf("the event %q is not Type.event", line.Event)
	}
	ti := byName[line.Event[:i]]
	if ti == nil {
		return kind.ImportedEvent{}, fmt.Errorf("the model has no %s", line.Event[:i])
	}
	var moved time.Time
	if line.Moved != nil {
		moved = line.Moved.UTC()
	}
	if line.Event[i+1:] == reasonr.MovedEvent {
		id, err := vals.Decode(a, idType(ti.Ref), line.ID)
		if err != nil {
			return kind.ImportedEvent{}, fmt.Errorf("%s: the id: %w", line.Event, err)
		}
		return kind.ImportedEvent{Type: ti.Ref, ID: id, At: line.At.UTC(), Moved: moved, Start: true}, nil
	}
	ref := -1
	for j := range ti.Methods {
		if ti.Methods[j].Kind == reasonr.MethodEvent && ti.Methods[j].Name == line.Event[i+1:] {
			ref = j
		}
	}
	if ref < 0 {
		return kind.ImportedEvent{}, fmt.Errorf("%s has no event %s", ti.Name, line.Event[i+1:])
	}
	id, err := vals.Decode(a, idType(ti.Ref), line.ID)
	if err != nil {
		return kind.ImportedEvent{}, fmt.Errorf("%s: the id: %w", line.Event, err)
	}
	if len(line.Args) == 0 {
		line.Args = json.RawMessage("{}")
	}
	args, err := vals.DecodeArgs(a, ti.Methods[ref].Params, line.Args)
	if err != nil {
		return kind.ImportedEvent{}, fmt.Errorf("%s: %w", line.Event, err)
	}
	if line.At.IsZero() {
		return kind.ImportedEvent{}, fmt.Errorf("%s: an event has its time (at)", line.Event)
	}
	return kind.ImportedEvent{Type: ti.Ref, ID: id, Event: reasonr.MethodRef(ref), Args: args.Value(), At: line.At.UTC(),
		By: line.By, Moved: moved, Reconstructed: line.Reconstructed}, nil
}

// importHistory archives the events in the order of time, numbered from 1.
func importHistory(ctx context.Context, store any, tenant port.Tenant, a *reasonr.Arena, events []kind.ImportedEvent) error {
	if len(events) == 0 {
		return nil
	}
	h, ok := store.(kind.HistoryImporter)
	if !ok {
		return errors.New("the history store (events:, else the main store) takes no imported history")
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].At.Before(events[j].At) })
	now := time.Now().UTC()
	for i := range events {
		events[i].Seq = i + 1
		if events[i].Moved.IsZero() {
			events[i].Moved = now // the time it was moved in (compiler plan 0068)
		}
	}
	return h.ImportHistory(ctx, tenant, a, events)
}
