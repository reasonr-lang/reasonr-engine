package rows

import (
	"fmt"
	"math/big"
	"strings"
	"unicode"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The layout of a model in a row store (RFC §31.2): a row per entity or
// projection row — the state (canonical JSON without personal values) and
// columns only for index keys. A column's kind keeps the model's order in
// the store: strings bytewise, timestamps by nanoseconds, enumerations by
// number.

// keyCol is an index key column.
type keyCol struct {
	path reasonr.FieldPath
	port.Column
	typ reasonr.Type
	// more are the other fields of a words column over several (an @text
	// index of several keys, compiler plan 0049): its words are theirs too.
	more []reasonr.FieldPath
	// textIndex names the @text index of personal fields the words column
	// is: its words are the keys' blind tokens (storekit.TextToken).
	textIndex string
}

// table is the layout of an entity or projection type.
type table struct {
	ti     *reasonr.TypeInfo
	port   port.Table
	keys   []keyCol
	byPath map[string]int // the key column by path
	// shards is the table of the sharded counters' rows (shards.go), their
	// fields and how many rows each entity's are spread over; nil — none.
	shards  *port.Table
	sharded []reasonr.FieldRef
	nShards int
}

// model is a schema with its codecs and table layouts.
type model struct {
	s      *reasonr.Schema
	json   *codecs.Values
	rec    *reasonr.RecordCodec
	crypto *storekit.Crypto
	tables []*table // by TypeRef-1; nil — not stored
	byName map[string]*table
	// personal: the model has personal fields or parameters: units of work
	// are encrypted, the outbox is decrypted.
	personal bool
}

func newModel(s *reasonr.Schema) (*model, error) {
	m := &model{s: s, json: codecs.JSONOf(s, codecs.Options{IgnoreUnknown: true, SealedPersonal: true}),
		rec: reasonr.NewRecordCodec(s), crypto: storekit.NewCrypto(s), tables: make([]*table, len(s.Types)),
		byName: map[string]*table{}, personal: hasPersonal(s)}
	for i := range s.Types {
		ti := &s.Types[i]
		if !ti.Stored() {
			continue
		}
		t, err := layout(s, ti)
		if err != nil {
			return nil, err
		}
		m.tables[i] = t
		m.byName[ti.Name] = t
	}
	return m, nil
}

// Layout is the store layout of the model named name.
func (m *model) layout(name string) (*port.Layout, error) {
	data, err := m.s.MarshalIndent()
	if err != nil {
		return nil, err
	}
	l := &port.Layout{Model: name, Schema: data}
	for _, t := range m.tables {
		if t != nil {
			l.Tables = append(l.Tables, t.port)
			if t.shards != nil {
				l.Tables = append(l.Tables, *t.shards)
			}
		}
	}
	return l, nil
}

// Layout is the store layout of a model's schema, as a rows store creates
// it; reasonrd check --plans reads the indexes from it.
func Layout(s *reasonr.Schema, name string) (*port.Layout, error) {
	m, err := newModel(s)
	if err != nil {
		return nil, err
	}
	return m.layout(name)
}

// table returns the layout of a type.
func (m *model) table(t reasonr.TypeRef) (*table, error) {
	if t == 0 || int(t) > len(m.tables) || m.tables[t-1] == nil {
		return nil, fmt.Errorf("rows: type %d is not stored", t)
	}
	return m.tables[t-1], nil
}

// Snake is a name in snake_case; a full name (Ordering.Order) has its parts
// joined with "__": ordering__order.
func Snake(s string) string {
	if strings.Contains(s, ".") {
		parts := strings.Split(s, ".")
		for i, p := range parts {
			parts[i] = Snake(p)
		}
		return strings.Join(parts, "__")
	}
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		if unicode.IsUpper(r) && i > 0 && (unicode.IsLower(rs[i-1]) || i+1 < len(rs) && unicode.IsLower(rs[i+1])) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// hasPersonal reports whether the schema has personal fields or parameters.
func hasPersonal(s *reasonr.Schema) bool {
	for i := range s.Types {
		ti := &s.Types[i]
		if personalFields(ti) {
			return true
		}
		for j := range ti.Methods {
			for k := range ti.Methods[j].Params {
				if ti.Methods[j].Params[k].Personal != nil {
					return true
				}
			}
		}
	}
	return false
}

func personalFields(ti *reasonr.TypeInfo) bool {
	for i := range ti.Fields {
		if ti.Fields[i].Personal != nil {
			return true
		}
	}
	return false
}

func layout(s *reasonr.Schema, ti *reasonr.TypeInfo) (*table, error) {
	t := &table{ti: ti, byPath: map[string]int{},
		port: port.Table{Type: ti.Name, Projection: ti.Kind == reasonr.TypeProjection, Ordered: true, Personal: personalFields(ti), Marks: ti.Marks}}
	t.port.ID = kindOf(s, reasonr.Type{Kind: reasonr.KindID, Ref: ti.Ref})
	if t.port.ID == port.ColOpaque {
		t.port.Ordered = false
	}
	for _, in := range ti.Indexes {
		ix := port.Index{Name: Snake(in.Name), Unique: in.Unique, Source: in.Name, Marks: in.Marks}
		if in.Text {
			col, err := t.wordsColumn(s, in.Keys[0].Field)
			switch {
			case storekit.BlindText(ti, &in):
				col, err = t.blindWords(s, in)
			case len(in.Keys) > 1:
				col, err = t.wordsOver(s, in)
			}
			if err != nil {
				return nil, fmt.Errorf("rows: index %s.%s: %w", ti.Name, in.Name, err)
			}
			ix.Columns, ix.Desc, ix.Text = []string{col}, []bool{false}, true
			t.port.Indexes = append(t.port.Indexes, ix)
			continue
		}
		for _, k := range in.Keys {
			col, err := t.column(s, k.Field)
			if err != nil {
				return nil, fmt.Errorf("rows: index %s.%s: %w", ti.Name, in.Name, err)
			}
			ix.Columns = append(ix.Columns, col)
			ix.Desc = append(ix.Desc, k.Desc)
		}
		t.port.Indexes = append(t.port.Indexes, ix)
	}
	t.port.Keys = make([]port.Column, len(t.keys))
	for i := range t.keys {
		t.port.Keys[i] = t.keys[i].Column
	}
	if ti.Kind != reasonr.TypeProjection {
		t.shards, t.sharded, t.nShards = shardsOf(s, ti)
	}
	return t, nil
}

// column returns the column name of a path, adding a key column.
func (t *table) column(s *reasonr.Schema, path reasonr.FieldPath) (string, error) {
	if len(path) == 1 && path[0] == reasonr.IDField {
		return "id", nil
	}
	if i, ok := t.byPath[pathKey(path)]; ok {
		return t.keys[i].Name, nil
	}
	typ, names, err := fieldPath(s, t.ti, path)
	if err != nil {
		return "", err
	}
	c := keyCol{path: path, typ: typ, Column: port.Column{Name: "k_" + strings.Join(names, "__"), Kind: kindOf(s, typ)}}
	if f := &t.ti.Fields[path[0]]; f.Personal != nil {
		c.Kind, c.Field = port.ColBlind, f.Name
	}
	if c.Kind == port.ColOpaque {
		t.port.Ordered = false
	}
	t.keys = append(t.keys, c)
	t.byPath[pathKey(path)] = len(t.keys) - 1
	return c.Name, nil
}

// wordsColumn returns the words column of a string path in an @text index
// (compiler plan 0026), adding it.
func (t *table) wordsColumn(s *reasonr.Schema, path reasonr.FieldPath) (string, error) {
	key := wordsKey(path)
	if i, ok := t.byPath[key]; ok {
		return t.keys[i].Name, nil
	}
	typ, names, err := fieldPath(s, t.ti, path)
	if err != nil {
		return "", err
	}
	if typ.Kind != reasonr.KindString || t.ti.Fields[path[0]].Personal != nil {
		return "", fmt.Errorf("a text index is over a string field that is not personal")
	}
	t.keys = append(t.keys, keyCol{path: path, typ: typ, Column: port.Column{Name: "w_" + strings.Join(names, "__"), Kind: port.ColWords}})
	t.byPath[key] = len(t.keys) - 1
	return t.keys[len(t.keys)-1].Name, nil
}

// wordsOver adds the words column of an @text index of several keys: the
// words of all its fields in one column, which a search by the index reads.
func (t *table) wordsOver(s *reasonr.Schema, in reasonr.IndexInfo) (string, error) {
	key := "words index " + in.Name
	if i, ok := t.byPath[key]; ok {
		return t.keys[i].Name, nil
	}
	var more []reasonr.FieldPath
	for i, k := range in.Keys {
		typ, _, err := fieldPath(s, t.ti, k.Field)
		if err != nil {
			return "", err
		}
		if typ.Kind != reasonr.KindString || t.ti.Fields[k.Field[0]].Personal != nil {
			return "", fmt.Errorf("a text index is over string fields that are not personal")
		}
		if i > 0 {
			more = append(more, k.Field)
		}
	}
	first := in.Keys[0].Field
	typ, _, _ := fieldPath(s, t.ti, first)
	t.keys = append(t.keys, keyCol{path: first, more: more, typ: typ, Column: port.Column{Name: "w_" + Snake(in.Name), Kind: port.ColWords}})
	t.byPath[key] = len(t.keys) - 1
	return t.keys[len(t.keys)-1].Name, nil
}

// blindWords adds the words column of an @text index of personal fields:
// the blind tokens of its keys' whole texts (compiler plan 0049), which a
// search by the index matches.
func (t *table) blindWords(s *reasonr.Schema, in reasonr.IndexInfo) (string, error) {
	key := "words index " + in.Name
	if i, ok := t.byPath[key]; ok {
		return t.keys[i].Name, nil
	}
	var more []reasonr.FieldPath
	for i, k := range in.Keys {
		typ, _, err := fieldPath(s, t.ti, k.Field)
		if err != nil {
			return "", err
		}
		if typ.Kind != reasonr.KindString {
			return "", fmt.Errorf("a text index is over string fields")
		}
		if i > 0 {
			more = append(more, k.Field)
		}
	}
	first := in.Keys[0].Field
	typ, _, _ := fieldPath(s, t.ti, first)
	t.keys = append(t.keys, keyCol{path: first, more: more, typ: typ, textIndex: in.Name,
		Column: port.Column{Name: "w_" + Snake(in.Name), Kind: port.ColWords}})
	t.byPath[key] = len(t.keys) - 1
	if len(in.Keys) == 1 {
		t.byPath[wordsKey(first)] = len(t.keys) - 1
	}
	return t.keys[len(t.keys)-1].Name, nil
}

// wordsOf is the words column a search of an index reads: the index's own
// for several keys, else the field's.
func (t *table) wordsOf(in *reasonr.IndexInfo, path reasonr.FieldPath) (string, bool) {
	if in != nil && in.Text && len(in.Keys) > 1 {
		if i, ok := t.byPath["words index "+in.Name]; ok {
			return t.keys[i].Name, true
		}
	}
	return t.words(path)
}

// words returns the words column of a path, if an @text index has one.
func (t *table) words(path reasonr.FieldPath) (string, bool) {
	i, ok := t.byPath[wordsKey(path)]
	if !ok {
		return "", false
	}
	return t.keys[i].Name, true
}

func pathKey(p reasonr.FieldPath) string { return fmt.Sprint([]reasonr.FieldRef(p)) }

func wordsKey(p reasonr.FieldPath) string { return "words " + pathKey(p) }

// fieldPath returns the value type at a path and the field names (snake_case).
func fieldPath(s *reasonr.Schema, ti *reasonr.TypeInfo, path reasonr.FieldPath) (reasonr.Type, []string, error) {
	typ := reasonr.Type{Kind: reasonr.KindRecord, Ref: ti.Ref}
	var names []string
	for _, f := range path {
		cur := s.Type(typ.Ref)
		if typ.Kind != reasonr.KindRecord || cur == nil || int(f) >= len(cur.Fields) {
			return typ, nil, fmt.Errorf("bad path %v", path)
		}
		names = append(names, Snake(cur.Fields[f].Name))
		typ = cur.Fields[f].Type
	}
	return typ, names, nil
}

// kindOf is the column kind of a value of type t.
func kindOf(s *reasonr.Schema, t reasonr.Type) port.ColumnKind {
	switch t.Kind {
	case reasonr.KindInt, reasonr.KindBigint, reasonr.KindDate, reasonr.KindTime, reasonr.KindDuration, reasonr.KindEnum:
		return port.ColInt
	case reasonr.KindFloat:
		return port.ColFloat
	case reasonr.KindDecimal:
		return port.ColNumeric
	case reasonr.KindTimestamp:
		return port.ColNanos
	case reasonr.KindString:
		return port.ColText
	case reasonr.KindBytes:
		return port.ColBytes
	case reasonr.KindBool:
		return port.ColBool
	case reasonr.KindUUID, reasonr.KindTimerID:
		return port.ColUUID
	case reasonr.KindID:
		ti := s.Type(t.Ref)
		for range 64 {
			if ti == nil || ti.ID != reasonr.IDDerived {
				break
			}
			ti = s.Type(ti.IDType)
		}
		switch {
		case ti == nil:
			return port.ColOpaque
		case ti.ID == reasonr.IDUUID:
			return port.ColUUID
		case ti.ID == reasonr.IDSequence:
			return port.ColInt
		case ti.ID == reasonr.IDGiven && ti.IDType == 0:
			return port.ColText
		}
	}
	return port.ColOpaque
}

// scalar is the value of a column of kind k for the store; none — nil.
func (m *model) scalar(a *reasonr.Arena, k port.ColumnKind, t reasonr.Type, v reasonr.Value) (port.Scalar, error) {
	if v.Kind == reasonr.KindNone {
		return nil, nil
	}
	switch k {
	case port.ColInt:
		return int64(v.Lo), nil
	case port.ColFloat:
		return v.Float(), nil
	case port.ColNumeric:
		return v.Decimal().String(), nil
	case port.ColNanos:
		n := new(big.Int).Mul(big.NewInt(int64(v.Lo)), big.NewInt(1e9))
		return n.Add(n, big.NewInt(int64(v.Hi))).String(), nil
	case port.ColText:
		if v.Kind == reasonr.KindID {
			v = a.Elems(v)[0]
		}
		return string(a.Data(v)), nil
	case port.ColWords:
		return strings.Join(storekit.Words(string(a.Data(v))), " "), nil
	case port.ColBytes:
		return append([]byte(nil), a.Data(v)...), nil
	case port.ColBool:
		return v.Bool(), nil
	case port.ColUUID:
		return v.UUID(), nil
	}
	t.Optional = true
	return m.rec.Append(nil, a, t, v)
}

// idScalar is the value of a row's id column.
func (m *model) idScalar(t *table, a *reasonr.Arena, id reasonr.Value) (port.Scalar, error) {
	return m.scalar(a, t.port.ID, reasonr.Type{Kind: reasonr.KindID, Ref: t.ti.Ref}, id)
}

// idValue builds an identifier from the value of the id column.
func (m *model) idValue(t *table, a *reasonr.Arena, raw port.Scalar) (reasonr.Value, error) {
	ref := t.ti.Ref
	switch x := raw.(type) {
	case [16]byte:
		return reasonr.ID(ref, reasonr.UUID(x)), nil
	case int64:
		return reasonr.ID(ref, reasonr.Bigint(x)), nil
	case string:
		return a.ID(ref, a.String(x)), nil
	case []byte:
		// A composite identifier is stored as scalar stores an opaque value:
		// optional, so it reads back the same way.
		return m.rec.Decode(a, reasonr.Type{Kind: reasonr.KindID, Ref: ref, Optional: true}, x)
	}
	return reasonr.None, fmt.Errorf("rows: id of %s of kind %T", t.ti.Name, raw)
}

// col returns the column of a path: id or a key column.
func (t *table) col(path reasonr.FieldPath) (name string, kind port.ColumnKind, typ reasonr.Type, ok bool) {
	if len(path) == 1 && path[0] == reasonr.IDField {
		return "id", t.port.ID, reasonr.Type{Kind: reasonr.KindID, Ref: t.ti.Ref}, true
	}
	i, ok := t.byPath[pathKey(path)]
	if !ok {
		return "", 0, reasonr.Type{}, false
	}
	k := &t.keys[i]
	return k.Name, k.Kind, k.typ, true
}

// textIndex is the type's @text index by name.
func (t *table) textIndex(name string) *reasonr.IndexInfo {
	for i := range t.ti.Indexes {
		if t.ti.Indexes[i].Name == name {
			return &t.ti.Indexes[i]
		}
	}
	return nil
}
