package appapi

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestScreenPatch(t *testing.T) {
	prev := []byte(`{"position":"1","nodes":{
		"1":{"data":[{"jobId":"a","n":1},{"jobId":"b","n":1}],"rows":{"4":[true,true]}},
		"2":{"data":{"total":1}},
		"3":{"data":"x"},
		"5":{"data":"same"}}}`)
	next := []byte(`{"position":"2","nodes":{
		"1":{"data":[{"jobId":"b","n":2}],"rows":{"4":[false]}},
		"2":{"data":{"total":2}},
		"5":{"data":"same"},
		"6":{"hidden":true}}}`)
	ev, err := screenPatch(prev, next)
	if err != nil {
		t.Fatal(err)
	}
	s := string(ev)
	if !strings.HasPrefix(s, "event: patch\ndata: ") || !strings.HasSuffix(s, "\n\n") {
		t.Fatalf("not a patch event: %q", s)
	}
	var p struct {
		Position string `json:"position"`
		Nodes    map[string]struct {
			Rows *struct {
				Key    string            `json:"key"`
				Upsert []json.RawMessage `json:"upsert"`
				Remove []json.RawMessage `json:"remove"`
			} `json:"rows"`
			Visible map[string][]bool `json:"visible"`
			State   json.RawMessage   `json:"state"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(s, "event: patch\ndata: "), "\n\n")), &p); err != nil {
		t.Fatal(err)
	}
	if p.Position != "2" {
		t.Errorf("position %q", p.Position)
	}
	if _, ok := p.Nodes["5"]; ok {
		t.Error("an unchanged node is in the patch")
	}
	n1 := p.Nodes["1"]
	if n1.Rows == nil || n1.Rows.Key != "jobId" || len(n1.Rows.Upsert) != 1 || len(n1.Rows.Remove) != 1 || !jsonEq(n1.Rows.Remove[0], `"a"`) {
		t.Errorf("node 1: rows %+v", n1.Rows)
	}
	if v := n1.Visible["4"]; len(v) != 1 || v[0] {
		t.Errorf("node 1: visible %v", n1.Visible)
	}
	if !jsonEq(p.Nodes["2"].State, `{"data":{"total":2}}`) {
		t.Errorf("node 2: state %s", p.Nodes["2"].State)
	}
	if !jsonEq(p.Nodes["3"].State, `null`) {
		t.Errorf("node 3 (gone): state %s", p.Nodes["3"].State)
	}
	if !jsonEq(p.Nodes["6"].State, `{"hidden":true}`) {
		t.Errorf("node 6 (new): state %s", p.Nodes["6"].State)
	}
}

// A node whose own state changed besides its rows comes whole.
func TestScreenPatchNodeChanged(t *testing.T) {
	ev, err := screenPatch(
		[]byte(`{"nodes":{"1":{"data":[{"jobId":"a"}]}}}`),
		[]byte(`{"nodes":{"1":{"data":[{"jobId":"b"}],"pending":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ev), `"1":{"state":{"data":[{"jobId":"b"}],"pending":true}}`) {
		t.Errorf("patch %s", ev)
	}
}

func TestRowField(t *testing.T) {
	for _, c := range []struct {
		data string
		page bool
		want string
	}{
		{`[{"name":"x","rideId":"1"},{"name":"y","rideId":"2"}]`, false, "rideId"},
		{`{"items":[{"id":1,"aId":"z"},{"id":2,"aId":"z"}],"next":null}`, true, "id"}, // aId repeats
		{`[{"rideId":"1"},{"other":"2"}]`, false, ""},                                 // a row without it
		{`[]`, false, ""},
		{`[{"n":1}]`, false, ""},
		{`"text"`, false, ""},
	} {
		if got := rowField(json.RawMessage(c.data), c.page); got != c.want {
			t.Errorf("rowField(%s) = %q, want %q", c.data, got, c.want)
		}
	}
}

func jsonEq(raw json.RawMessage, want string) bool {
	var a, b any
	if json.Unmarshal(raw, &a) != nil || json.Unmarshal([]byte(want), &b) != nil {
		return false
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
