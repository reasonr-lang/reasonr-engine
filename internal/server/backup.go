package server

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The logical backups (compiler plan 0042, P8; RFC §32): reasonrd export
// writes a tenant's state in the canonical format, NDJSON — a header, the
// entities, the files they refer to, the history, the timers, the
// sequence counters —
// and reasonrd import loads
// it into an empty tenant of any store and engine kind; reasonrd verify
// checks a store's state against the model. The values are the model's
// canonical JSON, sensitive ones in the clear: a backup is kept encrypted,
// and a restore replays the forget journal (reasonrd sensitive replay)
// before any traffic comes in.

// exportFormat is the canonical format's name and version.
const exportFormat = "reasonr-export/1"

type exportHeader struct {
	Format string    `json:"format"`
	Tenant string    `json:"tenant"`
	Schema string    `json:"schema"` // the model's schema hash
	At     time.Time `json:"at"`
}

type exportEntity struct {
	Entity  string          `json:"entity"`
	ID      json.RawMessage `json:"id"`
	Version uint64          `json:"version"`
	State   json.RawMessage `json:"state"`
}

type exportTimer struct {
	Timer    json.RawMessage `json:"timer"`
	At       time.Time       `json:"at"`
	Offset   time.Duration   `json:"offset,omitempty"`
	Entity   string          `json:"entity"`
	EntityID json.RawMessage `json:"entityId"`
	Command  string          `json:"command"`
	Args     json.RawMessage `json:"args"`
	Subjects []exportSubject `json:"subjects,omitempty"`
}

type exportSubject struct {
	Arg  int             `json:"arg"`
	Type string          `json:"type"`
	ID   json.RawMessage `json:"id"`
}

type exportSequence struct {
	Sequence string `json:"sequence"`
	Value    int64  `json:"value"`
}

// backupFlags are the flags of export, import and verify.
type backupFlags struct {
	config, model, tenant, file string
}

func parseBackup(name string, args []string, stderr io.Writer, file string) (*backupFlags, bool) {
	fs := flag.NewFlagSet("reasonrd "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	f := &backupFlags{}
	fs.StringVar(&f.config, "config", "engine.yaml", "the engine configuration")
	fs.StringVar(&f.model, "model", "", "the model module directory")
	fs.StringVar(&f.tenant, "tenant", string(port.DefaultTenant), "the tenant")
	if file != "" {
		fs.StringVar(&f.file, file, "", "the file of the export (- — the standard stream)")
	}
	if err := fs.Parse(args); err != nil {
		return nil, false
	}
	if f.model == "" && fs.NArg() > 0 {
		f.model = fs.Arg(0)
	}
	if f.model == "" {
		fmt.Fprintf(stderr, "reasonrd %s: set --model <module directory>\n", name)
		return nil, false
	}
	return f, true
}

// schemaPrint is the fingerprint of what an export holds: the stored
// types and their fields with their types. An export loads into a model
// with the same one.
func schemaPrint(sc *reasonr.Schema) string {
	h := sha256.New()
	for i := range sc.Types {
		ti := &sc.Types[i]
		if !kind.StoredType(ti) {
			continue
		}
		fmt.Fprintf(h, "%s\n", ti.Name)
		for _, f := range ti.Fields {
			fmt.Fprintf(h, "  %s %s\n", f.Name, sc.TypeText(f.Type))
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func codecOf(sc *reasonr.Schema) *codecs.Values { return codecs.JSONOf(sc, codecs.Options{}) }

func idType(t reasonr.TypeRef) reasonr.Type { return reasonr.Type{Kind: reasonr.KindID, Ref: t} }

// exportCommand is reasonrd export --config engine.yaml --tenant t --out file model.
func exportCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	f, ok := parseBackup("export", args, stderr, "out")
	if !ok {
		return 2
	}
	t, code := openTool(ctx, "export", f.config, f.model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	w := stdout
	if f.file != "" && f.file != "-" {
		out, err := os.Create(f.file)
		if err != nil {
			fmt.Fprintf(stderr, "reasonrd export: %v\n", err)
			return 2
		}
		defer out.Close()
		w = out
	}
	n, missing, err := export(ctx, t, port.Tenant(f.tenant), w)
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd export: %v\n", err)
		return 1
	}
	for _, id := range missing {
		fmt.Fprintf(stderr, "reasonrd export: the file %s an entity refers to is not in the store\n", id)
	}
	fmt.Fprintf(stderr, "reasonrd export: tenant %s: %d entities, %d files, %d events, %d timers, %d counters\n", f.tenant, n[0], n[3], n[4], n[1], n[2])
	return 0
}

// export writes the tenant; n is the entities, the timers, the counters,
// the files and the events; missing — the files the entities refer to the
// store has not.
func export(ctx context.Context, t *tool, tenant port.Tenant, w io.Writer) (n [5]int, missing []string, err error) {
	sc, err := t.Programs.Schema(tenant)
	if err != nil {
		return n, nil, err
	}
	reader, ok := t.Engine.Store.(kind.Reader)
	if !ok {
		return n, nil, errors.New("the main store reads no entities")
	}
	files := map[string]fileValue{}
	bw := bufio.NewWriter(w)
	enc := json.NewEncoder(bw)
	vals := codecOf(sc)
	if err := enc.Encode(exportHeader{Format: exportFormat, Tenant: string(tenant), Schema: schemaPrint(sc), At: time.Now().UTC()}); err != nil {
		return n, nil, err
	}
	err = t.Engine.Host().ExportEntities(ctx, reader, sc, tenant, func(a *reasonr.Arena, rows []kind.EntityState) error {
		for _, r := range rows {
			ti := sc.Type(r.Type)
			id, err := vals.Append(nil, a, idType(r.Type), r.ID)
			if err != nil {
				return fmt.Errorf("%s: the id: %w", ti.Name, err)
			}
			state, err := vals.AppendFields(nil, a, ti.Fields, r.State)
			if err != nil {
				return fmt.Errorf("%s %s: %w", ti.Name, id, err)
			}
			if err := fieldFiles(sc, ti.Fields, state, files); err != nil {
				return fmt.Errorf("%s %s: %w", ti.Name, id, err)
			}
			if err := enc.Encode(exportEntity{Entity: ti.Name, ID: id, Version: r.Version, State: state}); err != nil {
				return err
			}
			n[0]++
		}
		return nil
	})
	if err != nil {
		return n, nil, err
	}
	if n[3], missing, err = exportFiles(ctx, t.Engine.Files, tenant, files, enc); err != nil {
		return n, missing, err
	}
	if n[4], err = exportHistory(ctx, t.Engine.History, tenant, enc); err != nil {
		return n, missing, fmt.Errorf("the history: %w", err)
	}
	if tr, ok := t.Engine.Store.(kind.StateTransfer); ok {
		a := reasonr.NewArena()
		st, err := tr.ExportState(ctx, tenant, a)
		if err != nil {
			return n, missing, fmt.Errorf("the timers: %w", err)
		}
		for _, tm := range st.Timers {
			line, err := timerLine(sc, vals, a, tm)
			if err != nil {
				return n, missing, err
			}
			if err := enc.Encode(line); err != nil {
				return n, missing, err
			}
			n[1]++
		}
		refs := make([]reasonr.TypeRef, 0, len(st.Sequences))
		for r := range st.Sequences {
			refs = append(refs, r)
		}
		sort.Slice(refs, func(i, j int) bool { return refs[i] < refs[j] })
		for _, r := range refs {
			if err := enc.Encode(exportSequence{Sequence: sc.Type(r).Name, Value: st.Sequences[r]}); err != nil {
				return n, missing, err
			}
			n[2]++
		}
	}
	return n, missing, bw.Flush()
}

func timerLine(sc *reasonr.Schema, vals *codecs.Values, a *reasonr.Arena, tm kind.TimerState) (exportTimer, error) {
	ti := sc.Type(tm.Entity)
	mi := &ti.Methods[tm.Command]
	id, err := vals.Append(nil, a, reasonr.Type{Kind: reasonr.KindTimerID}, tm.ID)
	if err != nil {
		return exportTimer{}, fmt.Errorf("a timer: %w", err)
	}
	eid, err := vals.Append(nil, a, idType(tm.Entity), tm.EntityID)
	if err != nil {
		return exportTimer{}, err
	}
	args, err := vals.AppendArgs(nil, a, mi.Params, tm.Args)
	if err != nil {
		return exportTimer{}, fmt.Errorf("a timer of %s.%s: %w", ti.Name, mi.Name, err)
	}
	line := exportTimer{Timer: id, At: tm.At, Offset: tm.Offset, Entity: ti.Name, EntityID: eid, Command: mi.Name, Args: args}
	for _, s := range tm.Subjects {
		sid, err := vals.Append(nil, a, idType(s.Subject.Type), s.Subject.ID)
		if err != nil {
			return exportTimer{}, err
		}
		line.Subjects = append(line.Subjects, exportSubject{Arg: s.Arg, Type: sc.Type(s.Subject.Type).Name, ID: sid})
	}
	return line, nil
}

// importCommand is reasonrd import --config engine.yaml --tenant t --in file model:
// an export loaded into an empty tenant.
func importCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	f, ok := parseBackup("import", args, stderr, "in")
	if !ok {
		return 2
	}
	var r io.Reader = os.Stdin
	if f.file != "" && f.file != "-" {
		in, err := os.Open(f.file)
		if err != nil {
			fmt.Fprintf(stderr, "reasonrd import: %v\n", err)
			return 2
		}
		defer in.Close()
		r = in
	}
	t, code := openTool(ctx, "import", f.config, f.model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	n, err := importTenant(ctx, t, port.Tenant(f.tenant), r)
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd import: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "reasonrd import: tenant %s: %d entities, %d files, %d events, %d timers, %d counters\n", f.tenant, n[0], n[3], n[4], n[1], n[2])
	return 0
}

func importTenant(ctx context.Context, t *tool, tenant port.Tenant, r io.Reader) ([5]int, error) {
	var n [5]int
	var history []kind.ImportedEvent
	sc, err := t.Programs.Schema(tenant)
	if err != nil {
		return n, err
	}
	sink, ok := t.Engine.Store.(kind.EntitySink)
	if !ok {
		return n, errors.New("the main store writes no entities")
	}
	tr, _ := t.Engine.Store.(kind.StateTransfer)
	vals := codecOf(sc)
	byName := map[string]*reasonr.TypeInfo{}
	for i := range sc.Types {
		byName[sc.Types[i].Name] = &sc.Types[i]
	}
	sc2 := bufio.NewScanner(r)
	sc2.Buffer(make([]byte, 0, 1<<20), 64<<20)
	a := reasonr.NewArena()
	ta := reasonr.NewArena() // the timers', kept to the end: a is the batch's
	var batch []kind.EntityState
	var st kind.EngineState
	st.Sequences = map[reasonr.TypeRef]int64{}
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := sink.PutEntities(ctx, tenant, a, batch)
		batch, a = nil, reasonr.NewArena()
		return err
	}
	first := true
	var exported time.Time           // the export's time: a start entry's
	var entities []importedEntity    // the records, for their start entries
	withHistory := map[string]bool{} // the records whose events came, Type\x00id
	for line := 1; sc2.Scan(); line++ {
		raw := sc2.Bytes()
		if first {
			first = false
			var h exportHeader
			if err := json.Unmarshal(raw, &h); err != nil || h.Format != exportFormat {
				return n, fmt.Errorf("line 1: not a %s export", exportFormat)
			}
			if h.Schema != schemaPrint(sc) {
				return n, fmt.Errorf("the export's schema %s is not the model's %s: import with the model it was made with, then migrate", h.Schema, schemaPrint(sc))
			}
			exported = h.At
			continue
		}
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw, &probe); err != nil {
			return n, fmt.Errorf("line %d: %w", line, err)
		}
		switch {
		case probe["event"] != nil:
			ev, err := historyLine(vals, byName, ta, raw)
			if err != nil {
				return n, fmt.Errorf("line %d: %w", line, err)
			}
			history = append(history, ev)
			withHistory[sc.Type(ev.Type).Name+"\x00"+string(probe["id"])] = true
			n[4]++
		case probe["file"] != nil:
			if err := importFile(ctx, t.Engine.Files, tenant, raw); err != nil {
				return n, fmt.Errorf("line %d: %w", line, err)
			}
			n[3]++
		case probe["timer"] != nil: // a timer names its entity too: first
			var tm exportTimer
			_ = json.Unmarshal(raw, &tm)
			ts, err := timerState(sc, vals, byName, ta, tm)
			if err != nil {
				return n, fmt.Errorf("line %d: %w", line, err)
			}
			st.Timers = append(st.Timers, ts)
			n[1]++
		case probe["entity"] != nil:
			var e exportEntity
			_ = json.Unmarshal(raw, &e)
			ti := byName[e.Entity]
			if ti == nil {
				return n, fmt.Errorf("line %d: the model has no %s", line, e.Entity)
			}
			id, err := vals.Decode(a, idType(ti.Ref), e.ID)
			if err != nil {
				return n, fmt.Errorf("line %d: %w", line, err)
			}
			state, err := vals.DecodeFields(a, ti.Ref, ti.Fields, e.State)
			if err != nil {
				return n, fmt.Errorf("line %d: %w", line, err)
			}
			batch = append(batch, kind.EntityState{Type: ti.Ref, ID: id, State: state, Version: e.Version})
			entities = append(entities, importedEntity{ti, e.ID})
			n[0]++
			if len(batch) >= 500 {
				if err := flush(); err != nil {
					return n, err
				}
			}
		case probe["sequence"] != nil:
			var s exportSequence
			_ = json.Unmarshal(raw, &s)
			if ti := byName[s.Sequence]; ti != nil {
				st.Sequences[ti.Ref] = s.Value
				n[2]++
			}
		}
	}
	if err := sc2.Err(); err != nil {
		return n, err
	}
	if err := flush(); err != nil {
		return n, err
	}
	// A record that came without its history gets the start entry: its
	// history before is the source system's (compiler plan 0068).
	if _, ok := t.Engine.History.(kind.HistoryImporter); ok {
		at := cmp.Or(exported, time.Now().UTC())
		for _, e := range entities {
			if withHistory[e.ti.Name+"\x00"+string(e.id)] {
				continue
			}
			id, err := vals.Decode(ta, idType(e.ti.Ref), e.id)
			if err != nil {
				return n, err
			}
			history = append(history, kind.ImportedEvent{Type: e.ti.Ref, ID: id, At: at, Start: true})
		}
	}
	if err := importHistory(ctx, t.Engine.History, tenant, ta, history); err != nil {
		return n, fmt.Errorf("the history: %w", err)
	}
	if len(st.Timers) > 0 || len(st.Sequences) > 0 {
		if tr == nil {
			return n, errors.New("the main store takes no timers or counters")
		}
		if err := t.Engine.Host().ImportState(ctx, t.Engine.Store, tenant, ta, st, time.Now().UTC()); err != nil {
			return n, err
		}
	}
	return n, nil
}

// importedEntity is a record an import loads: its type and its id as the
// export writes it.
type importedEntity struct {
	ti *reasonr.TypeInfo
	id json.RawMessage
}

func timerState(sc *reasonr.Schema, vals *codecs.Values, byName map[string]*reasonr.TypeInfo, a *reasonr.Arena, tm exportTimer) (kind.TimerState, error) {
	ti := byName[tm.Entity]
	if ti == nil {
		return kind.TimerState{}, fmt.Errorf("the model has no %s", tm.Entity)
	}
	cmd := -1
	for i := range ti.Methods {
		if ti.Methods[i].Name == tm.Command {
			cmd = i
		}
	}
	if cmd < 0 {
		return kind.TimerState{}, fmt.Errorf("%s has no %s", tm.Entity, tm.Command)
	}
	id, err := vals.Decode(a, reasonr.Type{Kind: reasonr.KindTimerID}, tm.Timer)
	if err != nil {
		return kind.TimerState{}, fmt.Errorf("the timer's id: %w", err)
	}
	eid, err := vals.Decode(a, idType(ti.Ref), tm.EntityID)
	if err != nil {
		return kind.TimerState{}, fmt.Errorf("the timer's entity: %w", err)
	}
	args, err := vals.DecodeArgs(a, ti.Methods[cmd].Params, tm.Args)
	if err != nil {
		return kind.TimerState{}, fmt.Errorf("the timer's arguments: %w", err)
	}
	out := kind.TimerState{ID: id, At: tm.At, Offset: tm.Offset, Entity: ti.Ref, EntityID: eid, Command: reasonr.MethodRef(cmd), Args: args}
	for _, s := range tm.Subjects {
		st := byName[s.Type]
		if st == nil {
			continue
		}
		sid, err := vals.Decode(a, idType(st.Ref), s.ID)
		if err != nil {
			return kind.TimerState{}, err
		}
		out.Subjects = append(out.Subjects, reasonr.ArgSubject{Arg: s.Arg, Subject: reasonr.Subject{Type: st.Ref, ID: sid}})
	}
	return out, nil
}

// verifyCommand is reasonrd verify --config engine.yaml --tenant t model: every
// entity of the store loads and reads as the model's type, and no unique
// index of the model has two entities with one key (the drill's check of
// a restored store).
func verifyCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	f, ok := parseBackup("verify", args, stderr, "")
	if !ok {
		return 2
	}
	t, code := openTool(ctx, "verify", f.config, f.model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	n, problems, err := verify(ctx, t, port.Tenant(f.tenant))
	if err != nil {
		fmt.Fprintf(stderr, "reasonrd verify: %v\n", err)
		return 2
	}
	for _, p := range problems {
		fmt.Fprintln(stdout, p)
	}
	fmt.Fprintf(stdout, "reasonrd verify: tenant %s: %d entities, %d problems\n", f.tenant, n, len(problems))
	if len(problems) > 0 {
		return 1
	}
	return 0
}

func verify(ctx context.Context, t *tool, tenant port.Tenant) (int, []string, error) {
	sc, err := t.Programs.Schema(tenant)
	if err != nil {
		return 0, nil, err
	}
	reader, ok := t.Engine.Store.(kind.Reader)
	if !ok {
		return 0, nil, errors.New("the main store reads no entities")
	}
	vals := codecOf(sc)
	var problems []string
	n := 0
	seen := map[string]string{} // a unique index's key → the entity that has it
	err = t.Engine.Host().ExportEntities(ctx, reader, sc, tenant, func(a *reasonr.Arena, rows []kind.EntityState) error {
		for _, r := range rows {
			n++
			ti := sc.Type(r.Type)
			id, _ := vals.Append(nil, a, idType(r.Type), r.ID)
			state, err := vals.AppendFields(nil, a, ti.Fields, r.State)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s %s: does not read as the model's type: %v", ti.Name, id, err))
				continue
			}
			refs := map[string]fileValue{}
			if err := fieldFiles(sc, ti.Fields, state, refs); err != nil {
				problems = append(problems, fmt.Sprintf("%s %s: %v", ti.Name, id, err))
			}
			for _, fid := range sortedFileIDs(refs) {
				if t.Engine.Files == nil {
					problems = append(problems, fmt.Sprintf("%s %s: refers to the file %s, the engine has no file store", ti.Name, id, fid))
					continue
				}
				if _, err := t.Engine.Files.Stat(ctx, tenant, fid); errors.Is(err, kind.ErrNoFile) {
					problems = append(problems, fmt.Sprintf("%s %s: the file %s is not in the store", ti.Name, id, fid))
				} else if err != nil && !errors.Is(err, kind.ErrTestFile) {
					return err
				}
			}
			fields := a.Fields(r.State)
			for _, ix := range ti.Indexes {
				if !ix.Unique {
					continue
				}
				var key []string
				whole := true
				for _, k := range ix.Keys {
					if len(k.Field) != 1 || int(k.Field[0]) >= len(fields) || int(k.Field[0]) >= len(ti.Fields) {
						whole = false
						break
					}
					b, err := vals.Append(nil, a, ti.Fields[k.Field[0]].Type, fields[k.Field[0]])
					if err != nil || string(b) == "null" { // a key with none is unique to no one
						whole = false
						break
					}
					key = append(key, string(b))
				}
				if !whole {
					continue
				}
				k := ti.Name + "." + ix.Name + "=" + strings.Join(key, ",")
				if other, ok := seen[k]; ok {
					problems = append(problems, fmt.Sprintf("%s: the unique index %s has %s and %s with one key %s", ti.Name, ix.Name, other, id, strings.Join(key, ",")))
				} else {
					seen[k] = string(id)
				}
			}
		}
		return nil
	})
	return n, problems, err
}
