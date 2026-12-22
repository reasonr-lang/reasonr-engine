package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/livehub"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Live are the settings of live queries (ingress[].live).
type Live = livehub.Options

// live serves a query as a server-sent event stream: event result with
// the result's JSON, event error with business errors.
func (s *Server) live(w http.ResponseWriter, r *http.Request, tenant port.Tenant, caller reasonr.Caller, ca *reasonr.Arena, sc *reasonr.Schema,
	ti *reasonr.TypeInfo, mi *reasonr.MethodInfo, argsJSON []byte) {
	rc := http.NewResponseController(w) // through the middleware's writer
	if s.lives == nil {
		http.Error(w, "live queries are not served: no change feed", http.StatusNotImplemented)
		return
	}
	fl := livehub.Flusher{RC: rc}
	_ = rc.SetWriteDeadline(time.Time{}) // a stream outlives the server's write timeout
	// A shared rerun outlives this request: the caller's subject moves to
	// an arena of its own.
	own := reasonr.NewArena()
	subject := ""
	if caller.Subject.Ref.Len > 0 && caller.Subject.Kind != reasonr.KindRecord {
		subject = ca.Text(caller.Subject)
	}
	caller.Subject = own.Copy(ca, caller.Subject)
	codec := s.codecIn(sc, tenant)
	run := func(ctx context.Context, after port.Position) ([]byte, error) {
		a := reasonr.GetArena()
		defer reasonr.PutArena(a)
		args, err := codec.DecodeArgs(a, mi.Params, argsJSON)
		if err != nil {
			return nil, err
		}
		out, err := s.x.Query(ctx, &kind.QueryRequest{Tenant: tenant, After: after, Schema: sc,
			Call: reasonr.QueryCall{Type: ti.Ref, Query: mi.Ref, Args: args, Arena: a, Caller: caller}})
		if err != nil {
			return nil, err
		}
		defer out.Release()
		if len(out.Errors) > 0 {
			b := []byte("event: error\ndata: ")
			for i, be := range out.Errors {
				if i > 0 {
					b = append(b, ',')
				}
				if b, err = AppendError(b, codec, out.Arena, be); err != nil {
					return nil, err
				}
			}
			return append(b, "\n\n"...), nil
		}
		b, err := codec.Append([]byte("event: result\ndata: "), out.Arena, *mi.Result, out.Result)
		if err != nil {
			return nil, err
		}
		return append(b, "\n\n"...), nil
	}
	key := livehub.Key{Tenant: tenant, Query: ti.Name + "." + mi.Name, Args: string(argsJSON), Caller: livehub.CallerKey(caller) + "/" + subject}
	first := s.lives.Last(key)
	if first == nil {
		var err error
		if first, err = run(r.Context(), 0); err != nil {
			s.fail(w, r, nil, err)
			return
		}
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(first)
	fl.Flush()
	s.lives.Follow()
	q, ch, poll := s.lives.Join(key, mi.Reads, run, first)
	heart := time.NewTicker(s.lives.Opts().Heartbeat)
	defer heart.Stop()
	var tick <-chan time.Time
	if poll {
		t := time.NewTicker(s.lives.Opts().Poll)
		defer t.Stop()
		tick = t.C
	} else {
		defer s.lives.Leave(q, ch)
	}
	last := first
	// send writes a result, or with ?diffs=rows its patch from the last
	// one this subscriber got (rowdiff.go).
	rowField, page, rows := livehub.RowKey(sc, mi)
	diffs := rows && r.URL.Query().Get("diffs") == "rows"
	send := func(b []byte) bool {
		out := b
		if diffs {
			if prev, next := livehub.ResultData(last), livehub.ResultData(b); prev != nil && next != nil {
				if p, ok := livehub.RowPatch(prev, next, rowField, page); ok {
					out = p
				}
			}
		}
		last = b
		if _, err := w.Write(out); err != nil {
			return false
		}
		fl.Flush()
		return true
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			if !send(b) {
				return
			}
		case <-tick:
			b, err := run(r.Context(), 0)
			if err == nil && !bytes.Equal(b, last) && !send(b) {
				return
			}
		case <-heart.C:
			if _, err := w.Write([]byte(": keep\n\n")); err != nil {
				return
			}
			fl.Flush()
		}
	}
}
