package kernel

import (
	"context"
	"errors"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// files checks the file arguments of a command (compiler plan 0028), alone
// or in a list: each is a file of the tenant's store that the caller
// uploaded, or one a query showed them, which comes back with its link's
// signature (id~signature). Its value becomes the stored one, so a client
// cannot claim another name, type or size, nor take a file it only knows the
// id of. The store marks the files taken, so its sweep keeps them. A test's
// files have no content and pass as they are: from the test runner, and
// through the API of a test mode engine, whose store knows them.
func (k *Kernel) files(ctx context.Context, interp reasonr.Interpreter, tenant port.Tenant, call *reasonr.CommandCall) (*kind.CommandResult, error) {
	if k.cfg.Files == nil || call.Caller.Kind == reasonr.CallerTest || call.Event {
		return nil, nil
	}
	ti := interp.Schema().Type(call.Entity)
	if ti == nil || int(call.Command) >= len(ti.Methods) {
		return nil, nil
	}
	mi := &ti.Methods[call.Command]
	a := call.Arena
	vals := a.Elems(call.Args.Value())
	changed := false
	out := make([]reasonr.Value, len(vals))
	copy(out, vals)
	refused := func(name string) *kind.CommandResult {
		ra := reasonr.GetArena()
		return &kind.CommandResult{Arena: ra, ID: reasonr.None, Errors: []reasonr.BusinessError{
			{Name: "invalidArgument", Args: ra.Record(0, ra.String(name), ra.String("file"))}}}
	}
	owner := kind.FileOwner(a, call.Caller)
	var taken []string
	// stored is the store's value of a file argument; false — no such file,
	// or not one the caller may pass.
	stored := func(v reasonr.Value) (reasonr.Value, bool, error) {
		f, ok := reasonr.ParseFile(a.Text(v))
		if !ok {
			return reasonr.None, false, nil
		}
		id, sig, signed := strings.Cut(f.ID, reasonr.FileSigned)
		st, err := k.cfg.Files.Stat(ctx, tenant, id)
		if errors.Is(err, kind.ErrTestFile) {
			// a test's file of a test mode engine
			return a.String(reasonr.FileValue(id, f.Media, f.Size, f.Name)), true, nil
		}
		if errors.Is(err, kind.ErrNoFile) {
			return reasonr.None, false, nil
		}
		if err != nil {
			return reasonr.None, false, err
		}
		if signed {
			if k.cfg.FileLinks == nil || !k.cfg.FileLinks.Valid(tenant, id, sig) {
				return reasonr.None, false, nil
			}
		} else {
			o, err := k.cfg.Files.Owner(ctx, tenant, id)
			if err != nil && !errors.Is(err, kind.ErrNoFile) {
				return reasonr.None, false, err
			}
			if o != owner {
				return reasonr.None, false, nil
			}
		}
		taken = append(taken, id)
		return a.String(reasonr.FileValue(st.ID, st.Media, st.Size, st.Name)), true, nil
	}
	for i := range mi.Params {
		p := &mi.Params[i]
		if i >= len(vals) {
			continue
		}
		switch {
		case p.Type.Format == reasonr.FormatFile && vals[i].Kind == reasonr.KindString:
			v, ok, err := stored(vals[i])
			if err != nil {
				return nil, err
			}
			if !ok {
				return refused(p.Name), nil
			}
			out[i] = v
			changed = true
		case p.Type.Kind == reasonr.KindList && p.Type.Elem != nil && p.Type.Elem.Format == reasonr.FormatFile && vals[i].Kind == reasonr.KindList:
			elems := a.Elems(vals[i])
			files := make([]reasonr.Value, len(elems))
			for j, e := range elems {
				if e.Kind != reasonr.KindString {
					return refused(p.Name), nil
				}
				v, ok, err := stored(e)
				if err != nil {
					return nil, err
				}
				if !ok {
					return refused(p.Name), nil
				}
				files[j] = v
			}
			out[i] = a.List(files...)
			changed = true
		}
	}
	if len(taken) > 0 {
		if err := k.cfg.Files.Attach(ctx, tenant, taken); err != nil {
			return nil, err
		}
	}
	if changed {
		call.Args = a.Record(0, out...)
	}
	return nil, nil
}

// sealFiles seals with their subject's key the files the call passed that
// its unit puts into sensitive fields (compiler plan 0049, D5), before the
// commit: forget then destroys the key with the subject's other data.
func (k *Kernel) sealFiles(ctx context.Context, s *reasonr.Schema, tenant port.Tenant, call reasonr.CommandCall, out *reasonr.Outcome) error {
	sealer, ok := k.cfg.Files.(kind.FileSealer)
	w := out.Work
	if !ok || w == nil || call.Caller.Kind == reasonr.CallerTest {
		return nil
	}
	passed := map[string]bool{}
	a := call.Arena
	var collect func(v reasonr.Value)
	collect = func(v reasonr.Value) {
		switch v.Kind {
		case reasonr.KindString:
			if f, ok := reasonr.ParseFile(a.Text(v)); ok {
				passed[f.ID] = true
			}
		case reasonr.KindList, reasonr.KindRecord:
			for _, e := range a.Elems(v) {
				collect(e)
			}
		}
	}
	collect(call.Args.Value())
	if len(passed) == 0 {
		return nil
	}
	ua := out.Arena
	for i := range w.Entities {
		ec := &w.Entities[i]
		ti := s.Type(ec.Type)
		if ti == nil {
			continue
		}
		state := ec.State.Value()
		fields := ua.Elems(state)
		for j := range ti.Fields {
			f := &ti.Fields[j]
			if f.Personal == nil || j >= len(fields) {
				continue
			}
			var ids []string
			fileIDs(s, ua, &f.Type, fields[j], &ids)
			for _, id := range ids {
				if !passed[id] {
					continue
				}
				t, subj, ok := storekit.Subject(ua, state, ec.ID, f.Personal)
				if !ok {
					continue
				}
				refs, err := storekit.Refs(s, ua, []reasonr.Subject{{Type: t, ID: subj}})
				if err != nil {
					return err
				}
				if err := sealer.SealFor(ctx, tenant, id, refs[0]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// fileIDs appends the identifiers of the files of a value of type t: a
// file, a list or a set of them, a value object's.
func fileIDs(s *reasonr.Schema, a *reasonr.Arena, t *reasonr.Type, v reasonr.Value, out *[]string) {
	switch {
	case t.Format == reasonr.FormatFile && v.Kind == reasonr.KindString:
		if f, ok := reasonr.ParseFile(a.Text(v)); ok {
			*out = append(*out, f.ID)
		}
	case (t.Kind == reasonr.KindList || t.Kind == reasonr.KindSet) && t.Elem != nil && v.Kind == t.Kind:
		for _, e := range a.Elems(v) {
			fileIDs(s, a, t.Elem, e, out)
		}
	case t.Kind == reasonr.KindRecord && v.Kind == reasonr.KindRecord:
		if ti := s.Type(v.Type); ti != nil {
			for i, e := range a.Elems(v) {
				if i < len(ti.Fields) {
					fileIDs(s, a, &ti.Fields[i].Type, e, out)
				}
			}
		}
	}
}
