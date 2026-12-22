package kernel

import (
	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
)

// The call journal (compiler plan 0051, G1): a unit of work keeps the call
// that made it beside its events — the command, the fired timer or the
// event an ACL reacted to, its arguments with prepare's values, the caller,
// the clock, the identifiers it issued and the program's hash — so that a
// replay runs it again (reasonrd replay). The outbox carries it, sealed as
// the events are; the event store keeps it.

// callerKinds name the kinds of callers in the journal.
var callerKinds = map[reasonr.CallerKind]string{
	reasonr.CallerUser: "user", reasonr.CallerTimer: "timer", reasonr.CallerMigration: "migration",
	reasonr.CallerTest: "test", reasonr.CallerFake: "fake",
}

// CallerKind is a caller kind by its journal's name.
func CallerKind(name string) reasonr.CallerKind {
	for k, n := range callerKinds {
		if n == name {
			return k
		}
	}
	return reasonr.CallerUser
}

// journal is the call of a unit of work for the journal; nil when the
// journal is off.
func (k *Kernel) journal(interp reasonr.Interpreter, call reasonr.CommandCall, key string, fired reasonr.Value, issued *idLog) *kind.UnitCall {
	if !k.cfg.JournalCalls {
		return nil
	}
	s := interp.Schema()
	uc := &kind.UnitCall{Kind: kind.CallCommand, Entity: call.Entity, ID: call.ID, Method: call.Command, Args: call.Args,
		Caller: By(s, call.Caller, call.Arena), CallerKind: callerKinds[call.Caller.Kind], Roles: call.Caller.Roles,
		Zone: call.Caller.Zone, Now: call.Now, Idempotency: key, Contexts: call.Contexts}
	switch {
	case fired.Kind != reasonr.KindNone:
		uc.Kind = kind.CallTimer
	case call.Event:
		uc.Kind = kind.CallReaction
	}
	for i := range s.Features {
		if call.Caller.Features.Has(i) {
			uc.Features = append(uc.Features, s.Features[i].Name)
		}
	}
	if issued != nil && len(issued.vals) > 0 {
		c := codecs.JSONOf(s, codecs.Options{})
		for i, v := range issued.vals {
			t := reasonr.Type{Kind: reasonr.KindID, Ref: issued.types[i]}
			if issued.types[i] == 0 {
				t = reasonr.Type{Kind: reasonr.KindTimerID}
			}
			b, err := c.Append(nil, call.Arena, t, v)
			if err != nil {
				return nil
			}
			uc.IDs = append(uc.IDs, string(b))
		}
	}
	if h, ok := interp.(interface{ ProgramHash() string }); ok {
		uc.Program = h.ProgramHash()
	}
	return uc
}
