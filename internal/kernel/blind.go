package kernel

import (
	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// blindTarget is the entity of a blind write (compiler plan 0032): a
// command that only adds to its numeric fields. The kernel does not load
// it; the unit carries the increments over a zero state, and the store
// adds them to the stored fields without a version check, so concurrent
// writes to a hot counter do not conflict.
type blindTarget struct {
	t      reasonr.TypeRef
	id     reasonr.Value
	a      *reasonr.Arena
	fields []reasonr.FieldRef
	codec  *reasonr.RecordCodec
}

// blindTarget returns the target of call if it is a blind write the store
// can apply as increments, or nil.
func (k *Kernel) blindTarget(s *reasonr.Schema, call reasonr.CommandCall) *blindTarget {
	if call.Event || !k.cfg.Store.Capabilities().Increments {
		return nil
	}
	ti := s.Type(call.Entity)
	if ti == nil || int(call.Command) >= len(ti.Methods) {
		return nil
	}
	mi := &ti.Methods[call.Command]
	if !mi.Blind || len(mi.Increments) == 0 {
		return nil
	}
	for _, f := range mi.Increments {
		if int(f) >= len(ti.Fields) || ti.Fields[f].Personal != nil {
			return nil // a sealed value: the store cannot add to it
		}
	}
	c, ok := k.codecs.Load(s)
	if !ok {
		c, _ = k.codecs.LoadOrStore(s, reasonr.NewRecordCodec(s))
	}
	return &blindTarget{t: call.Entity, id: call.ID, a: call.Arena, fields: mi.Increments, codec: c.(*reasonr.RecordCodec)}
}

// base is the state a blind write runs over: the type's default with the
// counted fields at zero, so the events leave exactly the increments in
// them. It reads as a record that does not exist.
func (b *blindTarget) base(a *reasonr.Arena) (reasonr.Record, uint64, bool, error) {
	def, err := b.codec.Default(a, b.t)
	if err != nil {
		return reasonr.Record{}, 0, false, err
	}
	v := def.Value()
	vals := append([]reasonr.Value(nil), a.Elems(v)...)
	for _, f := range b.fields {
		if int(f) < len(vals) {
			vals[f] = reasonr.Zero(vals[f].Kind)
		}
	}
	return a.Record(v.Type, vals...), 0, false, nil
}

// mark marks the target's change in the unit as increments; false when the
// unit does more than change the target (a reaction, a projection), which
// would see the zero state.
func (b *blindTarget) mark(out *reasonr.Outcome) bool {
	w := out.Work
	if w == nil || len(w.Entities) != 1 || len(w.Projections) > 0 {
		return false
	}
	ch := &w.Entities[0]
	if ch.Type != b.t || !reasonr.Equal(out.Arena, ch.ID, b.a, b.id) {
		return false
	}
	ch.Blind = b.fields
	return true
}
