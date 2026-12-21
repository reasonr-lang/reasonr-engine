package check

import (
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/config"
)

const plansModel = `role admin

annotation near(radius duration)

annotation busy()

@recent
@nocorrect
aggregate Unit
  id uuid
  cell string
  base string

  @near(radius: 5m)
  index byCell(cell)

  @busy
  index byBase(base)

  index plain(base, cell)
`

// TestPlans: plans by index path and by annotation are chosen in order,
// --plans lists them, a plan of nothing is C0017 and an annotation no
// store plans is C0018 (compiler plan 0026).
func TestPlans(t *testing.T) {
	models := map[string]*reasonr.Model{"base": compile(t, plansModel)}
	cfg, err := config.Decode([]byte(`stores:
  main:
    type: memory
    plans:
      near: { using: hash }
      Unit.plain: { using: brin }
      recent: { using: btree }
      Unit.missing: { using: hash }
`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range Check(cfg, models, Options{}) {
		got = append(got, p.Code+" "+p.Message)
	}
	text := strings.Join(got, "\n")
	if !strings.Contains(text, "C0017 stores.main.plans.Unit.missing") || !strings.Contains(text, "C0018 no store plans the annotation @busy") {
		t.Errorf("problems:\n%s", text)
	}
	if strings.Contains(text, "@nocorrect") {
		t.Errorf("@nocorrect is the engine's own:\n%s", text)
	}
	lines, err := Plans(cfg, models)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range lines {
		out = append(out, l.String())
	}
	want := []string{
		"main (memory): Unit.byCell: hash (by near)",
		"main (memory): Unit.byBase: btree (by recent)",
		"main (memory): Unit.plain: brin (by Unit.plain)",
	}
	if strings.Join(out, "\n") != strings.Join(want, "\n") {
		t.Errorf("plans:\n%s\nwant:\n%s", strings.Join(out, "\n"), strings.Join(want, "\n"))
	}
}

// TestIndexByID: an index on the identifier of a type keyed by a string
// lays out as the id column, and the check does not fail on it.
func TestIndexByID(t *testing.T) {
	models := map[string]*reasonr.Model{"base": compile(t, `role admin

aggregate Card
  id string
  rate int

  index byCode(id)

  command(admin) Set(newRate int)
    set(newRate: newRate)

  event set(newRate int)
    rate = newRate
`)}
	cfg, err := config.Decode([]byte("stores:\n  main: { type: memory }\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range Check(cfg, models, Options{}) {
		t.Errorf("%s %s", p.Code, p.Message)
	}
}
