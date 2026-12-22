package memory

import (
	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The hash plan (compiler plans 0026, 0030, 0049): an index of one key
// planned `using: hash` (stores.<name>.plans) keeps its rows by the key's
// value, so a search by == or in over it — a native value's cells — reads
// its buckets instead of every row of the type. The other plans keep no
// structure here: the rows are searched in order as before.

// hashKey is a bucket of a hash-planned index: the type, the index and
// the key's encoded value.
type hashKey struct {
	t   reasonr.TypeRef
	ix  reasonr.IndexRef
	key string
}

// SetPlans sets the store's plans (stores.<name>.plans).
func (s *Store) SetPlans(p port.Plans) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.plans = p
	for _, sp := range s.spaces {
		sp.plans, sp.hashed = p, nil
	}
}

// hashedIndexes are the type's indexes planned using hash: one key, not
// unique, not a text index, not over a personal field.
func (sp *space) hashedIndexes(t reasonr.TypeRef) []*reasonr.IndexInfo {
	if len(sp.plans) == 0 {
		return nil
	}
	if sp.hashed == nil {
		sp.hashed = map[reasonr.TypeRef][]*reasonr.IndexInfo{}
	}
	if out, ok := sp.hashed[t]; ok {
		return out
	}
	var out []*reasonr.IndexInfo
	if ti := sp.schema.Type(t); ti != nil {
		for i := range ti.Indexes {
			in := &ti.Indexes[i]
			if in.Unique || in.Text || len(in.Keys) != 1 || sp.crypto.Personal(t, in.Keys[0].Field) {
				continue
			}
			pl, _ := sp.plans.For(&port.Table{Type: ti.Name, Marks: ti.Marks}, &port.Index{Source: in.Name, Marks: in.Marks})
			if pl.Using == "hash" {
				out = append(out, in)
			}
		}
	}
	sp.hashed[t] = out
	return out
}

// hashValue is a key value's bucket name.
func (sp *space) hashValue(a *reasonr.Arena, t reasonr.TypeRef, in *reasonr.IndexInfo, v reasonr.Value) (string, bool) {
	if v.Kind == reasonr.KindNone {
		return "", false
	}
	ft, err := storekit.FieldType(sp.schema, t, in.Keys[0].Field)
	if err != nil {
		return "", false
	}
	b, err := sp.codec.Append(nil, a, ft, v)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// hashRow puts a row into the buckets of its type's hash-planned indexes.
func (sp *space) hashRow(r *row) {
	for _, in := range sp.hashedIndexes(r.t) {
		key, ok := sp.hashValue(r.a, r.t, in, storekit.At(r.a, r.state, r.id, in.Keys[0].Field))
		if !ok {
			continue
		}
		hk := hashKey{t: r.t, ix: in.Ref, key: key}
		if sp.buckets == nil {
			sp.buckets = map[hashKey]map[string]*row{}
		}
		b := sp.buckets[hk]
		if b == nil {
			b = map[string]*row{}
			sp.buckets[hk] = b
		}
		b[r.key] = r
		r.hashed = append(r.hashed, hk)
	}
}

// unhashRow takes a row out of its buckets.
func (sp *space) unhashRow(r *row) {
	for _, hk := range r.hashed {
		if b := sp.buckets[hk]; b != nil {
			delete(b, r.key)
			if len(b) == 0 {
				delete(sp.buckets, hk)
			}
		}
	}
	r.hashed = r.hashed[:0]
}

// hashCandidates are the rows a search may match by its hash-planned
// index's == or in condition; ok == false — the search reads every row.
func (sp *space) hashCandidates(a *reasonr.Arena, q *reasonr.FindSpec, where []reasonr.Cond) ([]*row, bool) {
	var in *reasonr.IndexInfo
	for _, h := range sp.hashedIndexes(q.Type) {
		if h.Ref == q.Index {
			in = h
		}
	}
	if in == nil {
		return nil, false
	}
	for _, c := range where {
		if !sameField(c.Field, in.Keys[0].Field) || (c.Op != reasonr.OpEq && c.Op != reasonr.OpIn) {
			continue
		}
		values := []reasonr.Value{c.Value}
		if c.Op == reasonr.OpIn {
			values = a.Elems(c.Value)
		}
		var out []*row
		seen := map[string]bool{}
		for _, v := range values {
			key, ok := sp.hashValue(a, q.Type, in, v)
			if !ok {
				continue
			}
			for k, r := range sp.buckets[hashKey{t: q.Type, ix: in.Ref, key: key}] {
				if !seen[k] {
					seen[k] = true
					out = append(out, r)
				}
			}
		}
		return out, true
	}
	return nil, false
}

func sameField(a, b reasonr.FieldPath) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
