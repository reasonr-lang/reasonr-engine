package livehub

import "testing"

// TestRowPatch: a patch holds the new and changed rows, the ids of those
// that left, the order when a row moved, and a page's next cursor when it
// changed.
func TestRowPatch(t *testing.T) {
	for _, c := range []struct {
		name, prev, next, want string
		page                   bool
	}{
		{"same", `[{"id":"a","n":1}]`, `[{"id":"a","n":1}]`, `{"key":"id","upsert":[],"remove":[]}`, false},
		{"changed and new", `[{"id":"a","n":1}]`, `[{"id":"a","n":2},{"id":"b","n":1}]`,
			`{"key":"id","upsert":[{"id":"a","n":2},{"id":"b","n":1}],"remove":[]}`, false},
		{"moved", `[{"id":"a"},{"id":"b"}]`, `[{"id":"b"},{"id":"a"}]`, `{"key":"id","upsert":[],"remove":[],"order":["b","a"]}`, false},
		{"new first", `[{"id":"a"}]`, `[{"id":"b"},{"id":"a"}]`, `{"key":"id","upsert":[{"id":"b"}],"remove":[],"order":["b","a"]}`, false},
		{"left", `[{"id":"a"},{"id":"b"}]`, `[{"id":"b"}]`, `{"key":"id","upsert":[],"remove":["a"]}`, false},
		{"page", `{"items":[{"id":"a"}],"next":"c1"}`, `{"items":[{"id":"a"}],"next":null}`,
			`{"key":"id","upsert":[],"remove":[],"next":null}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := RowPatch([]byte(c.prev), []byte(c.next), "id", c.page)
			if want := "event: patch\ndata: " + c.want + "\n\n"; !ok || string(got) != want {
				t.Fatalf("%q, want %q", got, want)
			}
		})
	}
	if _, ok := RowPatch([]byte(`[{"n":1}]`), []byte(`[{"n":2}]`), "id", false); ok {
		t.Fatal("rows without their key make a patch")
	}
}
