package appapi

import "testing"

// A screen parameter written without quotes reads as JSON first, then as
// a string: ?dealId=2019 is the string id "2019" for a string parameter.
func TestParamTexts(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []string
	}{
		{"2019", []string{`2019`, `"2019"`}},
		{"true", []string{`true`, `"true"`}},
		{`"2019"`, []string{`"2019"`, `"\"2019\""`}},
		{"D-2019", []string{`"D-2019"`}},
		{"Gänseblümchen", []string{`"Gänseblümchen"`}},
	} {
		got := paramTexts(c.in)
		if len(got) != len(c.want) {
			t.Fatalf("%s: %q", c.in, got)
		}
		for i := range got {
			if string(got[i]) != c.want[i] {
				t.Errorf("%s: reading %d is %s, want %s", c.in, i, got[i], c.want[i])
			}
		}
	}
}
