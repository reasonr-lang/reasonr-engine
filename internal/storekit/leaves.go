package storekit

import (
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// A value object's @sensitive fields are personal wherever the value goes:
// a parameter or a field of a value type that is not @sensitive itself
// keeps the value's other fields plain and has these ones — its leaves —
// encrypted, each under the record's subject (an event's entity, a
// command's). A leaf's ciphertext is Sealed with the parameter's Field, its
// Path in the value, and its dotted name ("profile.email") as Member: the
// name it is encrypted under. Leaves are found through value objects, not
// through collections.

// leaf is a personal field of a value object, at a path inside a value.
type leaf struct {
	path []int
	name string // dotted, from the value: "email", "address.street"
	typ  reasonr.Type
}

// leavesOf returns the personal fields inside values of type t; nil — none.
func (c *Crypto) leavesOf(t reasonr.Type) []leaf {
	if t.Kind != reasonr.KindRecord {
		return nil
	}
	c.leavesMu.Lock()
	defer c.leavesMu.Unlock()
	if ls, ok := c.leaves[t.Ref]; ok {
		return ls
	}
	ls := c.findLeaves(t.Ref, nil, "", map[reasonr.TypeRef]bool{})
	c.leaves[t.Ref] = ls
	return ls
}

func (c *Crypto) findLeaves(ref reasonr.TypeRef, path []int, prefix string, seen map[reasonr.TypeRef]bool) []leaf {
	ti := c.schema.Type(ref)
	if ti == nil || ti.Kind != reasonr.TypeValue || seen[ref] {
		return nil
	}
	seen[ref] = true
	defer delete(seen, ref)
	var out []leaf
	for i := range ti.Fields {
		f := &ti.Fields[i]
		p := append(append([]int(nil), path...), i)
		name := prefix + f.Name
		switch {
		case f.Personal != nil:
			out = append(out, leaf{path: p, name: name, typ: f.Type})
		case f.Type.Kind == reasonr.KindRecord:
			out = append(out, c.findLeaves(f.Type.Ref, p, name+".", seen)...)
		}
	}
	return out
}

// HasLeaves reports whether a field or parameter is not personal but its
// value's fields are: its subject is the record's own, and Seal encrypts
// those fields.
func (c *Crypto) HasLeaves(f *reasonr.FieldInfo) bool {
	return f.Personal == nil && len(c.leavesOf(f.Type)) > 0
}

// leafAt returns the value at path inside v (none when a value on the way
// is none).
func leafAt(a *reasonr.Arena, v reasonr.Value, path []int) reasonr.Value {
	for _, i := range path {
		if v.Kind != reasonr.KindRecord || i >= int(v.Ref.Len) {
			return reasonr.None
		}
		v = a.Elems(v)[i]
	}
	return v
}

// withLeaf returns a copy of value v in arena a with x at path: the values
// on the way are copied, the rest shared.
func withLeaf(a *reasonr.Arena, v reasonr.Value, path []int, x reasonr.Value) reasonr.Value {
	if len(path) == 0 {
		return x
	}
	if v.Kind != reasonr.KindRecord || path[0] >= int(v.Ref.Len) {
		return v
	}
	inner := withLeaf(a, a.Elems(v)[path[0]], path[1:], x)
	m := a.Mark()
	for i, e := range a.Elems(v) {
		if i == path[0] {
			e = inner
		}
		a.Push(e)
	}
	return a.End(reasonr.KindRecord, v.Type, m)
}

// setLeaf sets the value at path inside v in place.
func setLeaf(a *reasonr.Arena, v reasonr.Value, path []int, x reasonr.Value) {
	for k, i := range path {
		if v.Kind != reasonr.KindRecord || i >= int(v.Ref.Len) {
			return
		}
		if k == len(path)-1 {
			a.Elems(v)[i] = x
			return
		}
		v = a.Elems(v)[i]
	}
}

// leafNamed finds the leaf a dotted member names inside field f
// ("profile.email" of the field profile): its path and type.
func (c *Crypto) leafNamed(f *reasonr.FieldInfo, member string) (leaf, bool) {
	_, rest, ok := strings.Cut(member, ".")
	if !ok {
		return leaf{}, false
	}
	for _, l := range c.leavesOf(f.Type) {
		if l.name == rest {
			return l, true
		}
	}
	return leaf{}, false
}
