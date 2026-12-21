package httpapi

import (
	"errors"
	"net/http"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/streamout"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// stream answers a query of stream<T> (compiler plan 0047) with its items
// as the store reads the groups (package streamout).
func (s *Server) stream(w http.ResponseWriter, r *http.Request, c *call, tenant port.Tenant, caller reasonr.Caller, a *reasonr.Arena,
	sc, schema *reasonr.Schema, ti *reasonr.TypeInfo, mi *reasonr.MethodInfo, args reasonr.Record, after port.Position) {
	row := sc.Type(mi.Result.Ref)
	if row == nil {
		http.NotFound(w, r)
		return
	}
	out, err := streamout.New(w, r, mi.Name, row, s.values(sc, nil, tenant))
	if errors.Is(err, streamout.ErrFormat) {
		invalid(w, "format", "enum")
		return
	}
	if err != nil {
		s.fail(w, r, c, err)
		return
	}
	res, err := s.x.Query(r.Context(), &kind.QueryRequest{Tenant: tenant, After: after, Schema: schema,
		Call: reasonr.QueryCall{Type: ti.Ref, Query: mi.Ref, Args: args, Arena: a, Caller: caller, Stream: out.Sink}})
	if res != nil {
		defer res.Release()
	}
	if err == nil && len(res.Errors) > 0 && !out.Started() {
		s.rejected(w, r, c, sc, res.Arena, res.Errors)
		return
	}
	if err != nil {
		if !out.Started() {
			s.failCommand(w, r, c, err)
			return
		}
		out.Fail(err)
		return
	}
	out.Close()
}
