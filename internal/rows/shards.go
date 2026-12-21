package rows

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The rows of sharded counters (compiler plan 0049): a type's @sharded(n)
// fields keep their sum in rows of a table of their own, <Type>.shards,
// one per entity and shard (id <entity>/<shard>, key k_entity). A blind
// write adds to one shard picked at random, so concurrent writers do not
// wait for one row's lock; the entity's row keeps the fields' defaults, and
// a read adds the shards' sums to them. Only blind writes add to a sharded
// counter (the compiler's E1281), so no write sets it.

// shardsOf returns the shard table of a type with sharded fields, or nil.
func shardsOf(s *reasonr.Schema, ti *reasonr.TypeInfo) (*port.Table, []reasonr.FieldRef, int) {
	var fields []reasonr.FieldRef
	n := 0
	for i := range ti.Fields {
		if f := &ti.Fields[i]; f.Shards > 1 {
			fields = append(fields, f.Ref)
			n = max(n, f.Shards)
		}
	}
	if len(fields) == 0 {
		return nil, nil, 0
	}
	idKind := kindOf(s, reasonr.Type{Kind: reasonr.KindID, Ref: ti.Ref})
	t := &port.Table{Type: ti.Name + ".shards", ID: port.ColText, Ordered: true,
		Keys:    []port.Column{{Name: "k_entity", Kind: idKind}},
		Indexes: []port.Index{{Name: "entity", Columns: []string{"k_entity"}, Desc: []bool{false}, Source: "entity"}}}
	return t, fields, n
}

// mainState is a state as the entity's row keeps it: the sharded fields
// at their defaults.
func (m *model) mainState(t *table, a *reasonr.Arena, state reasonr.Value) (reasonr.Value, error) {
	if t.shards == nil {
		return state, nil
	}
	def, err := m.rec.Default(a, t.ti.Ref)
	if err != nil {
		return state, err
	}
	vals := append([]reasonr.Value(nil), a.Elems(state)...)
	dv := a.Elems(def.Value())
	for _, f := range t.sharded {
		if int(f) < len(vals) && int(f) < len(dv) {
			vals[f] = dv[f]
		}
	}
	return a.Record(state.Type, vals...).Value(), nil
}

// shardWrite adds the sharded fields of a blind write's state (its
// increments over a zero state) to a shard of the entity at random.
func (m *model) shardWrite(t *table, a *reasonr.Arena, id, inc reasonr.Value, fields []reasonr.FieldRef) (port.RowWrite, bool, error) {
	var mine []reasonr.FieldRef
	for _, f := range fields {
		for _, s := range t.sharded {
			if f == s {
				mine = append(mine, f)
			}
		}
	}
	if len(mine) == 0 {
		return port.RowWrite{}, false, nil
	}
	return m.shardRow(t, a, id, inc, mine, rand.IntN(t.nShards))
}

// addedWrite adds the increments of a write that is not blind to a shard
// of the entity at random.
func (m *model) addedWrite(t *table, a *reasonr.Arena, id reasonr.Value, added []reasonr.FieldValue) (port.RowWrite, error) {
	vals := make([]reasonr.Value, len(t.ti.Fields))
	for i := range t.ti.Fields {
		vals[i] = reasonr.Zero(t.ti.Fields[i].Type.Kind)
	}
	var fields []reasonr.FieldRef
	for _, fv := range added {
		if int(fv.Field) < len(vals) && slices.Contains(t.sharded, fv.Field) {
			vals[fv.Field] = fv.Value
			fields = append(fields, fv.Field)
		}
	}
	w, _, err := m.shardRow(t, a, id, a.Record(t.ti.Ref, vals...).Value(), fields, rand.IntN(t.nShards))
	return w, err
}

// shardRow is the write of shard n of an entity: the fields' values of
// state added to it.
func (m *model) shardRow(t *table, a *reasonr.Arena, id, state reasonr.Value, fields []reasonr.FieldRef, n int) (port.RowWrite, bool, error) {
	key, err := m.json.Append(nil, a, storekit.IDType(t.ti.Ref), id)
	if err != nil {
		return port.RowWrite{}, false, err
	}
	entity, err := m.idScalar(t, a, id)
	if err != nil {
		return port.RowWrite{}, false, err
	}
	incs, err := m.increments(t, a, state, fields)
	if err != nil {
		return port.RowWrite{}, false, err
	}
	// The shard's state: every sharded field, the added ones with their
	// increments, the others at zero.
	vals := a.Elems(state)
	obj := []byte{'{'}
	for i, f := range t.sharded {
		if i > 0 {
			obj = append(obj, ',')
		}
		fi := &t.ti.Fields[f]
		obj = reasonr.AppendJSONString(obj, fi.Name)
		obj = append(obj, ':')
		v := reasonr.Zero(fi.Type.Kind)
		for _, g := range fields {
			if g == f && int(f) < len(vals) {
				v = vals[f]
			}
		}
		if obj, err = m.json.Append(obj, a, fi.Type, v); err != nil {
			return port.RowWrite{}, false, err
		}
	}
	obj = append(obj, '}')
	row := port.Row{ID: string(key) + "/" + strconv.Itoa(n), State: obj, Keys: []port.Scalar{entity}}
	return port.RowWrite{Table: t.shards, Row: row, Increments: incs}, true, nil
}

// sumShards adds to the decoded rows of a type with sharded counters the
// sums of their shards.
func (s *Store) sumShards(ctx context.Context, db port.RowReader, tenant port.Tenant, m *model, t *table, a *reasonr.Arena, rows []decoded) error {
	if t.shards == nil || len(rows) == 0 {
		return nil
	}
	// The rows by the canonical JSON of their id, which a shard's id
	// starts with: a search gives the shards back without their key column.
	byKey := map[string][]int{}
	var ids []port.Scalar
	for i := range rows {
		key, err := m.json.Append(nil, a, storekit.IDType(t.ti.Ref), rows[i].ID)
		if err != nil {
			return err
		}
		if _, ok := byKey[string(key)]; !ok {
			id, err := m.idScalar(t, a, rows[i].ID)
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		byKey[string(key)] = append(byKey[string(key)], i)
	}
	const batch = 500
	for from := 0; from < len(ids); from += batch {
		part := ids[from:min(from+batch, len(ids))]
		found, err := db.Find(ctx, tenant, &port.Query{Table: t.shards, Conds: []port.Cond{{Column: "k_entity", Op: port.OpIn, Values: part}}, Limit: -1})
		if err != nil {
			return fmt.Errorf("rows: the shards of %s: %w", t.ti.Name, err)
		}
		for _, sh := range found {
			sid, _ := sh.ID.(string)
			cut := strings.LastIndexByte(sid, '/')
			if cut < 0 {
				continue
			}
			rec, err := m.json.DecodeRecord(a, t.ti.Ref, sh.State)
			if err != nil {
				return fmt.Errorf("rows: a shard of %s: %w", t.ti.Name, err)
			}
			add := a.Elems(rec.Value())
			for _, i := range byKey[sid[:cut]] {
				vals := a.Elems(rows[i].State)
				for _, f := range t.sharded {
					if sum, ok := reasonr.Add(vals[f], add[f]); ok {
						vals[f] = sum
					}
				}
			}
		}
	}
	return nil
}
