package kernel

import (
	"context"
	"errors"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
)

// external answers a query of an external system that a layout binds
// (compiler plan 0026), such as the suggestions of a SuggestInput: the app
// API passes it here only for a binding of the caller's screen. The answer
// comes from the system's integration; a failure is the business error
// unavailable(system), as for an external query in a model query.
func (k *Kernel) external(ctx context.Context, req *kind.QueryRequest, s *reasonr.Schema, ti *reasonr.TypeInfo) (*reasonr.QueryOutcome, error) {
	call := req.Call
	if call.Caller.Kind != reasonr.CallerUser {
		return nil, errors.New("kernel: an external query is answered for a user of an app")
	}
	out := reasonr.NewQueryOutcome(reasonr.GetArena())
	a := out.Arena
	args := a.Copy(call.Arena, call.Args.Value()).Record()
	if k.cfg.External == nil {
		out.SetErrors([]reasonr.BusinessError{{Name: "unavailable", Args: a.Record(0, a.String(ti.Name))}})
		return out, nil
	}
	v, err := k.cfg.External.ExternalQuery(ctx, req.Tenant, s, a, call.Type, call.Query, args)
	if err != nil {
		k.log.Warn("an external query failed", "tenant", string(req.Tenant), "system", ti.Name, "error", err)
		out.SetErrors([]reasonr.BusinessError{{Name: "unavailable", Args: a.Record(0, a.String(ti.Name))}})
		return out, nil
	}
	out.Result = v
	return out, nil
}
