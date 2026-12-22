package livehub

import (
	"bytes"
	"encoding/json"
	"slices"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// Row diffs of a live query (compiler plan 0049, T4): with ?diffs=rows a
// query of a page or a list of rows sends its first result whole, then a
// patch per change — the rows that are new or changed, the ids of those
// that left, and their order when it moved — instead of the result again.
// A row is known by its first identifier field; a query whose rows have
// none sends whole results.
//
//	event: patch
//	data: {"key":"rideId","upsert":[{…}],"remove":["…"],"order":["…"],"next":"…"}

// RowKey is the identifier field of a query's rows, and whether the result
// is a page; ok is false when the result is no page or list of rows with
// one.
func RowKey(sc *reasonr.Schema, mi *reasonr.MethodInfo) (key string, page, ok bool) {
	t := mi.Result
	if t == nil || t.Elem == nil || t.Kind != reasonr.KindPage && t.Kind != reasonr.KindList {
		return "", false, false
	}
	if t.Elem.Kind != reasonr.KindRecord {
		return "", false, false
	}
	ti := sc.Type(t.Elem.Ref)
	if ti == nil {
		return "", false, false
	}
	for i := range ti.Fields {
		if ti.Fields[i].Type.Kind == reasonr.KindID && !ti.Fields[i].Type.Optional {
			return ti.Fields[i].Name, t.Kind == reasonr.KindPage, true
		}
	}
	return "", false, false
}

// ResultData is the JSON of an SSE result event; nil for another event.
func ResultData(event []byte) []byte {
	b, ok := bytes.CutPrefix(event, []byte("event: result\ndata: "))
	if !ok {
		return nil
	}
	return bytes.TrimRight(b, "\n")
}

// RowPatch is a patch event from the rows of the previous result to the
// next one; ok is false when a whole result is the answer (either is not
// rows, a row without its key).
func RowPatch(prev, next []byte, key string, page bool) ([]byte, bool) {
	type result struct {
		Items []json.RawMessage `json:"items"`
		Next  json.RawMessage   `json:"next"`
	}
	parse := func(b []byte) (result, bool) {
		var r result
		if page {
			return r, json.Unmarshal(b, &r) == nil
		}
		return r, json.Unmarshal(b, &r.Items) == nil
	}
	a, okA := parse(prev)
	b, okB := parse(next)
	if !okA || !okB {
		return nil, false
	}
	idOf := func(row json.RawMessage) (string, bool) {
		var fields map[string]json.RawMessage
		if json.Unmarshal(row, &fields) != nil {
			return "", false
		}
		id, ok := fields[key]
		return string(id), ok
	}
	before := map[string]json.RawMessage{}
	var oldOrder []string
	for _, row := range a.Items {
		id, ok := idOf(row)
		if !ok {
			return nil, false
		}
		before[id] = row
		oldOrder = append(oldOrder, id)
	}
	var upsert []json.RawMessage
	var order []string
	seen := map[string]bool{}
	for _, row := range b.Items {
		id, ok := idOf(row)
		if !ok {
			return nil, false
		}
		seen[id] = true
		order = append(order, id)
		if old, had := before[id]; !had || !bytes.Equal(old, row) {
			upsert = append(upsert, row)
		}
	}
	var remove []string
	for _, id := range oldOrder {
		if !seen[id] {
			remove = append(remove, id)
		}
	}
	// The order a client gets by applying the patch: the rows that stay in
	// their order, the new ones after them.
	var applied []string
	for _, id := range oldOrder {
		if seen[id] {
			applied = append(applied, id)
		}
	}
	for _, id := range order {
		if _, had := before[id]; !had {
			applied = append(applied, id)
		}
	}
	out := []byte(`event: patch` + "\n" + `data: {"key":`)
	k, _ := json.Marshal(key)
	out = append(out, k...)
	out = append(out, `,"upsert":[`...)
	for i, row := range upsert {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, row...)
	}
	out = append(out, `],"remove":[`...)
	out = append(out, joinRaw(remove)...)
	out = append(out, ']')
	if !slices.Equal(applied, order) {
		out = append(out, `,"order":[`...)
		out = append(out, joinRaw(order)...)
		out = append(out, ']')
	}
	if page && !bytes.Equal(a.Next, b.Next) {
		out = append(out, `,"next":`...)
		if len(b.Next) == 0 {
			out = append(out, "null"...)
		} else {
			out = append(out, b.Next...)
		}
	}
	return append(out, "}\n\n"...), true
}

// joinRaw joins JSON values with commas.
func joinRaw(xs []string) []byte {
	var b []byte
	for i, x := range xs {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, x...)
	}
	return b
}
