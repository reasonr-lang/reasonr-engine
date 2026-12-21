package memory

import (
	"context"
	"slices"
	"sort"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

var (
	_ kind.StateTransfer   = (*Store)(nil)
	_ kind.ContextTransfer = (*Store)(nil)
)

// ExportState returns a tenant's live timers and counters
// (port.StateTransfer).
func (s *Store) ExportState(ctx context.Context, tenant port.Tenant, a *reasonr.Arena) (kind.EngineState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.space(tenant)
	if err != nil {
		return kind.EngineState{}, err
	}
	st := kind.EngineState{Sequences: map[reasonr.TypeRef]int64{}}
	for t, v := range sp.seqs {
		st.Sequences[t] = v
	}
	timers := make([]*timer, 0, len(sp.timers))
	for _, t := range sp.timers {
		if t.dead == "" {
			timers = append(timers, t)
		}
	}
	sort.Slice(timers, func(i, j int) bool { return timers[i].order < timers[j].order })
	for _, t := range timers {
		lt := kind.LeasedTimer{Tenant: tenant, ID: t.id, Entity: t.entity, EntityID: t.entityID, Command: t.command, Args: t.args, Arena: t.a}
		var subjects []reasonr.ArgSubject
		if t.sealed != nil {
			if err := s.openTimer(ctx, &lt, t.sealed); err != nil {
				return kind.EngineState{}, err
			}
			mi := &sp.schema.Type(t.entity).Methods[t.command]
			ss, err := storekit.DecodeSealed(mi.Params, t.sealed)
			if err != nil {
				return kind.EngineState{}, err
			}
			if subjects, err = sp.crypto.ArgSubjectsOf(a, ss); err != nil {
				return kind.EngineState{}, err
			}
		}
		st.Timers = append(st.Timers, kind.TimerState{
			ID: a.Copy(t.a, t.id), At: t.at, Offset: t.offset, Entity: t.entity, EntityID: a.Copy(t.a, t.entityID),
			Command: t.command, Args: a.Copy(lt.Arena, lt.Args.Value()).Record(), Subjects: subjects,
		})
	}
	return st, nil
}

// ClearTimers deletes a tenant's timers (port.StateTransfer).
func (s *Store) ClearTimers(_ context.Context, tenant port.Tenant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.space(tenant)
	if err != nil {
		return err
	}
	clear(sp.timers)
	return nil
}

// ImportSequences raises a tenant's counters (port.StateTransfer).
func (s *Store) ImportSequences(_ context.Context, tenant port.Tenant, seqs map[reasonr.TypeRef]int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.space(tenant)
	if err != nil {
		return err
	}
	for t, v := range seqs {
		sp.seqs[t] = max(sp.seqs[t], v)
	}
	return nil
}

// ExportKeys returns a tenant's responses by idempotency key live at now
// (kind.ContextTransfer), in the order of their keys.
func (s *Store) ExportKeys(_ context.Context, tenant port.Tenant, now time.Time) ([]kind.KeyedResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.space(tenant)
	if err != nil {
		return nil, err
	}
	var out []kind.KeyedResponse
	for key, r := range sp.keys {
		if r.expires.After(now) {
			out = append(out, kind.KeyedResponse{Key: key, Data: slices.Clone(r.data), Expires: r.expires})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// ImportKeys keeps the responses a tenant does not have by their keys
// (kind.ContextTransfer).
func (s *Store) ImportKeys(_ context.Context, tenant port.Tenant, keys []kind.KeyedResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.space(tenant)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if _, ok := sp.keys[k.Key]; !ok {
			sp.keys[k.Key] = &remembered{data: slices.Clone(k.Data), expires: k.Expires}
		}
	}
	return nil
}

// DropTypes deletes a tenant's rows of types with their unique index
// values, the timers on them and their counters (kind.ContextTransfer).
func (s *Store) DropTypes(_ context.Context, tenant port.Tenant, types []reasonr.TypeRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.space(tenant)
	if err != nil {
		return err
	}
	for _, t := range types {
		for key, r := range sp.rows[t] {
			sp.unindex(r)
			r.sealed, r.blind = nil, nil
			sp.setSubjects(r)
			sp.unaccount(r)
			delete(sp.rows[t], key)
		}
		delete(sp.rows, t)
		delete(sp.seqs, t)
	}
	for id, tm := range sp.timers {
		if slices.Contains(types, tm.entity) {
			delete(sp.timers, id)
		}
	}
	return nil
}
