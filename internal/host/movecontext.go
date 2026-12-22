package host

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	"github.com/reasonr-lang/reasonr-engine/internal/rows"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// MoveContext moves a bounded context to another main store (reasonrd
// context move, compiler plan 0050, C5) while the engine serves it, for
// every tenant at once — the procedure of a tenant's move (MoveTenant) by
// the context's types:
//
//  1. its entities, synchronous projections, responses by key and history
//     are copied while it works;
//  2. the units committed meanwhile are caught up, until few are left;
//  3. the store it leaves holds it: a unit that changes its records waits
//     for the running ones, then is refused as unavailable for now (the
//     API repeats it, the apps repeat it); the last units' entities, its
//     timers and counters are copied, and the store's effect stream
//     delivers its last units — their reactions in other contexts;
//  4. the store it left refuses it naming the new one: every engine
//     process sends its units there, and runs the ACL reactions between it
//     and the contexts of the store it left in units of their own.
//
// The store it left keeps its rows until reasonrd context move
// --drop-old; engine.yaml then names the new store (contexts.<C>.main).
func (e *Engine) MoveContext(ctx context.Context, cx, to string, say func(format string, args ...any)) error {
	r := e.contexts
	if r == nil {
		return errors.New("no stores of bounded contexts: name the store in context_stores (or contexts.<C>.main) and roll the engine first")
	}
	from := r.Place(cx)
	src, dst := r.byName[from], r.byName[to]
	switch {
	case dst == nil:
		return fmt.Errorf("%q is not a store of bounded contexts: name it in context_stores and roll the engine first", to)
	case from == to:
		return fmt.Errorf("bounded context %s is in %s already", cx, to)
	}
	if !e.hasContext(cx) {
		return fmt.Errorf("the model has no bounded context %s", cx)
	}
	if to != r.defName {
		if err := ownStoreContext(e.Programs, cx); err != nil {
			return err
		}
	}
	sp, ok1 := rows.As[port.TenantPlacement](src)
	dp, ok2 := rows.As[port.TenantPlacement](dst)
	if !ok1 || !ok2 {
		return errors.New("the stores move no bounded contexts (PostgreSQL's and memory's do)")
	}
	coord := e.coordinatorOf(src)
	if coord == nil {
		return errors.New("no coordinator of the store the context leaves")
	}
	fence := port.ContextFence(cx)
	var movers []*mover
	for _, tenant := range e.Programs.Tenants() {
		sc, err := e.Programs.Schema(tenant)
		if err != nil {
			return err
		}
		m := &mover{e: e, tenant: tenant, sc: sc, vals: codecs.JSONOf(sc, codecs.Options{}), src: src, dst: dst, srcCoord: coord, say: say, cx: cx}
		if has, err := m.hasEntities(ctx, dst); err != nil {
			return err
		} else if has {
			// Left by a copy that stopped, or by its stay before.
			cd, ok := rows.As[port.ContextDrop](dst)
			if !ok {
				return fmt.Errorf("%s keeps rows of %s for tenant %s and drops no contexts", to, cx, tenant)
			}
			if err := cd.DropContext(ctx, tenant, cx); err != nil {
				return err
			}
			say("%s, tenant %s: the rows an earlier copy left in %s dropped", cx, tenant, to)
		}
		movers = append(movers, m)
	}
	if err := dp.Unfence(ctx, fence); err != nil { // a fence left from its stay before
		return err
	}

	// 1. The copy while it works.
	p0, err := sp.LastPosition(ctx)
	if err != nil {
		return err
	}
	entities, rowsN := 0, 0
	for _, m := range movers {
		n, err := m.entities(ctx)
		if err != nil {
			return fmt.Errorf("tenant %s: the entities: %w", m.tenant, err)
		}
		entities += n
		if n, err = m.projections(ctx); err != nil {
			return fmt.Errorf("tenant %s: the projections: %w", m.tenant, err)
		}
		rowsN += n
		if err := m.responses(ctx); err != nil {
			return fmt.Errorf("tenant %s: the responses by key: %w", m.tenant, err)
		}
		if err := m.history(ctx, 0, p0); err != nil {
			return fmt.Errorf("tenant %s: the history: %w", m.tenant, err)
		}
	}
	say("%s: %d entities, %d projection rows and the history up to %d copied from %s to %s", cx, entities, rowsN, p0, from, to)

	// 2. The units committed meanwhile, until a round finds few.
	catchUp := func(after, upto port.Position) (int, int, error) {
		changed, written := 0, 0
		for _, m := range movers {
			n, err := m.catchUp(ctx, after, upto)
			if err != nil {
				return 0, 0, fmt.Errorf("tenant %s: %w", m.tenant, err)
			}
			changed += n
			if n, err = m.projections(ctx); err != nil {
				return 0, 0, fmt.Errorf("tenant %s: the projections: %w", m.tenant, err)
			}
			written += n
			if err := m.responses(ctx); err != nil {
				return 0, 0, fmt.Errorf("tenant %s: the responses by key: %w", m.tenant, err)
			}
		}
		return changed, written, nil
	}
	last := -1
	for round := 0; round < 10; round++ {
		start := time.Now()
		p1, err := sp.LastPosition(ctx)
		if err != nil {
			return err
		}
		changed, written, err := catchUp(p0, p1)
		if err != nil {
			return err
		}
		// The effect stream's consumers caught up too: held, they deliver
		// only the last units.
		if len(movers) > 0 {
			if err := movers[0].delivered(ctx, p1); err != nil {
				return err
			}
		}
		say("%s: %d entities and %d projection rows caught up to %d, delivered, in %s", cx, changed, written, p1, time.Since(start).Round(time.Millisecond))
		p0 = p1
		if time.Since(start) < 500*time.Millisecond || last >= 0 && changed*10 >= last*9 {
			break
		}
		last = changed
	}

	// 3. Held: the last units.
	held := time.Now()
	if err := sp.Fence(ctx, fence, ""); err != nil {
		return err
	}
	release := func(err error) error {
		if uerr := sp.Unfence(context.WithoutCancel(ctx), fence); uerr != nil {
			return errors.Join(err, uerr)
		}
		return fmt.Errorf("%w (bounded context %s stays in %s)", err, cx, from)
	}
	pf, err := sp.LastPosition(ctx)
	if err != nil {
		return release(err)
	}
	changed, written, err := catchUp(p0, pf)
	if err != nil {
		return release(err)
	}
	for _, m := range movers {
		if err := m.timers(ctx); err != nil {
			return release(fmt.Errorf("tenant %s: the timers: %w", m.tenant, err))
		}
	}
	say("%s: held, %d entities and %d projection rows caught up to %d, the timers and counters copied in %s", cx, changed, written, pf, time.Since(held).Round(time.Millisecond))
	if len(movers) > 0 {
		if err := movers[0].delivered(ctx, pf); err != nil {
			return release(err)
		}
	}

	// 4. The switch.
	if err := sp.Fence(ctx, fence, to); err != nil {
		return release(err)
	}
	r.moved(from, cx, to)
	say("%s: moved to %s; its units were held %s", cx, to, time.Since(held).Round(time.Millisecond))
	return nil
}

// DropMovedContext drops a bounded context's rows from a main store it left
// (reasonrd context move --drop-old), every tenant's: its fence stays,
// refusing it there.
func (e *Engine) DropMovedContext(ctx context.Context, cx, from string) error {
	r := e.contexts
	if r == nil || r.byName[from] == nil {
		return fmt.Errorf("%q is not a store of bounded contexts", from)
	}
	if r.Place(cx) == from {
		return fmt.Errorf("bounded context %s is in %s: it left no store to drop", cx, from)
	}
	st := r.byName[from]
	tp, ok1 := rows.As[port.TenantPlacement](st)
	cd, ok2 := rows.As[port.ContextDrop](st)
	if !ok1 || !ok2 {
		return errors.New("the store drops no bounded contexts")
	}
	fences, err := tp.Fenced(ctx)
	if err != nil {
		return err
	}
	if to, ok := fences[port.ContextFence(cx)]; !ok || to == "" {
		return fmt.Errorf("%s does not refuse bounded context %s: it did not move from there", from, cx)
	}
	for _, tenant := range e.Programs.Tenants() {
		if err := cd.DropContext(ctx, tenant, cx); err != nil {
			return fmt.Errorf("tenant %s: %w", tenant, err)
		}
	}
	return nil
}

// hasContext reports whether a tenant's model has types of bounded context cx.
func (e *Engine) hasContext(cx string) bool {
	for _, t := range e.Programs.Tenants() {
		sc, err := e.Programs.Schema(t)
		if err != nil {
			continue
		}
		for i := range sc.Types {
			if strings.HasPrefix(sc.Types[i].Name, cx+".") {
				return true
			}
		}
	}
	return false
}

// ContextPlace is the name of a bounded context's main store now: where it
// moved to, else contexts.<C>.main; "" — the default store's, without
// stores of contexts.
func (e *Engine) ContextPlace(cx string) string { return e.placeOf(cx) }
