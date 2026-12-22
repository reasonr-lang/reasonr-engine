package host

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/bus"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The ACL reactions to the events of bounded contexts in other processes
// (contexts.<C>.bus: true, compiler plan 0050, C2): their stores are not
// reached from here, so their events come from the bus, which every
// process publishes its events to. A consumer group per process's contexts
// reads the topics of the events this process's contexts react to, and an
// event runs its reactions in a unit of work per target store, with the
// retry key of its CloudEvents id: delivered at least once, applied once.

// aclTopics are the topics of the remote contexts' events this process's
// contexts react to, every tenant's.
func (e *Engine) aclTopics(template string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range e.Programs.Tenants() {
		s, err := e.Programs.Schema(t)
		if err != nil {
			continue
		}
		for i := range s.Types {
			ti := &s.Types[i]
			cx, _, ok := strings.Cut(ti.Name, ".")
			if !ok || !slices.Contains(e.remote, cx) {
				continue
			}
			for j := range ti.Methods {
				if mi := &ti.Methods[j]; mi.Kind == reasonr.MethodEvent && len(e.reactors(mi.ACL)) > 0 {
					if topic := bus.Topic(template, port.MessageEvent, t, ti.Name); !seen[topic] {
						seen[topic] = true
						out = append(out, topic)
					}
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// reactors are the contexts among reactors this process serves.
func (e *Engine) reactors(reactors []string) []string {
	var out []string
	for _, r := range reactors {
		if e.served == nil || slices.Contains(e.served, r) {
			out = append(out, r)
		}
	}
	return out
}

// receiveACL reads the remote contexts' events from the bus until ctx is
// done and runs this process's reactions to them.
func (e *Engine) receiveACL(ctx context.Context, k kind.Kernel) error {
	// The topics the events are published to: by the bus's template, else
	// the default one (bus.Prepare).
	topics := e.aclTopics(cmp.Or(e.busTemplate, bus.DefaultTopic))
	if len(topics) == 0 {
		return nil
	}
	group := "reasonr-acl-" + strings.Join(e.served, "-")
	e.Log.Info("the ACL reactions to other processes' events, from the bus", "topics", len(topics), "group", group)
	return e.busIn.Subscribe(ctx, group, topics, func(ctx context.Context, m *port.Message, id string) error {
		return e.deliverMessage(ctx, k, m, id)
	})
}

// deliverMessage runs this process's ACL reactions to an event from the
// bus: a unit of work per target store, its retry key the event's id.
func (e *Engine) deliverMessage(ctx context.Context, k kind.Kernel, m *port.Message, id string) error {
	if m.Kind != port.MessageEvent || id == "" {
		return nil
	}
	if m.ContentType != "" && m.ContentType != "application/json" {
		return fmt.Errorf("bus: event %s.%s in %s: the ACL reads canonical JSON (bus.codec: json)", m.Type, m.Name, m.ContentType)
	}
	s, err := e.Programs.Schema(m.Tenant)
	if err != nil {
		return nil // a tenant this process does not have
	}
	ti := s.Lookup(m.Type)
	if ti == nil {
		return nil
	}
	mi := ti.Method(m.Name)
	if mi == nil || mi.Kind != reasonr.MethodEvent {
		return nil
	}
	targets := e.reactors(mi.ACL)
	if len(targets) == 0 {
		return nil
	}
	a := reasonr.NewArena()
	c := codecs.JSONOf(s, codecs.Options{})
	subject := []byte(m.Subject)
	if !json.Valid(subject) {
		subject, _ = json.Marshal(m.Subject) // a string id goes without its quotes
	}
	idv, err := c.Decode(a, storekit.IDType(ti.Ref), subject)
	if err != nil {
		return fmt.Errorf("bus: the subject of %s: %w", id, err)
	}
	args, err := c.DecodeArgs(a, mi.Params, m.Data)
	if err != nil {
		return fmt.Errorf("bus: the arguments of %s: %w", id, err)
	}
	if err := e.openSealed(ctx, s, ti, mi, m, a, args.Value()); err != nil {
		return fmt.Errorf("bus: the personal values of %s: %w", id, err)
	}
	groups := map[string]string{} // target store → a context of it
	var order []string
	for _, r := range targets {
		store := e.placeOf(r)
		if _, ok := groups[store]; !ok {
			groups[store] = r
			order = append(order, store)
		}
	}
	for _, store := range order {
		res, err := k.Deliver(kind.WithContext(ctx, groups[store]), m.Tenant, a, ti.Ref, idv, mi.Ref, args, "bus/"+id+"/"+store)
		if err != nil {
			return err
		}
		if res == nil {
			continue
		}
		if len(res.Errors) > 0 {
			e.Log.Error("an ACL reaction to an event from the bus is rejected", "event", m.Type+"."+m.Name, "id", id, "error", res.Errors[0].Name)
		}
		res.Release()
	}
	return nil
}

// placeOf is the name of a bounded context's main store now: where it moved
// to, else contexts.<C>.main ("" — the default store's, without a router).
func (e *Engine) placeOf(cx string) string {
	if e.contexts != nil {
		return e.contexts.Place(cx)
	}
	return e.contextMain[cx]
}

// contextPlace is placeOf when contexts move between stores; nil — the
// configuration names them (kernel.Config.ContextPlace).
func (e *Engine) contextPlace() func(string) string {
	if e.contexts == nil {
		return nil
	}
	return e.contexts.Place
}

// openSealed puts into args the personal values the event carries
// (bus.SealedAttribute) with its envelope's keys, unwrapped by the KMS;
// without them, or without this process's keys, they stay none.
func (e *Engine) openSealed(ctx context.Context, s *reasonr.Schema, ti *reasonr.TypeInfo, mi *reasonr.MethodInfo, m *port.Message, a *reasonr.Arena, args reasonr.Value) error {
	sl, ok, err := bus.SealedOf(m)
	if err != nil || !ok || e.keyring == nil {
		return err
	}
	u, err := e.keyring.Unsealer(ctx, m.Tenant, sl.Envelope)
	if err != nil {
		return err
	}
	ss, err := storekit.DecodeSealed(mi.Params, sl.Values)
	if err != nil {
		return err
	}
	c, _ := e.cryptos.Load(s)
	if c == nil {
		c, _ = e.cryptos.LoadOrStore(s, storekit.NewCrypto(s))
	}
	return c.(*storekit.Crypto).Open(ctx, u, a, ti.Name+"."+mi.Name, mi.Params, args, ss)
}
