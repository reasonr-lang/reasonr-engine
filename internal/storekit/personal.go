package storekit

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/reasonr-lang/reasonr-engine/internal/codecs"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/pii"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Sealed is an encrypted personal value of the field or parameter Field
// (RFC §20): the value's canonical JSON encrypted with the keys of the
// subjects Subjects in turn. The store keeps the record without this value
// (none) and the ciphertexts next to it.
type Sealed struct {
	Field    int
	Subjects []port.SubjectRef
	Data     []byte
	// Member is the name the value is encrypted under (part of the AAD):
	// for one read from the store — the stored one, for a field renamed with
	// was — the former one; "" — the current name of Field. A personal
	// field inside Field's value (a leaf, leaves.go) has its dotted name:
	// "profile.email".
	Member string
	// Path is a leaf's place inside Field's value when it is sealed; one
	// read from the store finds it by Member.
	Path []int
}

// member returns the value name for the AAD.
func (sv *Sealed) member(fields []reasonr.FieldInfo) string {
	if sv.Member != "" {
		return sv.Member
	}
	return fields[sv.Field].Name
}

// Renamed reports whether the value is encrypted under the former field
// name (was): a migration reseals it under the current one.
func (sv *Sealed) Renamed(fields []reasonr.FieldInfo) bool {
	if top, _, leaf := strings.Cut(sv.Member, "."); leaf {
		return top != fields[sv.Field].Name
	}
	return sv.Member != "" && sv.Member != fields[sv.Field].Name
}

// Crypto encrypts the personal data of model records: code shared by the
// stores (memory, PostgreSQL, MongoDB).
type Crypto struct {
	schema *reasonr.Schema
	json   *codecs.Values
	rec    *reasonr.RecordCodec

	leavesMu sync.Mutex
	leaves   map[reasonr.TypeRef][]leaf // the personal fields inside a value type's values
}

// NewCrypto returns the encryption for a schema.
func NewCrypto(s *reasonr.Schema) *Crypto {
	return &Crypto{schema: s, json: codecs.JSONOf(s, codecs.Options{}), rec: reasonr.NewRecordCodec(s), leaves: map[reasonr.TypeRef][]leaf{}}
}

// ErrNoSubject: a personal value has no subject (the subject field is
// none): it cannot be stored under nobody's key, the commit is rejected.
var ErrNoSubject = errors.New("the personal value has no subject")

// Ref returns a subject for the key store: the type name and the
// identifier's canonical JSON.
func (c *Crypto) Ref(a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value) (port.SubjectRef, error) {
	ti := c.schema.Type(t)
	if ti == nil {
		return port.SubjectRef{}, fmt.Errorf("storekit: unknown subject type %d", t)
	}
	b, err := c.json.Append(nil, a, IDType(t), id)
	if err != nil {
		return port.SubjectRef{}, err
	}
	return port.SubjectRef{Type: ti.Name, ID: string(b)}, nil
}

// Refs returns subjects for the key store without a Crypto instance: the
// forget journal and broadcasting the forgotten through the hub.
func Refs(s *reasonr.Schema, a *reasonr.Arena, subjects []reasonr.Subject) ([]port.SubjectRef, error) {
	c := codecs.JSONOf(s, codecs.Options{})
	out := make([]port.SubjectRef, len(subjects))
	for i, subj := range subjects {
		ti := s.Type(subj.Type)
		if ti == nil {
			return nil, fmt.Errorf("storekit: unknown subject type %d", subj.Type)
		}
		id, err := c.Append(nil, a, IDType(subj.Type), subj.ID)
		if err != nil {
			return nil, err
		}
		out[i] = port.SubjectRef{Type: ti.Name, ID: string(id)}
	}
	return out, nil
}

// Subject returns a subject by a key store reference.
func (c *Crypto) Subject(a *reasonr.Arena, ref port.SubjectRef) (reasonr.Subject, error) {
	ti := c.schema.Lookup(ref.Type)
	if ti == nil {
		return reasonr.Subject{}, fmt.Errorf("storekit: the model has no subject type %s", ref.Type)
	}
	id, err := c.json.Decode(a, IDType(ti.Ref), []byte(ref.ID))
	if err != nil {
		return reasonr.Subject{}, fmt.Errorf("storekit: subject %s %s: %w", ref.Type, ref.ID, err)
	}
	return reasonr.Subject{Type: ti.Ref, ID: id}, nil
}

// ArgSubjectsOf returns the subjects of arguments by their ciphertexts.
func (c *Crypto) ArgSubjectsOf(a *reasonr.Arena, sealed []Sealed) ([]reasonr.ArgSubject, error) {
	var out []reasonr.ArgSubject
	for _, sv := range sealed {
		for _, ref := range sv.Subjects {
			subj, err := c.Subject(a, ref)
			if err != nil {
				return nil, err
			}
			out = append(out, reasonr.ArgSubject{Arg: sv.Field, Subject: subj})
		}
	}
	return out, nil
}

// SubjectsOf returns the subject function of the personal fields fields of
// a record with the state state and the identifier id (the subject field is looked up in state).
func (c *Crypto) SubjectsOf(a *reasonr.Arena, fields []reasonr.FieldInfo, state, id reasonr.Value) func(i int) ([]port.SubjectRef, error) {
	return func(i int) ([]port.SubjectRef, error) {
		p := fields[i].Personal
		if p == nil {
			if !c.HasLeaves(&fields[i]) {
				return nil, nil
			}
			p = &reasonr.Personal{} // the value's personal fields are the record's own
		}
		t, v, ok := Subject(a, state, id, p)
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrNoSubject, fields[i].Name)
		}
		ref, err := c.Ref(a, t, v)
		if err != nil {
			return nil, err
		}
		return []port.SubjectRef{ref}, nil
	}
}

// ArgSubjects returns the subject function of arguments by the subjects
// from the unit of work (external requests, notifications, errors; RFC
// §20.2, rule 7).
func (c *Crypto) ArgSubjects(a *reasonr.Arena, ss []reasonr.ArgSubject) func(i int) ([]port.SubjectRef, error) {
	return func(i int) ([]port.SubjectRef, error) {
		var out []port.SubjectRef
		for _, s := range ss {
			if s.Arg != i {
				continue
			}
			ref, err := c.Ref(a, s.Subject.Type, s.Subject.ID)
			if err != nil {
				return nil, err
			}
			out = append(out, ref)
		}
		return out, nil
	}
}

// Seal encrypts the personal values of the record rec (the fields or
// parameters fields of the owner type owner): it returns a copy of rec in
// the arena a where they are none, and the ciphertexts. subjects(i) gives
// the subjects of value i; nil — the value is not personal. A value that
// the resealer (pii.Keyring.Resealer) cannot encrypt with the previous key
// becomes none in rec itself too: no blind values are built from it.
func (c *Crypto) Seal(ctx context.Context, s *pii.Sealer, a *reasonr.Arena, owner string, fields []reasonr.FieldInfo, rec reasonr.Value,
	subjects func(i int) ([]port.SubjectRef, error)) (reasonr.Value, []Sealed, error) {
	var sealed []Sealed
	var strip []int
	stripped := map[int]reasonr.Value{} // a field's value with its leaves none
	n := len(a.Elems(rec))
	for i := range n {
		if i >= len(fields) || a.Elems(rec)[i].Kind == reasonr.KindNone {
			continue
		}
		refs, err := subjects(i)
		if err != nil {
			return reasonr.None, nil, fmt.Errorf("storekit: %s.%s: %w", owner, fields[i].Name, err)
		}
		if len(refs) == 0 {
			continue
		}
		if c.HasLeaves(&fields[i]) {
			v, ss, err := c.sealLeaves(ctx, s, a, owner, &fields[i], i, a.Elems(rec)[i], refs)
			if err != nil {
				return reasonr.None, nil, err
			}
			if len(ss) > 0 || v != a.Elems(rec)[i] {
				sealed = append(sealed, ss...)
				stripped[i] = v
			}
			continue
		}
		data, err := c.SealValue(ctx, s, a, fields[i].Type, a.Elems(rec)[i], refs, owner, fields[i].Name)
		if errors.Is(err, pii.ErrKeyGone) {
			a.Elems(rec)[i] = reasonr.None
			continue
		}
		if err != nil {
			return reasonr.None, nil, err
		}
		sealed = append(sealed, Sealed{Field: i, Subjects: refs, Data: data})
		strip = append(strip, i)
	}
	if len(strip) == 0 && len(stripped) == 0 {
		return rec, nil, nil
	}
	out := Strip(a, rec, strip)
	for i, v := range stripped {
		a.Elems(out)[i] = v
	}
	return out, sealed, nil
}

// sealLeaves encrypts the personal fields inside the value v of field f
// (number i) with the keys refs: it returns v with them none, and their
// ciphertexts. One whose key the resealer cannot use becomes none in the
// record too, as a field does.
func (c *Crypto) sealLeaves(ctx context.Context, s *pii.Sealer, a *reasonr.Arena, owner string, f *reasonr.FieldInfo, i int,
	v reasonr.Value, refs []port.SubjectRef) (reasonr.Value, []Sealed, error) {
	var sealed []Sealed
	out := v
	for _, l := range c.leavesOf(f.Type) {
		x := leafAt(a, v, l.path)
		if x.Kind == reasonr.KindNone {
			continue
		}
		member := f.Name + "." + l.name
		data, err := c.SealValue(ctx, s, a, l.typ, x, refs, owner, member)
		if errors.Is(err, pii.ErrKeyGone) {
			setLeaf(a, v, l.path, reasonr.None)
			continue
		}
		if err != nil {
			return reasonr.None, nil, err
		}
		sealed = append(sealed, Sealed{Field: i, Subjects: refs, Data: data, Member: member, Path: l.path})
		out = withLeaf(a, out, l.path, reasonr.None)
	}
	return out, sealed, nil
}

// Strip returns a copy of the record rec where the values fields are none.
func Strip(a *reasonr.Arena, rec reasonr.Value, fields []int) reasonr.Value {
	m := a.Mark()
	for i, v := range a.Elems(rec) {
		for _, f := range fields {
			if f == i {
				v = reasonr.None
				break
			}
		}
		a.Push(v)
	}
	return a.End(reasonr.KindRecord, rec.Type, m)
}

// Open decrypts the ciphertexts sealed into the record rec (in the arena a,
// in place): values whose keys are destroyed stay none.
func (c *Crypto) Open(ctx context.Context, s *pii.Sealer, a *reasonr.Arena, owner string, fields []reasonr.FieldInfo, rec reasonr.Value, sealed []Sealed) error {
	for _, sv := range sealed {
		if sv.Field >= len(fields) {
			return fmt.Errorf("storekit: a ciphertext of field %d of %s with %d fields", sv.Field, owner, len(fields))
		}
		member := sv.member(fields)
		if strings.Contains(member, ".") {
			// A personal field inside the field's value.
			l, ok := c.leafNamed(&fields[sv.Field], member)
			if !ok {
				continue // the value has no such field any more
			}
			v, err := c.OpenValue(ctx, s, a, l.typ, sv.Subjects, owner, member, sv.Data)
			if err != nil {
				return err
			}
			setLeaf(a, a.Elems(rec)[sv.Field], l.path, v)
			continue
		}
		v, err := c.OpenValue(ctx, s, a, fields[sv.Field].Type, sv.Subjects, owner, member, sv.Data)
		if err != nil {
			return err
		}
		a.Elems(rec)[sv.Field] = v // Elems again: decryption may have allocated
	}
	return nil
}

// SealOp encrypts the personal values of a projection operation: the
// subject comes from the projection fields after the operation (E0906
// guarantees that the subject field is set together with the personal
// one). The ciphertext's Field is the number in op.Set.
func (c *Crypto) SealOp(ctx context.Context, s *pii.Sealer, a *reasonr.Arena, op reasonr.ProjectionOp) (reasonr.ProjectionOp, []Sealed, error) {
	if op.Kind != reasonr.ProjectionUpsert {
		return op, nil, nil
	}
	ti := c.schema.Type(op.Projection)
	var sealed []Sealed
	var subjects func(int) ([]port.SubjectRef, error)
	set := op.Set
	for j, fv := range op.Set {
		fi := &ti.Fields[fv.Field]
		if fi.Personal == nil || fv.Value.Kind == reasonr.KindNone {
			continue
		}
		if subjects == nil {
			full, err := ProjectionRow(c.rec, a, &op)
			if err != nil {
				return op, nil, err
			}
			subjects = c.SubjectsOf(a, ti.Fields, full, op.ID)
			set = append([]reasonr.FieldValue(nil), op.Set...)
		}
		refs, err := subjects(int(fv.Field))
		if err != nil {
			return op, nil, fmt.Errorf("storekit: %s.%s: %w", ti.Name, fi.Name, err)
		}
		data, err := c.SealValue(ctx, s, a, fi.Type, fv.Value, refs, ti.Name, fi.Name)
		set[j].Value = reasonr.None
		if errors.Is(err, pii.ErrKeyGone) {
			continue
		}
		if err != nil {
			return op, nil, err
		}
		sealed = append(sealed, Sealed{Field: j, Subjects: refs, Data: data})
	}
	op.Set = set
	return op, sealed, nil
}

// OpenOp decrypts the operation's ciphertexts (Field is the number in
// op.Set) in place: op.Set must belong to the caller.
func (c *Crypto) OpenOp(ctx context.Context, s *pii.Sealer, a *reasonr.Arena, op reasonr.ProjectionOp, sealed []Sealed) error {
	ti := c.schema.Type(op.Projection)
	for _, sv := range sealed {
		if sv.Field >= len(op.Set) {
			return fmt.Errorf("storekit: a ciphertext of operation %d of %s with %d values", sv.Field, ti.Name, len(op.Set))
		}
		fi := &ti.Fields[op.Set[sv.Field].Field]
		member := fi.Name
		if sv.Member != "" {
			member = sv.Member
		}
		v, err := c.OpenValue(ctx, s, a, fi.Type, sv.Subjects, ti.Name, member, sv.Data)
		if err != nil {
			return err
		}
		op.Set[sv.Field].Value = v
	}
	return nil
}

// SealValue encrypts the value v of type t with the keys refs in turn.
func (c *Crypto) SealValue(ctx context.Context, s *pii.Sealer, a *reasonr.Arena, t reasonr.Type, v reasonr.Value,
	refs []port.SubjectRef, owner, member string) ([]byte, error) {
	data, err := c.json.Append(nil, a, t, v)
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		if data, err = s.Seal(ctx, nil, ref, owner, member, data); err != nil {
			return nil, err
		}
	}
	return data, nil
}

// OpenValue decrypts a value of type t; a destroyed key gives none.
func (c *Crypto) OpenValue(ctx context.Context, s *pii.Sealer, a *reasonr.Arena, t reasonr.Type,
	refs []port.SubjectRef, owner, member string, data []byte) (reasonr.Value, error) {
	for i := len(refs) - 1; i >= 0; i-- {
		plain, ok, err := s.Open(ctx, nil, refs[i], owner, member, data)
		if errors.Is(err, pii.ErrTampered) {
			return reasonr.None, fmt.Errorf("storekit: %s.%s: %w", owner, member, err)
		}
		if err != nil || !ok {
			return reasonr.None, err
		}
		data = plain
	}
	return c.json.Decode(a, t, data)
}

// SubjectRefs returns the subjects of ciphertexts without repeats.
func SubjectRefs(sealed []Sealed) []port.SubjectRef {
	var out []port.SubjectRef
	for _, sv := range sealed {
	next:
		for _, r := range sv.Subjects {
			for _, o := range out {
				if o == r {
					continue next
				}
			}
			out = append(out, r)
		}
	}
	return out
}

// Prefetch loads the subject keys of ciphertexts with one query.
func Prefetch(ctx context.Context, s *pii.Sealer, sealed ...[]Sealed) error {
	var refs []port.SubjectRef
	for _, ss := range sealed {
		refs = append(refs, SubjectRefs(ss)...)
	}
	if len(refs) == 0 {
		return nil
	}
	return s.Prefetch(ctx, refs)
}

// Personal reports whether the root of the path path in the type t is
// personal: the index keys over such a field are blind values (RFC §20).
func (c *Crypto) Personal(t reasonr.TypeRef, path reasonr.FieldPath) bool {
	ti := c.schema.Type(t)
	if ti == nil || len(path) == 0 || path[0] == reasonr.IDField || int(path[0]) >= len(ti.Fields) {
		return false
	}
	return ti.Fields[path[0]].Personal != nil
}

// BlindName is the name of a blind index field: "Type.path".
func (c *Crypto) BlindName(t reasonr.TypeRef, path reasonr.FieldPath) string {
	var b strings.Builder
	b.WriteString(c.schema.Type(t).Name)
	owner := t
	for _, f := range path {
		b.WriteByte('.')
		if owner == 0 || f == reasonr.IDField {
			fmt.Fprint(&b, f)
			owner = 0
			continue
		}
		fi := c.schema.Type(owner).Fields[f]
		b.WriteString(fi.Name)
		owner = 0
		if fi.Type.Kind == reasonr.KindRecord {
			owner = fi.Type.Ref
		}
	}
	return b.String()
}

// Blind returns the blind value of v of the field path of type t.
func (c *Crypto) Blind(ctx context.Context, s *pii.Sealer, a *reasonr.Arena, t reasonr.TypeRef, path reasonr.FieldPath, v reasonr.Value) (string, error) {
	ft, err := FieldType(c.schema, t, path)
	if err != nil {
		return "", err
	}
	data, err := c.json.Append(nil, a, ft, v)
	if err != nil {
		return "", err
	}
	b, err := s.Blind(ctx, c.BlindName(t, path), data)
	return string(b[:]), err
}

// BlindCond is a search condition on a personal field: the path and the
// blind values it is compared with (== — one, in — each). Index, for a
// search by words over an @text index of personal fields, names the index:
// its values are text tokens (TextToken), any of the record's to match.
type BlindCond struct {
	Field  reasonr.FieldPath
	Values []string
	Index  string
}

// BlindText reports whether an @text index is over personal fields: its
// keys are kept encrypted, so a search by it matches a key's whole text,
// by a blind token (compiler plan 0049; the compiler allows no index of
// personal and other fields together).
func BlindText(ti *reasonr.TypeInfo, in *reasonr.IndexInfo) bool {
	if ti == nil || in == nil || !in.Text || len(in.Keys) == 0 {
		return false
	}
	for _, k := range in.Keys {
		if len(k.Field) == 0 || k.Field[0] == reasonr.IDField || int(k.Field[0]) >= len(ti.Fields) || ti.Fields[k.Field[0]].Personal == nil {
			return false
		}
	}
	return true
}

// NormText is a text as a search by words compares it whole: its words,
// lowercase and without accents, one space between them.
func NormText(s string) string { return strings.Join(Words(s), " ") }

// TextToken is the blind token of a whole text in the @text index of type
// t: the keyed hash of its normal form (NormText), hex, behind an x — one
// word of the index's words column.
func (c *Crypto) TextToken(ctx context.Context, s *pii.Sealer, t reasonr.TypeRef, index, text string) (string, error) {
	b, err := s.Blind(ctx, "text "+c.schema.Type(t).Name+"."+index, []byte(NormText(text)))
	if err != nil {
		return "", err
	}
	return "x" + hex.EncodeToString(b[:]), nil
}

// TextTokens are the blind tokens of a record's keys in an @text index of
// personal fields: one per key with a text, the index's words.
func (c *Crypto) TextTokens(ctx context.Context, s *pii.Sealer, a *reasonr.Arena, t reasonr.TypeRef, in *reasonr.IndexInfo, state, id reasonr.Value) ([]string, error) {
	var out []string
	for _, k := range in.Keys {
		v := At(a, state, id, k.Field)
		if v.Kind != reasonr.KindString || NormText(a.Text(v)) == "" {
			continue
		}
		tok, err := c.TextToken(ctx, s, t, in.Name, a.Text(v))
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, tok) {
			out = append(out, tok)
		}
	}
	return out, nil
}

// SplitConds splits the search conditions of type t into ordinary ones and
// conditions on personal fields with blind values (only == and in, E0905).
func (c *Crypto) SplitConds(ctx context.Context, s *pii.Sealer, a *reasonr.Arena, t reasonr.TypeRef, index reasonr.IndexRef, where []reasonr.Cond) ([]reasonr.Cond, []BlindCond, error) {
	var plain []reasonr.Cond
	var blind []BlindCond
	for _, cd := range where {
		if !c.Personal(t, cd.Field) {
			plain = append(plain, cd)
			continue
		}
		if cd.Op == reasonr.OpMatches {
			// Words over personal fields: the term's whole text, blind.
			ti := c.schema.Type(t)
			in := TextIndex(ti, index, where)
			if !BlindText(ti, in) {
				return nil, nil, fmt.Errorf("storekit: a search by words over the personal field %s has no @text index", c.BlindName(t, cd.Field))
			}
			if cd.Value.Kind != reasonr.KindString || NormText(a.Text(cd.Value)) == "" {
				continue // a none or empty term does not restrict
			}
			tok, err := c.TextToken(ctx, s, t, in.Name, a.Text(cd.Value))
			if err != nil {
				return nil, nil, err
			}
			blind = append(blind, BlindCond{Field: in.Keys[0].Field, Values: []string{tok}, Index: in.Name})
			continue
		}
		bc := BlindCond{Field: cd.Field}
		var vals []reasonr.Value
		switch cd.Op {
		case reasonr.OpEq:
			vals = []reasonr.Value{cd.Value}
		case reasonr.OpIn:
			vals = a.Elems(cd.Value)
		default:
			return nil, nil, fmt.Errorf("storekit: condition %d on the personal field %s: equality search only", cd.Op, c.BlindName(t, cd.Field))
		}
		for _, v := range vals {
			if v.Kind == reasonr.KindNone {
				continue
			}
			b, err := c.Blind(ctx, s, a, t, cd.Field, v)
			if err != nil {
				return nil, nil, err
			}
			bc.Values = append(bc.Values, b)
		}
		blind = append(blind, bc)
	}
	return plain, blind, nil
}

// NeedsReseal reports whether the storage of a record diverges from the
// model (RFC §20): state has a value of a personal field (the field became
// personal or was written before encryption), or the ciphertexts sealed
// have a field that is not personal, renamed (was) or removed. A value's
// personal field ("address.street") is sealed in a field that is not.
func NeedsReseal(a *reasonr.Arena, fields []reasonr.FieldInfo, state reasonr.Value, sealed []byte) (bool, error) {
	for i, v := range a.Elems(state) {
		if i < len(fields) && fields[i].Personal != nil && v.Kind != reasonr.KindNone {
			return true, nil
		}
	}
	names, err := SealedNames(sealed)
	if err != nil {
		return false, err
	}
next:
	for _, n := range names {
		top, _, leaf := strings.Cut(n, ".")
		for i := range fields {
			if fields[i].Name == top {
				if fields[i].Personal == nil && !leaf || fields[i].Personal != nil && leaf {
					return true, nil // a field no longer personal, or a value's field of one that is now whole
				}
				continue next
			}
		}
		return true, nil
	}
	return false, nil
}
