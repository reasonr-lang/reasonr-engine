package storekit

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/pii"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The call journal's records (compiler plan 0051, G1): a unit's call by
// its type, entity and method, its arguments as canonical JSON with the
// personal ones sealed beside them, the rest in Meta.

type callMeta struct {
	CallerKind  string   `json:"callerKind,omitempty"`
	Roles       []string `json:"roles,omitempty"`
	Features    []string `json:"features,omitempty"`
	Zone        string   `json:"zone,omitempty"`
	Now         string   `json:"now"`
	Idempotency string   `json:"idempotency,omitempty"`
	IDs         []string `json:"ids,omitempty"`
	Program     string   `json:"program,omitempty"`
	Contexts    []string `json:"contexts,omitempty"`
}

// CallRecord is the journal's record of a committed unit's call: its
// personal arguments sealed again with the subjects' keys (seal, the
// resealer of the outbox's key versions).
func CallRecord(ctx context.Context, c *codecs.Values, cr *Crypto, seal *pii.Sealer, u *kind.CommittedUnit) (port.CallRecord, bool, error) {
	uc := u.Call
	if uc == nil {
		return port.CallRecord{}, false, nil
	}
	s := c.Schema()
	ti := s.Type(uc.Entity)
	if ti == nil || int(uc.Method) >= len(ti.Methods) {
		return port.CallRecord{}, false, nil
	}
	mi := &ti.Methods[uc.Method]
	a := u.Arena
	id, err := c.Append(nil, a, IDType(uc.Entity), uc.ID)
	if err != nil {
		return port.CallRecord{}, false, err
	}
	args := uc.Args.Value()
	var sealed []Sealed
	if cr != nil && seal != nil && len(uc.Subjects) > 0 {
		if args, sealed, err = cr.Seal(ctx, seal, a, ti.Name+"."+mi.Name, mi.Params, args, cr.ArgSubjects(a, uc.Subjects)); err != nil {
			return port.CallRecord{}, false, err
		}
	}
	data, err := c.AppendFields(nil, a, mi.Params, args.Record())
	if err != nil {
		return port.CallRecord{}, false, fmt.Errorf("storekit: the call %s.%s: %w", ti.Name, mi.Name, err)
	}
	sv, err := EncodeSealed(mi.Params, sealed)
	if err != nil {
		return port.CallRecord{}, false, err
	}
	meta, err := json.Marshal(callMeta{CallerKind: uc.CallerKind, Roles: uc.Roles, Features: uc.Features, Zone: uc.Zone,
		Now: uc.Now.UTC().Format(time.RFC3339Nano), Idempotency: uc.Idempotency, IDs: uc.IDs, Program: uc.Program, Contexts: uc.Contexts})
	if err != nil {
		return port.CallRecord{}, false, err
	}
	return port.CallRecord{Tenant: u.Tenant, Position: u.Position, Kind: uc.Kind, Type: ti.Name, ID: id, Method: mi.Name,
		Args: data, Sealed: sv, At: u.At, By: u.By, Meta: meta}, true, nil
}

// DecodeCall reads a journaled call into the arena a, its personal
// arguments opened with their subjects' keys (open == nil — they stay
// none); a type or method that left the model gives nil.
func DecodeCall(ctx context.Context, c *codecs.Values, cr *Crypto, open *pii.Sealer, a *reasonr.Arena, r *port.CallRecord) (*kind.JournaledCall, error) {
	s := c.Schema()
	ti := s.Lookup(r.Type)
	if ti == nil {
		return nil, nil
	}
	mi := ti.Method(r.Method)
	if mi == nil {
		return nil, nil
	}
	id, err := c.Decode(a, IDType(ti.Ref), r.ID)
	if err != nil {
		return nil, err
	}
	args, err := c.DecodeFields(a, 0, mi.Params, r.Args)
	if err != nil {
		return nil, err
	}
	var meta callMeta
	if len(r.Meta) > 0 {
		if err := json.Unmarshal(r.Meta, &meta); err != nil {
			return nil, err
		}
	}
	now, _ := time.Parse(time.RFC3339Nano, meta.Now)
	uc := &kind.UnitCall{Kind: r.Kind, Entity: ti.Ref, ID: id, Method: mi.Ref, Args: args, Caller: r.By, CallerKind: meta.CallerKind,
		Roles: meta.Roles, Features: meta.Features, Zone: meta.Zone, Now: now, Idempotency: meta.Idempotency, IDs: meta.IDs, Program: meta.Program, Contexts: meta.Contexts}
	jc := &kind.JournaledCall{Position: r.Position, At: r.At, By: r.By, Call: uc}
	sealed, err := DecodeSealed(mi.Params, r.Sealed)
	if err != nil {
		return nil, err
	}
	if open != nil && cr != nil && len(sealed) > 0 {
		if err := cr.Open(ctx, open, a, ti.Name+"."+mi.Name, mi.Params, args.Value(), sealed); err != nil {
			return nil, err
		}
	}
	// The personal arguments whose values are not here: a forgotten
	// subject's, or not opened.
	vals := a.Elems(args.Value())
	for _, sv := range sealed {
		if sv.Field < len(vals) && vals[sv.Field].Kind == reasonr.KindNone {
			jc.Missing = append(jc.Missing, mi.Params[sv.Field].Name)
		}
	}
	return jc, nil
}
