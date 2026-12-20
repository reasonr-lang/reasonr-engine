package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	reasonr "github.com/tycheg/reasonr-compiler"
	"github.com/tycheg/reasonr-engine/internal/codecs"
	"github.com/tycheg/reasonr-engine/internal/dispatch"
	"github.com/tycheg/reasonr-engine/internal/rows"
	"github.com/tycheg/reasonr-engine/internal/transfer"
	"github.com/tycheg/reasonr-engine/kind"
	"github.com/tycheg/reasonr-engine/port"
)

// moveWorkers are the parts of a catch-up read and written at once.
const moveWorkers = 8

// MoveWait is how long a move waits for the effect stream of the store a
// tenant leaves to deliver the tenant's last units before it gives up.
var MoveWait = time.Minute

// MoveTenant moves a tenant to another main store (reasonrd tenant move,
// compiler plan 0047, A8) while the engine serves it:
//
//  1. its keys, then its entities, its synchronous projections, its
//     responses by key and its history are copied while it works;
//  2. the units committed meanwhile are caught up (their entities copied
//     again), until few are left;
//  3. the store it leaves holds it: its commits wait for the running ones,
//     then are refused as unavailable for now (the API repeats them, the
//     apps repeat them); the last units' entities, the projections that
//     differ, its timers and counters and the rest of its history are
//     copied, and the store's effect stream delivers its last units;
//  4. the store it moved to numbers its units above the last one, and the
//     store it left refuses it naming the new one: every engine process
//     sends its calls there.
//
// The store it left keeps its rows until reasonrd tenant move --drop-old;
// engine.yaml then names the new store (tenants.<t>.main).
func (e *Engine) MoveTenant(ctx context.Context, tenant port.Tenant, to string, say func(format string, args ...any)) error {
	if e.router == nil {
		return errors.New("one main store: name the tenant's store in main_stores (or tenants.<t>.main) and roll the engine first")
	}
	from := e.router.Place(tenant)
	src, dst := e.router.stores[from], e.router.stores[to]
	switch {
	case dst == nil:
		return fmt.Errorf("%q is not a main store: name it in main_stores and roll the engine first", to)
	case from == to:
		return fmt.Errorf("tenant %s is in %s already", tenant, to)
	}
	sp, ok1 := rows.As[port.TenantPlacement](src)
	dp, ok2 := rows.As[port.TenantPlacement](dst)
	sk, ok3 := rows.As[port.KeyTransfer](src)
	dk, ok4 := rows.As[port.KeyTransfer](dst)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("the main stores move no tenants (PostgreSQL's and memory's do)")
	}
	sc, err := e.Programs.Schema(tenant)
	if err != nil {
		return err
	}
	m := &mover{e: e, tenant: tenant, sc: sc, vals: codecs.JSONOf(sc, codecs.Options{}), src: src, dst: dst, sk: sk, dk: dk, say: say}
	if m.srcCoord = e.coordinatorOf(src); m.srcCoord == nil {
		return errors.New("no coordinator of the store the tenant leaves")
	}
	if has, err := m.hasEntities(ctx, dst); err != nil {
		return err
	} else if has {
		// Left by a copy that stopped, or by its stay before: the store
		// does not serve it.
		if err := dp.DropMoved(ctx, tenant); err != nil {
			return err
		}
		say("tenant %s: the rows an earlier copy left in %s dropped", tenant, to)
	}
	if err := dp.Unfence(ctx, tenant); err != nil { // a fence left from its stay before
		return err
	}

	// 1. The copy while it works.
	p0, err := sp.LastPosition(ctx)
	if err != nil {
		return err
	}
	if err := m.keys(ctx); err != nil {
		return fmt.Errorf("the keys: %w", err)
	}
	n, err := m.entities(ctx)
	if err != nil {
		return fmt.Errorf("the entities: %w", err)
	}
	say("tenant %s: %d entities copied from %s to %s", tenant, n, from, to)
	if n, err = m.projections(ctx); err != nil {
		return fmt.Errorf("the projections: %w", err)
	}
	if err := m.responses(ctx); err != nil {
		return fmt.Errorf("the responses by key: %w", err)
	}
	if err := m.history(ctx, 0, p0); err != nil {
		return fmt.Errorf("the history: %w", err)
	}
	say("tenant %s: %d projection rows and the history up to %d copied", tenant, n, p0)

	// 2. The units committed meanwhile, until a round finds few: the
	// tenant is held for the last one's.
	last := -1
	for round := 0; round < 10; round++ {
		start := time.Now()
		p1, err := sp.LastPosition(ctx)
		if err != nil {
			return err
		}
		changed, err := m.catchUp(ctx, p0, p1)
		if err != nil {
			return err
		}
		// The effect stream's consumers caught up too: held, they deliver
		// only the last units.
		if err := m.delivered(ctx, p1); err != nil {
			return err
		}
		rows, err := m.projections(ctx)
		if err != nil {
			return fmt.Errorf("the projections: %w", err)
		}
		if err := m.responses(ctx); err != nil {
			return fmt.Errorf("the responses by key: %w", err)
		}
		say("tenant %s: %d entities and %d projection rows caught up to %d in %s", tenant, changed, rows, p1, time.Since(start).Round(time.Millisecond))
		p0 = p1
		// Few left, or no fewer than the round before: the load's pace.
		if time.Since(start) < 500*time.Millisecond || last >= 0 && changed*10 >= last*9 {
			break
		}
		last = changed
	}

	// 3. Held: the last units.
	held := time.Now()
	if err := sp.Fence(ctx, tenant, ""); err != nil {
		return err
	}
	release := func(err error) error {
		if uerr := sp.Unfence(context.WithoutCancel(ctx), tenant); uerr != nil {
			return errors.Join(err, uerr)
		}
		return fmt.Errorf("%w (tenant %s stays in %s)", err, tenant, from)
	}
	pf, err := sp.LastPosition(ctx)
	if err != nil {
		return release(err)
	}
	step := time.Now()
	took := func(what string) {
		say("tenant %s: held, %s in %s", tenant, what, time.Since(step).Round(time.Millisecond))
		step = time.Now()
	}
	n, err = m.catchUp(ctx, p0, pf)
	if err != nil {
		return release(err)
	}
	took(fmt.Sprintf("%d entities caught up to %d", n, pf))
	if n, err = m.projections(ctx); err != nil {
		return release(fmt.Errorf("the projections: %w", err))
	}
	took(fmt.Sprintf("%d projection rows made equal", n))
	if err := m.responses(ctx); err != nil {
		return release(fmt.Errorf("the responses by key: %w", err))
	}
	if err := m.timers(ctx); err != nil {
		return release(fmt.Errorf("the timers: %w", err))
	}
	took("the responses, timers and counters copied")
	if err := m.delivered(ctx, pf); err != nil {
		return release(err)
	}
	took("its last units delivered")

	// 4. The switch.
	if err := dp.RaisePositions(ctx, pf); err != nil {
		return release(err)
	}
	if err := sp.Fence(ctx, tenant, to); err != nil {
		return release(err)
	}
	e.router.moved(from, tenant, to)
	say("tenant %s: moved to %s; its commits were held %s", tenant, to, time.Since(held).Round(time.Millisecond))
	return nil
}

// DropMoved drops a tenant's rows from a main store it left (reasonrd
// tenant move --drop-old): its fence stays, refusing it there.
func (e *Engine) DropMoved(ctx context.Context, tenant port.Tenant, from string) error {
	if e.router == nil || e.router.stores[from] == nil {
		return fmt.Errorf("%q is not a main store", from)
	}
	st := e.router.stores[from]
	if e.router.Place(tenant) == from {
		return fmt.Errorf("tenant %s is in %s: it left no store to drop", tenant, from)
	}
	tp, ok := rows.As[port.TenantPlacement](st)
	if !ok {
		return errors.New("the main store moves no tenants")
	}
	fences, err := tp.Fenced(ctx)
	if err != nil {
		return err
	}
	if to, ok := fences[tenant]; !ok || to == "" {
		return fmt.Errorf("%s does not refuse tenant %s: it did not move from there", from, tenant)
	}
	return tp.DropMoved(ctx, tenant)
}

// mover copies a tenant between two main stores.
type mover struct {
	e        *Engine
	tenant   port.Tenant
	sc       *reasonr.Schema
	vals     *codecs.Values
	src, dst kind.UnitStore
	sk, dk   port.KeyTransfer
	srcCoord port.Coordinator
	seq      int       // the history's last number in the store moved to
	keysTill time.Time // the responses copied expire up to it
	say      func(format string, args ...any)
	// cx is the bounded context moved (reasonrd context move, compiler plan
	// 0050, C5): only its types are copied; "" — the tenant's every type.
	cx string
}

// ours reports whether a type is the mover's: its context's, or any.
func (m *mover) ours(t reasonr.TypeRef) bool {
	if m.cx == "" {
		return true
	}
	ti := m.sc.Type(t)
	return ti != nil && strings.HasPrefix(ti.Name, m.cx+".")
}

// keys copies the tenant key and every subject key as wrapped: what the
// effect stream's stores sealed opens with the new store's keys.
func (m *mover) keys(ctx context.Context) error {
	if m.cx != "" {
		return nil // a context with a store of its own has no sensitive data (plan 0050)
	}
	ks, ok := rows.As[port.KeyStore](m.src)
	if !ok {
		return errors.New("the store keeps no keys")
	}
	tk, err := ks.TenantKey(ctx, m.tenant)
	if err != nil {
		return err
	}
	subjects, err := m.sk.AllSubjectKeys(ctx, m.tenant)
	if err != nil {
		return err
	}
	return m.dk.PutKeys(ctx, m.tenant, tk, subjects)
}

// stored are the types kept as rows: entities and actors.
func (m *mover) stored() []*reasonr.TypeInfo {
	var out []*reasonr.TypeInfo
	for i := range m.sc.Types {
		if transfer.Stored(&m.sc.Types[i]) && m.ours(m.sc.Types[i].Ref) {
			out = append(out, &m.sc.Types[i])
		}
	}
	return out
}

// synchronous are the projections the main store keeps.
func (m *mover) synchronous() []*reasonr.TypeInfo {
	cfg := m.e.host.cfg
	var out []*reasonr.TypeInfo
	for i := range m.sc.Types {
		ti := &m.sc.Types[i]
		if ti.Kind != reasonr.TypeProjection || !ti.Stored() || !m.ours(ti.Ref) {
			continue // a view no table keeps, or another context's
		}
		if store, _, _ := cfg.Projection(ti.Name); store == cfg.State {
			out = append(out, ti)
		}
	}
	return out
}

func (m *mover) hasEntities(ctx context.Context, st kind.UnitStore) (bool, error) {
	for _, ti := range m.stored() {
		a := reasonr.NewArena()
		rs, err := st.Find(ctx, m.tenant, a, &reasonr.FindSpec{Type: ti.Ref, Index: reasonr.NoIndex, Limit: 1, Cursor: reasonr.None})
		if err != nil {
			return false, err
		}
		if len(a.Elems(rs.Records)) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// entities copies every entity.
func (m *mover) entities(ctx context.Context) (int, error) {
	sink, ok := m.dst.(kind.EntitySink)
	if !ok {
		return 0, errors.New("the store writes no entities")
	}
	n := 0
	err := m.e.host.ExportEntities(ctx, m.src, m.sc, m.tenant, func(a *reasonr.Arena, rs []kind.EntityState) error {
		if m.cx != "" {
			var mine []kind.EntityState
			for _, r := range rs {
				if m.ours(r.Type) {
					mine = append(mine, r)
				}
			}
			rs = mine
		}
		if len(rs) == 0 {
			return nil
		}
		n += len(rs)
		return sink.PutEntities(ctx, m.tenant, a, rs)
	})
	return n, err
}

// catchUp copies again the entities the tenant's units in (after, upto]
// changed, their keys first, and the history they added; the number of
// entities.
func (m *mover) catchUp(ctx context.Context, after, upto port.Position) (int, error) {
	srcFx, ok := m.src.(kind.EffectSource)
	if !ok {
		return 0, errors.New("the store has no outbox to catch up from")
	}
	sink, ok := m.dst.(kind.EntitySink)
	if !ok {
		return 0, errors.New("the store writes no entities")
	}
	type ref struct {
		t   reasonr.TypeRef
		key string
	}
	seen := map[ref]bool{}
	a := reasonr.NewArena()
	var ids []kind.EntityState
	for from := after; from < upto; {
		units, err := srcFx.Read(ctx, from, 500)
		if err != nil {
			return 0, err
		}
		if len(units) == 0 {
			break
		}
		for _, u := range units {
			from = u.Position
			if u.Position > upto {
				break
			}
			if u.Tenant != m.tenant {
				continue
			}
			for _, ee := range u.Entities {
				ti := m.sc.Type(ee.Type)
				if ti == nil || ti.Owner != 0 || !m.ours(ee.Type) {
					// An inner entity lives in its aggregate's document:
					// the aggregate is in the unit too.
					continue
				}
				key, err := m.vals.Append(nil, u.Arena, idType(ee.Type), ee.ID)
				if err != nil {
					return 0, err
				}
				r := ref{ee.Type, string(key)}
				if !seen[r] {
					seen[r] = true
					ids = append(ids, kind.EntityState{Type: ee.Type, ID: a.Copy(u.Arena, ee.ID)})
				}
			}
		}
	}
	if err := m.keys(ctx); err != nil {
		return 0, fmt.Errorf("the keys: %w", err)
	}
	// Read and written by parts at once, each in its own arena.
	type part struct {
		a   *reasonr.Arena
		ids []kind.EntityState
	}
	var parts []part
	for i := 0; i < len(ids); i += 200 {
		p := part{a: reasonr.NewArena()}
		for _, id := range ids[i:min(i+200, len(ids))] {
			p.ids = append(p.ids, kind.EntityState{Type: id.Type, ID: p.a.Copy(a, id.ID)})
		}
		parts = append(parts, p)
	}
	work := make(chan part)
	errs := make(chan error, moveWorkers)
	var copied atomic.Int64
	for range moveWorkers {
		go func() {
			var first error
			for p := range work {
				if first != nil {
					continue
				}
				var batch []kind.EntityState
				for _, id := range p.ids {
					st, version, exists, err := m.src.Load(ctx, m.tenant, p.a, id.Type, id.ID)
					if err != nil {
						first = err
						break
					}
					if exists {
						batch = append(batch, kind.EntityState{Type: id.Type, ID: id.ID, State: st, Version: version})
					}
				}
				if first == nil && len(batch) > 0 {
					first = sink.PutEntities(ctx, m.tenant, p.a, batch)
					copied.Add(int64(len(batch)))
				}
			}
			errs <- first
		}()
	}
	for _, p := range parts {
		work <- p
	}
	close(work)
	var errAll []error
	for range moveWorkers {
		errAll = append(errAll, <-errs)
	}
	if err := errors.Join(errAll...); err != nil {
		return 0, err
	}
	if err := m.history(ctx, after, upto); err != nil {
		return 0, fmt.Errorf("the history: %w", err)
	}
	return int(copied.Load()), nil
}

// projections makes the synchronous projections' rows of the store moved
// to those of the store left: a row missing or different written, one
// too many deleted; the number written.
func (m *mover) projections(ctx context.Context) (int, error) {
	n := 0
	for _, ti := range m.synchronous() {
		a := reasonr.NewArena()
		want, err := m.projectionRows(ctx, m.src, a, ti)
		if err != nil {
			return n, err
		}
		have, err := m.projectionRows(ctx, m.dst, a, ti)
		if err != nil {
			return n, err
		}
		var ops []reasonr.ProjectionOp
		for key, w := range want {
			if h, ok := have[key]; ok && bytes.Equal(h.enc, w.enc) {
				continue
			}
			op := reasonr.ProjectionOp{Kind: reasonr.ProjectionUpsert, Projection: ti.Ref, ID: w.id, Seq: uint32(len(ops))}
			for i, f := range a.Elems(w.state.Value()) {
				op.Set = append(op.Set, reasonr.FieldValue{Field: reasonr.FieldRef(i), Value: f})
			}
			ops = append(ops, op)
		}
		for key, h := range have {
			if _, ok := want[key]; !ok {
				ops = append(ops, reasonr.ProjectionOp{Kind: reasonr.ProjectionDelete, Projection: ti.Ref, ID: h.id, Seq: uint32(len(ops))})
			}
		}
		for len(ops) > 0 {
			part := ops[:min(len(ops), 500)]
			ops = ops[len(part):]
			u := &kind.Unit{Arena: a, Work: &reasonr.UnitOfWork{}, Projections: part, Now: time.Now().UTC(), FiredTimer: reasonr.None}
			if _, err := m.dst.Commit(ctx, m.tenant, u); err != nil {
				return n, err
			}
			n += len(part)
		}
	}
	return n, nil
}

type projectionRow struct {
	id    reasonr.Value
	state reasonr.Record
	enc   []byte
}

func (m *mover) projectionRows(ctx context.Context, st kind.UnitStore, a *reasonr.Arena, ti *reasonr.TypeInfo) (map[string]projectionRow, error) {
	rs, err := st.Find(ctx, m.tenant, a, &reasonr.FindSpec{Type: ti.Ref, Index: reasonr.NoIndex, Limit: -1, Cursor: reasonr.None})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ti.Name, err)
	}
	out := map[string]projectionRow{}
	for _, rec := range a.Elems(rs.Records) {
		// A found record is the row's fields, then its id.
		fields := a.Elems(rec)
		id := fields[len(fields)-1]
		state := a.Record(ti.Ref, fields[:len(fields)-1]...)
		key, err := m.vals.Append(nil, a, idType(ti.Ref), id)
		if err != nil {
			return nil, err
		}
		enc, err := m.vals.AppendFields(nil, a, ti.Fields, state)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ti.Name, err)
		}
		out[string(key)] = projectionRow{id: id, state: state, enc: enc}
	}
	return out, nil
}

// responses copies the responses by idempotency key: a command the apps
// repeat after the switch gets the response it had.
func (m *mover) responses(ctx context.Context) error {
	sct, ok1 := m.src.(kind.ContextTransfer)
	dct, ok2 := m.dst.(kind.ContextTransfer)
	if !ok1 || !ok2 {
		return nil
	}
	keys, err := sct.ExportKeys(ctx, m.tenant, time.Now().UTC())
	if err != nil {
		return err
	}
	// The ones kept since the last copy: a later response expires later.
	var since []kind.KeyedResponse
	till := m.keysTill
	for _, k := range keys {
		if k.Expires.After(m.keysTill) {
			since = append(since, k)
			till = maxTime(till, k.Expires)
		}
	}
	if err := dct.ImportKeys(ctx, m.tenant, since); err != nil {
		return err
	}
	m.keysTill = till
	return nil
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// timers copies the live timers and the counters, the tenant held: a timer
// copied fires in the store moved to, its copy left behind is not run.
func (m *mover) timers(ctx context.Context) error {
	str, ok1 := m.src.(kind.StateTransfer)
	dtr, ok2 := m.dst.(kind.StateTransfer)
	if !ok1 || !ok2 {
		return errors.New("the stores move no timers")
	}
	a := reasonr.NewArena()
	st, err := str.ExportState(ctx, m.tenant, a)
	if err != nil {
		return err
	}
	if m.cx != "" {
		// A context's: the store moved to keeps the others' (an earlier
		// copy's were dropped before the move).
		var timers []kind.TimerState
		for _, t := range st.Timers {
			if m.ours(t.Entity) {
				timers = append(timers, t)
			}
		}
		seqs := map[reasonr.TypeRef]int64{}
		for t, n := range st.Sequences {
			if m.ours(t) {
				seqs[t] = n
			}
		}
		st = kind.EngineState{Timers: timers, Sequences: seqs}
	} else if err := dtr.ClearTimers(ctx, m.tenant); err != nil {
		return err
	}
	return transfer.ImportState(ctx, m.dst, m.tenant, a, st, time.Now().UTC())
}

// history copies the tenant's events of units in (after, upto] — with
// after 0 the archive of an import too — into the archive of the store
// moved to, once the event store has them: the reports rebuild from it,
// the histories read it.
func (m *mover) history(ctx context.Context, after, upto port.Position) error {
	cfg := m.e.host.cfg
	if cfg.Events == "" {
		return nil // the events are not kept
	}
	sh, ok1 := m.src.(kind.HistoryImporter)
	dh, ok2 := m.dst.(kind.HistoryImporter)
	if !ok1 || !ok2 {
		return errors.New("the stores keep no history to move")
	}
	if err := m.reached(ctx, kind.EventsConsumer, upto); err != nil {
		return err
	}
	a := reasonr.NewArena()
	var events []kind.ImportedEvent
	err := sh.ExportHistory(ctx, m.tenant, func(r port.EventRecord) error {
		if r.Position > upto || r.Position <= after && (after > 0 || r.Position > 0) {
			return nil
		}
		ti := m.sc.Lookup(r.Type)
		if ti == nil || !m.ours(ti.Ref) {
			return nil
		}
		mi := ti.Method(r.Name)
		if mi == nil {
			return nil
		}
		id, err := m.vals.Decode(a, idType(ti.Ref), r.ID)
		if err != nil {
			return fmt.Errorf("%s: the id: %w", ti.Name, err)
		}
		args, err := m.vals.DecodeArgs(a, mi.Params, r.Args)
		if err != nil {
			return fmt.Errorf("%s.%s: %w", ti.Name, mi.Name, err)
		}
		m.seq++
		events = append(events, kind.ImportedEvent{Type: ti.Ref, ID: id, Event: mi.Ref, Args: args.Value(), At: r.At, Seq: m.seq})
		return nil
	})
	if err != nil || len(events) == 0 {
		return err
	}
	return dh.ImportHistory(ctx, m.tenant, a, events)
}

// reached waits until a consumer of the left store's stream has delivered
// the units up to pos.
func (m *mover) reached(ctx context.Context, consumer string, pos port.Position) error {
	deadline := time.Now().Add(MoveWait)
	for {
		at, err := m.srcCoord.Cursor(ctx, consumer)
		if err != nil {
			return err
		}
		if at >= pos {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the effect stream's %s is at %d, not at %d: is the dispatch role running?", consumer, at, pos)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// delivered waits until every consumer of the left store's stream — the
// asynchronous projections, the analytics, the event store, the bus —
// has delivered the tenant's units up to pos: the store moved to numbers
// the next above, and they apply none older than what they applied.
func (m *mover) delivered(ctx context.Context, pos port.Position) error {
	src, _ := m.src.(kind.EffectSource)
	fx, err := m.e.host.Effects(kind.EffectsConfig{State: m.src, Source: src, Catalog: m.e.Programs})
	if err != nil {
		return err
	}
	names := fx.Names
	if m.e.Bus != nil {
		names = append(names, dispatch.BusCursor)
	}
	if m.cx != "" {
		// A context's units' reactions in other contexts, and theirs in
		// it: this process's ACL consumer and those of its peers.
		names = append(names, (&dispatch.ACL{Contexts: m.e.served}).Name())
		byAt := map[string][]string{}
		for _, cx := range m.e.peers {
			at := m.e.Edge.Peers[cx].String()
			byAt[at] = append(byAt[at], cx)
		}
		for _, cs := range byAt {
			slices.Sort(cs)
			names = append(names, (&dispatch.ACL{Contexts: cs}).Name())
		}
	}
	for _, name := range names {
		if err := m.reached(ctx, name, pos); err != nil {
			return err
		}
	}
	return nil
}

func idType(t reasonr.TypeRef) reasonr.Type { return reasonr.Type{Kind: reasonr.KindID, Ref: t} }
