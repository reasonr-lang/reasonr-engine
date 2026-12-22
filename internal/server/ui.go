package server

import (
	"sync"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
)

// uiCatalog holds the models with an interface for the app API (RFC §22)
// by the model schema — the executor gives it for a tenant. A schema it
// was not built with is a program a kind set while running (RFC §32): the
// model a tenant's program holds now.
type uiCatalog struct {
	models   map[*reasonr.Schema]*reasonr.Model
	programs kind.Programs
	set      sync.Map // *reasonr.Schema → *reasonr.Model: the programs' models found
}

func (c *uiCatalog) UI(sc *reasonr.Schema) *reasonr.Model {
	if m := c.models[sc]; m != nil {
		return m
	}
	if m, ok := c.set.Load(sc); ok {
		return m.(*reasonr.Model)
	}
	if c.programs == nil {
		return nil
	}
	for _, t := range c.programs.Tenants() {
		interp, err := c.programs.Interpreter(t)
		if err != nil || interp.Schema() != sc {
			continue
		}
		if m, ok := interp.(*reasonr.Model); ok && len(m.UI().Apps) > 0 {
			c.set.Store(sc, m)
			return m
		}
	}
	return nil
}

func (c *common) uiCatalog() ports.UICatalog {
	cat := &uiCatalog{models: map[*reasonr.Schema]*reasonr.Model{}, programs: c.programs}
	for _, mi := range c.models {
		if len(mi.model.UI().Apps) == 0 {
			continue
		}
		cat.models[mi.model.Schema()] = mi.model
	}
	if len(cat.models) == 0 {
		return nil
	}
	return cat
}
