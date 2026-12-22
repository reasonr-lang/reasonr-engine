package dispatch

import (
	"context"
	"fmt"
	"slices"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// ACL is an effect stream consumer that delivers events of other bounded
// contexts to the ACL reactions of this process's bounded contexts (RFC
// §23.2). The processes share the main store: the process of the source
// bounded context commits the unit of work, and this process runs the ACL
// reactions of the bounded contexts that process does not have
// (CommittedUnit.Contexts) — in its own unit of work per event, with a
// retry key: "at least once" delivery does not run a reaction twice. A
// reaction that returned an error is a dead letter.
type ACL struct {
	Contexts []string // nil — every bounded context
	// Stores are the bounded contexts with main stores of their own
	// (compiler plan 0050): a source unit ran the reactions of its own
	// store's contexts, and this consumer runs the others', a unit of work
	// per target store.
	Stores map[string]string
	// Place is the store of a context now, when contexts move between
	// stores (C5); nil — Stores'.
	Place   func(cx string) string
	Catalog kind.Catalog
	// Run runs the reactions to an event (kernel.Kernel.Deliver).
	Run func(ctx context.Context, tenant port.Tenant, a *reasonr.Arena, t reasonr.TypeRef, id reasonr.Value,
		ev reasonr.MethodRef, args reasonr.Record, key string) (*kind.CommandResult, error)
}

func (c *ACL) Name() string { return "acl:" + strings.Join(c.Contexts, ",") }

func (c *ACL) Deliver(ctx context.Context, u *kind.CommittedUnit, only int, bury func(int, string) error) error {
	if len(u.Entities) == 0 || u.Contexts == nil {
		return nil // a process of every bounded context ran the unit: the reactions are already in it
	}
	if len(c.Stores) > 0 || c.Place != nil {
		return c.deliverByStore(ctx, u, only, bury)
	}
	s, err := c.Catalog.Schema(u.Tenant)
	if deleted(err) {
		return nil
	}
	if err != nil {
		return err
	}
	item := -1
	for _, ee := range u.Entities {
		ti := s.Type(ee.Type)
		for _, ev := range ee.Events {
			item++
			if only >= 0 && item != only || ti == nil || int(ev.Name) >= len(ti.Methods) || !c.receives(ti.Methods[ev.Name].ACL, u.Contexts) {
				continue
			}
			key := fmt.Sprintf("acl/%s/%d/%d", c.Name(), u.Position, item)
			res, err := c.Run(ctx, u.Tenant, u.Arena, ee.Type, ee.ID, ev.Name, ev.Args, key)
			if err != nil {
				return err
			}
			if res == nil {
				continue
			}
			if len(res.Errors) > 0 {
				reason := fmt.Sprintf("the ACL reaction to %s.%s is rejected: %s", ti.Name, ti.Methods[ev.Name].Name, res.Errors[0].Name)
				if err := bury(item, reason); err != nil {
					res.Release()
					return err
				}
			}
			res.Release()
		}
	}
	return nil
}

// receives reports whether, among the bounded contexts whose ACLs react to
// the event (reactors), there is one of this process whose reactions the
// unit's process did not run (done).
func (c *ACL) receives(reactors, done []string) bool {
	for _, r := range reactors {
		if slices.Contains(c.Contexts, r) && !slices.Contains(done, r) {
			return true
		}
	}
	return false
}

// deliverByStore delivers an event to the reactions the source unit did
// not run, grouped by the main store of their bounded context: each group
// in its own unit of work, with its own retry key (compiler plan 0050).
func (c *ACL) deliverByStore(ctx context.Context, u *kind.CommittedUnit, only int, bury func(int, string) error) error {
	s, err := c.Catalog.Schema(u.Tenant)
	if deleted(err) {
		return nil
	}
	if err != nil {
		return err
	}
	item := -1
	for _, ee := range u.Entities {
		ti := s.Type(ee.Type)
		for _, ev := range ee.Events {
			item++
			if only >= 0 && item != only || ti == nil || int(ev.Name) >= len(ti.Methods) {
				continue
			}
			groups := map[string]string{} // target store → a context of it
			var order []string
			for _, r := range ti.Methods[ev.Name].ACL {
				if c.Contexts != nil && !slices.Contains(c.Contexts, r) || slices.Contains(u.Contexts, r) {
					continue
				}
				store := c.Stores[r]
				if c.Place != nil {
					store = c.Place(r)
				}
				if _, ok := groups[store]; !ok {
					groups[store] = r
					order = append(order, store)
				}
			}
			for _, store := range order {
				key := fmt.Sprintf("acl/%s/%d/%d/%s", c.Name(), u.Position, item, store)
				res, err := c.Run(kind.WithContext(ctx, groups[store]), u.Tenant, u.Arena, ee.Type, ee.ID, ev.Name, ev.Args, key)
				if err != nil {
					return err
				}
				if res == nil {
					continue
				}
				if len(res.Errors) > 0 {
					reason := fmt.Sprintf("the ACL reaction to %s.%s is rejected: %s", ti.Name, ti.Methods[ev.Name].Name, res.Errors[0].Name)
					if err := bury(item, reason); err != nil {
						res.Release()
						return err
					}
				}
				res.Release()
			}
		}
	}
	return nil
}
