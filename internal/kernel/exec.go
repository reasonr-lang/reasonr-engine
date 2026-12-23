package kernel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Command runs a command and commits its unit of work (RFC §30.6): on a
// version conflict the command is repeated, a uniqueness violation becomes
// the error from IndexInfo.Error. The response by idempotency key is stored
// together with the unit of work; a repeated call with the same key gets it
// without running the command. After commit, notifications to other actors
// go to the hub, notifications to the initiator to the response. The kernel
// sets the call time. The caller releases the response (Release).
func (k *Kernel) Command(ctx context.Context, req *kind.CommandRequest) (res *kind.CommandResult, err error) {
	interp, err := k.cfg.Programs.Interpreter(req.Tenant)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	method := methodName(interp.Schema(), req.Call.Entity, req.Call.Command)
	ctx, span := k.cfg.Tracer.Start(obs.WithCall(ctx, req.Tenant, method), method, obs.SpanServer)
	defer func() {
		codes, d := resultCodes(interp.Schema(), res), time.Since(start)
		k.meter.Command(req.Tenant, method, codes, err, d)
		k.logCall(ctx, "command", req.Tenant, method, codes, err, d)
		k.slow(ctx, span, interp.Schema(), req.Tenant, req.Call.Entity, req.Call.Command, method, k.cfg.SLO.Command, d)
		endCall(ctx, span, req.Tenant, codes, err)
	}()
	if err := k.local(interp.Schema(), req.Call.Entity); err != nil {
		return nil, err
	}
	call := req.Call
	call.Caller.Tenant = string(req.Tenant)
	call.Now = k.clock.Now(req.Tenant).Add(port.Offset(ctx))
	call.Contexts = k.group(interp.Schema(), contextOf(interp.Schema(), call.Entity))
	ctx = kind.WithContext(ctx, contextOf(interp.Schema(), call.Entity))
	k.features(req.Tenant, interp.Schema(), &call.Caller, call.Arena)
	if req.Idempotency != "" {
		if res, err := k.remembered(ctx, req.Tenant, req.Idempotency, call.Now); res != nil || err != nil {
			return res, err
		}
	}
	if call.ID.Kind == reasonr.KindNone {
		// A create command: the engine issues the identifier (RFC §10.3).
		ti := interp.Schema().Type(call.Entity)
		if ti == nil || int(call.Command) >= len(ti.Methods) || !ti.Methods[call.Command].Create {
			return nil, fmt.Errorf("kernel: only a create command is called without an identifier")
		}
		if call.ID, err = k.newID(ctx, req.Tenant, interp.Schema(), call.Entity); err != nil {
			return nil, err
		}
	}
	if err := k.callerOf(ctx, interp, req.Tenant, &call.Caller, call.Arena, call.Entity, call.Command); err != nil {
		return nil, err
	}
	if ok, err := k.permitted(ctx, interp, req.Tenant, call.Caller, call.Arena, call.Now, call.Entity, call.Command); err != nil {
		return nil, err
	} else if !ok {
		return forbidden(), nil
	}
	if res, err := k.scoped(ctx, interp, req.Tenant, call); res != nil || err != nil {
		return res, err
	}
	if res, err := k.files(ctx, interp, req.Tenant, &call); res != nil || err != nil {
		return res, err
	}
	if !req.Prepared {
		if res, err := k.prepareTimed(ctx, interp, req.Tenant, &call); res != nil || err != nil {
			return res, err
		}
		if f := kind.AfterPrepare(ctx); f != nil {
			f() // a test holds the command between its checks and its unit of work
		}
	}
	return k.execute(ctx, interp, req.Tenant, call, req.Idempotency, reasonr.None)
}

// slow marks a call over its objective — its @slo, else the default of its
// kind (plan 0048, §3, §4): warn logs it, and its trace is kept.
func (k *Kernel) slow(ctx context.Context, span *obs.Span, s *reasonr.Schema, tenant port.Tenant, t reasonr.TypeRef, m reasonr.MethodRef,
	method string, def, d time.Duration) {
	limit := def
	if ti := s.Type(t); ti != nil && int(m) < len(ti.Methods) {
		limit = obs.Objective{SLO: ti.Methods[m].SLO}.Limit(def)
	}
	if limit <= 0 || d <= limit {
		return
	}
	span.Slow()
	ctx = obs.WithCall(ctx, tenant, method)
	if k.log.Enabled(ctx, obs.LevelWarn) {
		k.log.LogAttrs(ctx, obs.LevelWarn, "slow call", append(obs.LogAttrs(ctx), slog.String("tenant", string(tenant)),
			slog.String("method", method), slog.Duration("duration", d), slog.Duration("objective", limit))...)
	}
}

// endCall ends a call's span with its tenant, origin and outcome.
func endCall(ctx context.Context, span *obs.Span, tenant port.Tenant, codes []string, err error) {
	if span == nil {
		return
	}
	span.SetAttr("reasonr.tenant", string(tenant))
	if o := obs.OriginOf(ctx); o.App != "" {
		span.SetAttr("reasonr.app", o.App)
		span.SetAttr("reasonr.screen", o.Screen)
	}
	span.SetAttr("reasonr.outcome", obs.Outcome(codes, err))
	if len(codes) > 0 {
		span.SetAttr("reasonr.errors", strings.Join(codes, ","))
	}
	span.End(err)
}

// logCall logs a call (plan 0048, §3): at error when it was rejected or
// failed, with its codes, otherwise at info; only names, the outcome and
// the duration, never an argument.
func (k *Kernel) logCall(ctx context.Context, what string, tenant port.Tenant, method string, codes []string, err error, d time.Duration) {
	ctx = obs.WithCall(ctx, tenant, method)
	o := obs.Outcome(codes, err)
	level := obs.LevelInfo
	if o != obs.OK {
		level = obs.LevelError
	}
	if !k.log.Enabled(ctx, level) {
		return
	}
	attrs := append(obs.LogAttrs(ctx), slog.String("tenant", string(tenant)), slog.String("method", method), slog.String("outcome", o),
		slog.Duration("duration", d))
	if len(codes) > 0 {
		attrs = append(attrs, slog.Any("errors", codes))
	}
	if err != nil {
		attrs = append(attrs, slog.String("code", obs.ErrorCode(err)), slog.String("error", err.Error()))
	}
	k.log.LogAttrs(ctx, level, what, attrs...)
}

// logUnit logs at debug what a unit of work does, by name: the entities'
// events, the timers, the notifications and the requests.
func (k *Kernel) logUnit(ctx context.Context, tenant port.Tenant, s *reasonr.Schema, call reasonr.CommandCall, w *reasonr.UnitOfWork) {
	method := methodName(s, call.Entity, call.Command)
	ctx = obs.WithCall(ctx, tenant, method)
	if w == nil || !k.log.Enabled(ctx, obs.LevelDebug) {
		return
	}
	var events []string
	for i := range w.Entities {
		ec := &w.Entities[i]
		for j := range ec.Events {
			events = append(events, methodName(s, ec.Type, ec.Events[j].Name))
		}
	}
	var notes, reqs []string
	for _, n := range w.Notifications {
		notes = append(notes, methodName(s, n.Owner, n.Name))
	}
	for _, r := range w.Requests {
		reqs = append(reqs, methodName(s, r.System, r.Request))
	}
	k.log.LogAttrs(ctx, obs.LevelDebug, "unit of work", slog.String("tenant", string(tenant)), slog.String("method", method),
		slog.Int("entities", len(w.Entities)), slog.Any("events", events), slog.Int("timers", len(w.Timers)),
		slog.Any("notifications", notes), slog.Any("requests", reqs))
}

// prepareTimed runs prepare and counts its duration apart.
func (k *Kernel) prepareTimed(ctx context.Context, interp reasonr.Interpreter, tenant port.Tenant, call *reasonr.CommandCall) (*kind.CommandResult, error) {
	start := time.Now()
	var span *obs.Span
	if hasPrepare(interp.Schema(), call.Entity, call.Command) {
		ctx, span = k.cfg.Tracer.Start(ctx, "prepare", obs.SpanInternal)
	}
	res, err := k.prepare(ctx, interp, tenant, call)
	span.End(err)
	if k.meter != nil {
		if s := interp.Schema(); hasPrepare(s, call.Entity, call.Command) {
			k.meter.Observe(obs.PrepareSeconds, tenant, time.Since(start).Seconds(), methodName(s, call.Entity, call.Command))
		}
	}
	return res, err
}

func hasPrepare(s *reasonr.Schema, t reasonr.TypeRef, m reasonr.MethodRef) bool {
	ti := s.Type(t)
	return ti != nil && int(m) < len(ti.Methods) && ti.Methods[m].Prepare != ""
}

// methodName is a method's full name, the label of its metrics.
func methodName(s *reasonr.Schema, t reasonr.TypeRef, m reasonr.MethodRef) string {
	if ti := s.Type(t); ti != nil && int(m) < len(ti.Methods) {
		return ti.Name + "." + ti.Methods[m].Name
	}
	return "?"
}

// resultCodes are the codes of a command's business errors: a model's
// qualified by the type that declared it (Booking.Ride.noDriver), a
// built-in one by its name (forbidden, invalidArgument).
func resultCodes(s *reasonr.Schema, res *kind.CommandResult) []string {
	if res == nil {
		return nil
	}
	return errorCodes(s, res.Errors)
}

func errorCodes(s *reasonr.Schema, errs []reasonr.BusinessError) []string {
	if len(errs) == 0 {
		return nil
	}
	codes := make([]string, len(errs))
	for i, e := range errs {
		codes[i] = e.Name
		if ti := s.Type(e.Owner); e.Owner != 0 && ti != nil {
			codes[i] = ti.Name + "." + e.Name
		}
	}
	return codes
}

// outcome is a timer's outcome for its metric.
func outcome(s *reasonr.Schema, res *kind.CommandResult, err error) string {
	switch {
	case err != nil:
		return obs.Failed
	case res == nil:
		return "skipped"
	}
	return obs.Outcome(resultCodes(s, res), nil)
}

// remembered returns the response stored by key, or nil.
func (k *Kernel) remembered(ctx context.Context, tenant port.Tenant, key string, now time.Time) (*kind.CommandResult, error) {
	a := reasonr.GetArena()
	res, err := k.cfg.Store.Remembered(ctx, tenant, key, now, a)
	if res == nil || err != nil {
		reasonr.PutArena(a)
		return nil, err
	}
	res.Arena, res.Outcome, res.Replayed = a, nil, true
	return res, nil
}

// execute is the loop "execution → commit → repeat". fired is the Timer.Id
// of the fired timer or None. A nil response without an error — the timer is gone.
func (k *Kernel) execute(ctx context.Context, interp reasonr.Interpreter, tenant port.Tenant, call reasonr.CommandCall, key string, fired reasonr.Value) (*kind.CommandResult, error) {
	s := interp.Schema()
	e := &env{k: k, tenant: tenant, schema: s, blind: k.blindTarget(s, call), useCache: true}
	for attempt := range k.cfg.Retries {
		if attempt > 0 {
			if err := conflictPause(ctx, attempt); err != nil {
				return nil, err
			}
		}
		e.served = e.served[:0]
		if k.cfg.JournalCalls {
			e.issued = &idLog{}
		}
		rctx, rspan := k.cfg.Tracer.Start(ctx, "run", obs.SpanInternal)
		out, err := k.run(rctx, interp, call, e)
		rspan.End(err)
		if err != nil {
			return nil, err
		}
		if e.blind != nil && !e.blind.mark(out) {
			// The unit does more than add to the counter: it runs again
			// with the counter loaded.
			out.Release()
			e.blind = nil
			if e.issued != nil {
				e.issued = &idLog{}
			}
			if out, err = k.run(ctx, interp, call, e); err != nil {
				return nil, err
			}
		}
		// The records read from the entity cache and not written are
		// confirmed with the store before the command answers.
		if stale, err := k.probe(ctx, e, out); err != nil {
			out.Release()
			return nil, err
		} else if stale {
			out.Release()
			e.noCache = true
			continue
		}
		if len(out.Errors) > 0 {
			return k.reject(ctx, tenant, call, key, fired, out)
		}
		k.pace(s, tenant, out.Work, call.Now)
		if err := k.sealFiles(ctx, s, tenant, call, out); err != nil {
			out.Release()
			return nil, err
		}
		if k.cfg.BeforeCommit != nil {
			k.cfg.BeforeCommit(out.Work)
		}
		k.logUnit(ctx, tenant, s, call, out.Work)
		res := &kind.CommandResult{Arena: out.Arena, Outcome: out, ID: reasonr.None}
		if ti := s.Type(call.Entity); ti != nil && int(call.Command) < len(ti.Methods) && ti.Methods[call.Command].Create {
			res.ID = call.ID // the issued identifier goes to the response and to the response by retry key
		}
		res.Notifications = k.address(out, call.Caller, call.Arena)
		u := k.unit(s, call.Now, out, key, fired, res)
		u.Contexts, u.Context = call.Contexts, kind.ContextOf(ctx)
		u.Offset = port.Offset(ctx)
		u.By = By(s, call.Caller, call.Arena)
		if im, ok := kind.ImpersonatorOf(ctx); ok {
			u.By += kind.ByImpersonator + By(s, im, call.Arena)
		}
		if op := kind.OperatorOf(ctx); op != "" {
			u.By += kind.ByOperator + op
		}
		if u.Call = k.journal(interp, call, key, fired, e.issued); u.Call != nil {
			// The unit's values lie in its arena, the call's in the call's.
			u.Call.ID, u.Call.Args = u.Arena.Copy(call.Arena, call.ID), u.Arena.Copy(call.Arena, call.Args.Value()).Record()
		}
		cctx, cspan := k.cfg.Tracer.Start(ctx, "commit", obs.SpanInternal)
		u.Trace = obs.TraceParentOf(cctx)
		if u.Trace == "" {
			u.Trace = obs.RemoteOf(ctx) // not recorded here, passed on
		}
		if cspan != nil && out.Work != nil {
			cspan.SetAttr("reasonr.entities", strconv.Itoa(len(out.Work.Entities)))
			cspan.SetAttr("reasonr.requests", strconv.Itoa(len(out.Work.Requests)))
		}
		start := time.Now()
		pos, err := k.cfg.Store.Commit(cctx, tenant, u)
		k.meter.Dependency("main", "commit", start, err)
		if errors.Is(err, port.ErrConflict) {
			cspan.SetAttr("reasonr.conflict", "true")
			cspan.End(nil)
		} else {
			cspan.End(err)
		}
		if err == nil && k.cfg.OnRequests != nil && out.Work != nil && len(out.Work.Requests) > 0 {
			k.cfg.OnRequests()
		}
		var uv *ports.UniqueViolation
		switch {
		case errors.As(err, &uv):
			out.SetErrors([]reasonr.BusinessError{uniqueError(s, out.Arena, uv)})
			return k.reject(ctx, tenant, call, key, fired, out)
		case errors.Is(err, port.ErrConflict):
			method := methodName(s, call.Entity, call.Command)
			k.meter.Add(obs.ConflictsTotal, tenant, 1, method)
			k.log.Log(obs.WithCall(ctx, tenant, method), obs.LevelWarn, "command repeated on a version conflict",
				"tenant", string(tenant), "method", method, "attempt", attempt+1, "error", err.Error())
			k.cacheConflict(tenant, out)
			e.noCache = true
			out.Release()
			continue
		case errors.Is(err, port.ErrDuplicateKey):
			out.Release()
			return k.remembered(ctx, tenant, key, call.Now)
		case errors.Is(err, port.ErrTimerGone):
			out.Release()
			return nil, nil
		case err != nil:
			out.Release()
			return nil, err
		}
		res.Position = pos
		k.cacheCommitted(tenant, s, pos, out)
		k.publish(ctx, tenant, pos, call.Now, out, call.Caller, call.Arena)
		k.changed(ctx, tenant, s, pos, out)
		k.forgotten(ctx, tenant, s, out)
		return res, nil
	}
	// The record contended for now (its own repeats after an outage among
	// them): the transports answer 503, and the apps repeat it with its
	// key a moment later.
	return nil, fmt.Errorf("%w: %w: the command was not committed in %d attempts", port.ErrUnavailable, port.ErrConflict, k.cfg.Retries)
}

// conflictPause is a random pause before a repeat after a version
// conflict: concurrent commands of one entity spread out in time instead
// of colliding again. The upper bound doubles with each attempt: 1, 2, 4…
// ms, at most 50 ms.
func conflictPause(ctx context.Context, attempt int) error {
	limit := min(time.Millisecond<<(attempt-1), 50*time.Millisecond)
	t := time.NewTimer(time.Duration(rand.Int64N(int64(limit)) + 1))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// reject finishes a rejected command: the effects are dropped, but the
// response by key is stored and the fired timer is deleted.
func (k *Kernel) reject(ctx context.Context, tenant port.Tenant, call reasonr.CommandCall, key string, fired reasonr.Value, out *reasonr.Outcome) (*kind.CommandResult, error) {
	res := &kind.CommandResult{Errors: out.Errors, Arena: out.Arena, Outcome: out}
	if key == "" && fired.Kind == reasonr.KindNone {
		return res, nil
	}
	u := &kind.Unit{Arena: out.Arena, Now: call.Now, FiredTimer: fired, Context: kind.ContextOf(ctx)}
	if key != "" {
		u.Idempotency, u.Result, u.Expires = key, res, call.Now.Add(k.cfg.IdempotencyTTL)
	}
	_, err := k.cfg.Store.Commit(ctx, tenant, u)
	switch {
	case errors.Is(err, port.ErrDuplicateKey):
		out.Release()
		return k.remembered(ctx, tenant, key, call.Now)
	case errors.Is(err, port.ErrTimerGone):
		out.Release()
		return nil, nil
	case err != nil:
		out.Release()
		return nil, err
	}
	return res, nil
}

// unit assembles a unit of work to commit: projection operations are split
// into synchronous and asynchronous ones.
func (k *Kernel) unit(s *reasonr.Schema, now time.Time, out *reasonr.Outcome, key string, fired reasonr.Value, res *kind.CommandResult) *kind.Unit {
	w := out.Work
	u := &kind.Unit{Arena: out.Arena, Work: w, Projections: w.Projections, Now: now, FiredTimer: fired, Contexts: k.contexts()}
	if key != "" {
		u.Idempotency, u.Result, u.Expires = key, res, now.Add(k.cfg.IdempotencyTTL)
	}
	if len(k.placement(s)) == 0 {
		return u
	}
	u.Projections = nil
	for _, op := range w.Projections {
		if k.async(s, op.Projection) != nil {
			u.Async = append(u.Async, op)
		} else {
			u.Projections = append(u.Projections, op)
		}
	}
	return u
}

// address addresses notifications without a recipient to the initiator of
// the root command (RFC §13) and returns those addressed to them. If there
// is no initiator (a timer, a migration, a role), such notifications are
// not sent. src is the arena holding the caller's Subject.
func (k *Kernel) address(out *reasonr.Outcome, caller reasonr.Caller, src *reasonr.Arena) []reasonr.Notification {
	w, a := out.Work, out.Arena
	var mine []reasonr.Notification
	for i := range w.Notifications {
		n := &w.Notifications[i]
		if caller.Subject.Kind == reasonr.KindNone {
			continue
		}
		if n.To.Kind == reasonr.KindNone && (src != nil || caller.Subject.Ref.Len == 0) {
			n.To = a.Copy(src, caller.Subject)
		}
		if toCaller(a, n.To, caller, src) {
			mine = append(mine, *n)
		}
	}
	return mine
}

// publish hands notifications to other actors to the hub, and every
// notification of the unit with position pos to the bus (Notify). A hub
// error does not cancel the committed command: notifications are delivered
// at most once (RFC §13).
func (k *Kernel) publish(ctx context.Context, tenant port.Tenant, pos port.Position, at time.Time, out *reasonr.Outcome, caller reasonr.Caller, src *reasonr.Arena) {
	if k.meter != nil && len(out.Work.Notifications) > 0 {
		s, _ := k.cfg.Programs.Schema(tenant)
		for _, n := range out.Work.Notifications {
			name := notificationName(s, n)
			k.meter.Add(obs.NotificationsTotal, tenant, 1, name, "app", "sent")
			if n.To.Kind != reasonr.KindNone && toCaller(out.Arena, n.To, caller, src) {
				// The caller's own go in the response.
				k.meter.Add(obs.NotificationsTotal, tenant, 1, name, "app", "delivered")
			}
		}
	}
	if k.cfg.Notify != nil && len(out.Work.Notifications) > 0 {
		k.cfg.Notify(tenant, pos, at, out.Arena, out.Work.Notifications)
	}
	if k.cfg.Hub == nil {
		return
	}
	var others []reasonr.Notification
	for _, n := range out.Work.Notifications {
		if n.To.Kind == reasonr.KindNone {
			continue
		}
		if toCaller(out.Arena, n.To, caller, src) {
			continue
		}
		others = append(others, n)
	}
	if len(others) == 0 {
		return
	}
	if err := k.cfg.Hub.Publish(ctx, tenant, out.Arena, others); err != nil {
		k.log.Warn("notifications not passed to the hub", "tenant", string(tenant), "error", err)
	}
}

// notificationName is a notification's full name for its metrics;
// "" for the engine's change signals.
func notificationName(s *reasonr.Schema, n reasonr.Notification) string {
	if s == nil || n.Owner == 0 {
		return ""
	}
	return methodName(s, n.Owner, n.Name)
}

// forgotten tells other instances through the hub about the subjects the
// unit of work forgot: they drop their keys from the cache (RFC §20). A hub
// error does not cancel the commit.
func (k *Kernel) forgotten(ctx context.Context, tenant port.Tenant, s *reasonr.Schema, out *reasonr.Outcome) {
	fh, ok := k.cfg.Hub.(ports.ForgetHub)
	if !ok || len(out.Work.Forget) == 0 {
		return
	}
	refs, err := storekit.Refs(s, out.Arena, out.Work.Forget)
	if err == nil {
		err = fh.PublishForgotten(ctx, tenant, refs)
	}
	if err != nil {
		k.log.Warn("forgotten subjects not passed to the hub", "tenant", string(tenant), "error", err)
	}
}

// toCaller reports whether a notification (the recipient to in the arena
// a) is addressed to the command initiator.
func toCaller(a *reasonr.Arena, to reasonr.Value, caller reasonr.Caller, src *reasonr.Arena) bool {
	if caller.Subject.Kind == reasonr.KindNone {
		return false
	}
	if src == nil {
		src = a
	}
	return reasonr.Equal(a, to, src, caller.Subject)
}

// run runs a command; with CheckDeterminism — twice: the second execution
// gets the same identifiers, and the results are compared.
func (k *Kernel) run(ctx context.Context, interp reasonr.Interpreter, call reasonr.CommandCall, e *env) (*reasonr.Outcome, error) {
	if !k.cfg.CheckDeterminism {
		e.ids = nil
		return interp.Execute(ctx, call, e)
	}
	e.ids = &idLog{}
	first, err := interp.Execute(ctx, call, e)
	if err != nil {
		return nil, err
	}
	e.ids.replay = true
	second, err := interp.Execute(ctx, call, e)
	if err != nil {
		first.Release()
		return nil, fmt.Errorf("%w: %v", ErrNondetermined, err)
	}
	defer second.Release()
	if !e.ids.done() {
		first.Release()
		return nil, fmt.Errorf("%w: other identifiers were issued", ErrNondetermined)
	}
	if what := diffOutcomes(first, second); what != "" {
		first.Release()
		return nil, fmt.Errorf("%w: %s", ErrNondetermined, what)
	}
	return first, nil
}

// Deliver runs the ACL reactions of this process's bounded contexts to an
// event that a process of another bounded context committed (RFC §23.2):
// the event ev of the entity t with the identifier id and the arguments
// args (in the arena a). key is the retry key: "at least once" delivery
// does not run reactions twice. A nil response without an error — this
// process has no reactions to the event.
func (k *Kernel) Deliver(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value, ev reasonr.MethodRef, args reasonr.Record, key string) (*kind.CommandResult, error) {
	interp, err := k.cfg.Programs.Interpreter(tenant)
	if err != nil {
		return nil, err
	}
	contexts := k.contexts()
	if cx := kind.ContextOf(ctx); cx != "" {
		// An ACL consumer of contexts with stores of their own delivers to
		// the reactions of one store's (plan 0050).
		contexts = k.group(interp.Schema(), cx)
	}
	call := reasonr.CommandCall{
		Entity: t, ID: id, Command: ev, Args: args, Arena: a, Event: true, Contexts: contexts,
		Caller: reasonr.Caller{Kind: reasonr.CallerMigration, Subject: reasonr.None, Tenant: string(tenant)},
		Now:    k.clock.Now(tenant),
	}
	if res, err := k.remembered(ctx, tenant, key, call.Now); res != nil || err != nil {
		return res, err
	}
	return k.execute(ctx, interp, tenant, call, key, reasonr.None)
}

// changed signals the tenant's live screens that records changed (compiler
// plan 0027). Like notifications, the signal is delivered at most once. It
// is in the outcome's arena, as the other notifications: a hub may keep it
// until the result is taken.
func (k *Kernel) changed(ctx context.Context, tenant port.Tenant, s *reasonr.Schema, pos port.Position, out *reasonr.Outcome) {
	if out.Work == nil || len(out.Work.Entities) == 0 && len(out.Work.Projections) == 0 {
		return
	}
	if k.admission != nil {
		// This instance's own change drops its cached admission at once;
		// the feed brings the change to the other instances.
		b := port.ChangeBatch{Tenant: tenant, Position: pos}
		for i := range out.Work.Entities {
			if ti := s.Type(out.Work.Entities[i].Type); ti != nil {
				b.Types = append(b.Types, ti.Name)
			}
		}
		for i := range out.Work.Projections {
			if ti := s.Type(out.Work.Projections[i].Projection); ti != nil {
				b.Types = append(b.Types, ti.Name)
			}
		}
		k.admission.drop(b)
	}
	if k.cfg.Hub == nil {
		return
	}
	// The signal carries the position, then the changed types by full name,
	// so a live screen rereads only when a type it reads changed.
	a := out.Arena
	vals := []reasonr.Value{reasonr.Bigint(int64(pos))}
	seen := map[reasonr.TypeRef]bool{}
	add := func(t reasonr.TypeRef) {
		if ti := s.Type(t); ti != nil && !seen[t] {
			seen[t] = true
			vals = append(vals, a.String(ti.Name))
		}
	}
	for i := range out.Work.Entities {
		add(out.Work.Entities[i].Type)
	}
	for i := range out.Work.Projections {
		add(out.Work.Projections[i].Projection)
	}
	// The keys of the records written, after the types (compiler plan
	// 0058): the instances' entity caches drop just those; a unit of many
	// sends its types only.
	if n := len(out.Work.Entities); port.ChangeKeys.Enabled() && n > 0 && n <= port.MaxChangeKeys {
		types := make([]string, 0, len(vals)-1)
		for _, v := range vals[1:] {
			types = append(types, a.Text(v))
		}
		keys := make([]port.ChangeKey, 0, n)
		for i := range out.Work.Entities {
			ch := &out.Work.Entities[i]
			if ti := s.Type(ch.Type); ti != nil {
				keys = append(keys, port.ChangeKey{Type: ti.Name, ID: reasonr.AppendValue(nil, a, ch.ID), Version: ch.Version + 1})
			}
		}
		vals = append(vals, a.Bytes(kind.EncodeChangeKeys(types, keys)))
	}
	n := reasonr.Notification{Args: a.Record(0, vals...), To: a.String(kind.ChangesKey)}
	if err := k.cfg.Hub.Publish(ctx, tenant, a, []reasonr.Notification{n}); err != nil {
		k.log.Warn("the change signal not passed to the hub", "tenant", string(tenant), "error", err)
	}
}

// By names the maker of a unit of work for its history (compiler plan
// 0049): an actor as Context.Type:id, else its roles ("role admin"), else
// a timer, a migration or an ACL's reaction, the test runner, a fake.
func By(s *reasonr.Schema, c reasonr.Caller, a *reasonr.Arena) string {
	if c.Subject.Kind == reasonr.KindID && a != nil {
		if ti := s.Type(c.Subject.Type); ti != nil {
			if ti.ID == reasonr.IDUUID && !c.Subject.Boxed() {
				// A uuid whose high half is zero formats as a number.
				u := c.Subject.UUID()
				return ti.Name + ":" + fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:])
			}
			return ti.Name + ":" + idText(a, c.Subject)
		}
	}
	if len(c.Roles) > 0 {
		return "role " + strings.Join(c.Roles, ",")
	}
	switch c.Kind {
	case reasonr.CallerTimer:
		return "timer"
	case reasonr.CallerMigration:
		return "migration"
	case reasonr.CallerTest:
		return "test"
	case reasonr.CallerFake:
		return "fake"
	}
	return ""
}

// idText is an identifier's text: a uuid's, a string's, a number's.
func idText(a *reasonr.Arena, id reasonr.Value) string {
	f := a.Format(id)
	if i := strings.IndexByte(f, '('); i >= 0 && strings.HasSuffix(f, ")") {
		f = f[i+1 : len(f)-1]
	}
	return strings.Trim(f, `"`)
}
