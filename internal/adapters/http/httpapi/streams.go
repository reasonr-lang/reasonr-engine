package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/streams"
)

// Streams of external systems (compiler plan 0065): the system posts text
// for a record's subscribers,
//
//	POST /api/_streams/{System}/{stream}
//	{"key": <the stream's parameter in canonical JSON>, "text": "…"}
//
// with its token (the system's role). The engine checks the key, passes the
// text to the record's subscribers (GET /app/{app}/_streams/…) and answers
// 202 with how many got it; it stores nothing.

// streamBody is a chunk a system posts.
type streamBody struct {
	Key  json.RawMessage `json:"key"`
	Text string          `json:"text"`
}

// StreamOf returns an external system's stream by the names of a path:
// nil when the system has no such stream.
func StreamOf(sc *reasonr.Schema, system, name string) (*reasonr.TypeInfo, *reasonr.MethodInfo) {
	// By its full name or, as the integrations contract and the requests'
	// paths name it, its short one (/requests/Llm/complete); in test mode
	// the name may also be its fake's, which is not the system.
	for i := range sc.Types {
		ti := &sc.Types[i]
		if ti.Kind != reasonr.TypeExternal || ti.Name != system && ti.Short() != system {
			continue
		}
		if mi := ti.Method(name); mi != nil && mi.TextStream && len(mi.Params) == 1 {
			return ti, mi
		}
	}
	return nil, nil
}

// StreamKey is a chunk's key in the hub: the key's canonical JSON as the
// codec writes it, so the system's and the subscriber's spellings meet.
func StreamKey(c interface {
	Decode(*reasonr.Arena, reasonr.Type, []byte) (reasonr.Value, error)
	Append([]byte, *reasonr.Arena, reasonr.Type, reasonr.Value) ([]byte, error)
}, a *reasonr.Arena, mi *reasonr.MethodInfo, raw []byte) (string, error) {
	v, err := c.Decode(a, mi.Params[0].Type, raw)
	if err != nil {
		return "", err
	}
	out, err := c.Append(nil, a, mi.Params[0].Type, v)
	return string(out), err
}

func (s *Server) streamPost(w http.ResponseWriter, r *http.Request, c *call) {
	a := reasonr.GetArena()
	defer reasonr.PutArena(a)
	tenant, caller, sc, ok := s.authenticate(w, r, c, a, false)
	if !ok {
		return
	}
	ti, mi := StreamOf(sc, r.PathValue("system"), r.PathValue("stream"))
	if mi == nil {
		http.NotFound(w, r)
		return
	}
	c.method = ti.Name + "." + mi.Name
	if ti.Role == "" || !slices.Contains(caller.Roles, sc.Role(ti.Role)) {
		http.Error(w, "a stream is posted by its system: role "+ti.Role, http.StatusForbidden)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.opts.MaxBody))
	if err != nil {
		http.Error(w, "request body: "+err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	var body streamBody
	if err := json.Unmarshal(data, &body); err != nil || len(body.Key) == 0 {
		invalid(w, "key", "required")
		return
	}
	key, err := StreamKey(s.codec(sc), a, mi, body.Key)
	if err != nil {
		invalidFrom(w, err, "key")
		return
	}
	n := s.deps.Streams.Publish(streams.Key{Tenant: tenant, Stream: ti.Name + "." + mi.Name, ID: key}, body.Text)
	out, _ := json.Marshal(map[string]int{"subscribers": n})
	writeJSON(w, http.StatusAccepted, out)
}
