package appapi

import (
	"encoding/json"
	"net/http"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/livehub"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/streams"
)

// Streams (compiler plan 0065): GET /app/{app}/_streams/{System}/{stream}
// ?key=<canonical JSON> with Accept: text/event-stream subscribes a
// primitive (StreamText) to the text an external system sends for a
// record:
//
//	event: text
//	data: {"text":"Hel"}
//
// A subscriber is admitted when the caller may call the stream's reads
// query with the key and gets no error — the record's own access and
// scopes. The chunks come from when it subscribes; nothing is stored.

// streamWatch serves a subscription.
func (s *Server) streamWatch(w http.ResponseWriter, r *http.Request, q *req) {
	ti, mi := httpapi.StreamOf(q.sc, r.PathValue("system"), r.PathValue("stream"))
	if mi == nil || s.streams == nil {
		http.NotFound(w, r)
		return
	}
	raw := []byte(r.URL.Query().Get("key"))
	if len(raw) == 0 {
		writeJSON(w, http.StatusUnprocessableEntity, invalidBody("key", "required"))
		return
	}
	key, err := httpapi.StreamKey(q.codec, q.a, mi, raw)
	if err != nil {
		path, rule := httpapi.ErrorPath(err)
		if path == "" {
			path = "key"
		}
		writeJSON(w, http.StatusUnprocessableEntity, invalidBody(path, rule))
		return
	}
	if !s.mayRead(w, r, q, mi, []byte(key)) {
		return
	}
	ch, end := s.streams.Subscribe(streams.Key{Tenant: q.tenant, Stream: ti.Name + "." + mi.Name, ID: key})
	defer end()
	rc := http.NewResponseController(w)
	fl := livehub.Flusher{RC: rc}
	_ = rc.SetWriteDeadline(time.Time{}) // a stream outlives the server's write timeout
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(": subscribed\n\n"))
	fl.Flush()
	heart := time.NewTicker(15 * time.Second)
	defer heart.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case text, open := <-ch:
			if !open {
				return
			}
			data, _ := json.Marshal(map[string]string{"text": text})
			if _, err := w.Write(sse("text", data)); err != nil {
				return
			}
			fl.Flush()
		case <-heart.C:
			if _, err := w.Write([]byte(": keep\n\n")); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// mayRead runs the stream's reads query with the key as the caller: an
// error, a business error included, refuses the subscription as the query
// would answer it.
func (s *Server) mayRead(w http.ResponseWriter, r *http.Request, q *req, mi *reasonr.MethodInfo, key []byte) bool {
	rt := q.sc.Lookup(mi.ReadsType)
	var rm *reasonr.MethodInfo
	if rt != nil {
		rm = rt.Method(mi.ReadsQuery)
	}
	if rm == nil || len(rm.Params) != 1 {
		http.NotFound(w, r)
		return false
	}
	body, _ := json.Marshal(map[string]json.RawMessage{rm.Params[0].Name: key})
	args, err := q.codec.DecodeArgs(q.a, rm.Params, body)
	if err != nil {
		s.fail(w, r, err)
		return false
	}
	out, err := s.x.Query(r.Context(), &kind.QueryRequest{Tenant: q.tenant, Schema: q.sc,
		Call: reasonr.QueryCall{Type: rt.Ref, Query: rm.Ref, Args: args, Arena: q.a, Caller: q.caller}})
	if err != nil {
		s.fail(w, r, err)
		return false
	}
	defer out.Release()
	if len(out.Errors) > 0 {
		s.rejected(w, r, q, out.Arena, out.Errors, httpapi.ErrorStatus(out.Errors))
		return false
	}
	return true
}
