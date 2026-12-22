package check

import (
	"fmt"
	"sort"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/config"
	"github.com/reasonr-lang/reasonr-engine/internal/rows"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Plan check codes (compiler plan 0026).
const (
	UnusedPlan = "C0017" // a store's plan names no index and no annotation of the models
	Unplanned  = "C0018" // a declared annotation that no store plans
)

// PlanLine is the plan a store builds an index by: reasonrd check --plans.
type PlanLine struct {
	Store, Kind, Index string // Index: Context.Type.index
	Using              string // "" — the store's default
	Key                string // the plans key that chose it; "" — the default
}

func (l PlanLine) String() string {
	using, by := l.Using, "by "+l.Key
	if using == "" {
		using, by = "default", "no plan"
	}
	return fmt.Sprintf("%s (%s): %s: %s (%s)", l.Store, l.Kind, l.Index, using, by)
}

// Plans lists the plan of every index of the models in every store with
// plans, or in every store when none has them.
func Plans(cfg *config.Config, models map[string]*reasonr.Model) ([]PlanLine, error) {
	var out []PlanLine
	for _, store := range sortedKeys(cfg.Stores) {
		n := cfg.Stores[store]
		plans, err := port.ParsePlans(n)
		if err != nil {
			return nil, fmt.Errorf("stores.%s: %w", store, err)
		}
		kind, _ := n.String("type", "")
		seen := map[string]bool{}
		for _, name := range sortedKeys(models) {
			l, err := rows.Layout(models[name].Schema(), name)
			if err != nil {
				return nil, err
			}
			for i := range l.Tables {
				t := &l.Tables[i]
				for j := range t.Indexes {
					ix := &t.Indexes[j]
					path := t.Type + "." + ix.Source
					if seen[path] {
						continue
					}
					seen[path] = true
					p, key := plans.For(t, ix)
					out = append(out, PlanLine{Store: store, Kind: kind, Index: path, Using: p.Using, Key: key})
				}
			}
		}
	}
	return out, nil
}

// plans checks the stores' plans against the models: a key that names
// nothing is a typo, and a declared annotation that no store plans
// changes no behavior.
func (c *checker) plans(models map[string]*reasonr.Model) {
	planned := map[string]bool{}
	for _, store := range sortedKeys(c.cfg.Stores) {
		n := c.cfg.Stores[store]
		plans, err := port.ParsePlans(n)
		if err != nil {
			c.add(UnusedPlan, "error", n.Line, "stores.%s: %v", store, err)
			continue
		}
		var tables []port.Table
		for _, name := range sortedKeys(models) {
			if l, err := rows.Layout(models[name].Schema(), name); err == nil {
				tables = append(tables, l.Tables...)
			}
		}
		for _, k := range plans.Unused(tables) {
			c.add(UnusedPlan, "warning", n.Line, "stores.%s.plans.%s names no index and no annotation of the models", store, k)
		}
		for k := range plans {
			planned[k] = true
		}
	}
	declared := map[string]bool{}
	for _, name := range sortedKeys(models) {
		s := models[name].Schema()
		for i := range s.Types {
			ti := &s.Types[i]
			marks := append([]string(nil), ti.Marks...)
			for _, ix := range ti.Indexes {
				marks = append(marks, ix.Marks...)
			}
			for _, m := range marks {
				if !standardMarks[m] {
					declared[m] = true
				}
			}
		}
	}
	for _, m := range sortedKeys(declared) {
		if !planned[m] {
			c.add(Unplanned, "warning", 0, "no store plans the annotation @%s: it changes no behavior", m)
		}
	}
}

// standardMarks are the compiler's annotations; the others are declared
// by the model or its modules. @nocorrect is the engine's own (compiler
// plan 0051, G3): it refuses an operator's correction.
var standardMarks = map[string]bool{"text": true, "recent": true, "append": true, "large": true, "nocorrect": true}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
