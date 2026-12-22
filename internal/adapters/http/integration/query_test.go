package integration

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestQuery: an external query is a POST to /queries/{System}/{query} with
// the arguments; the answer is decoded by the result type, and an answer of
// another type or status is an error (compiler plan 0026).
func TestQuery(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("externals"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := m.Schema()
	geo := s.Lookup("Geocoder")
	q := geo.Method("suggest")
	answer := `[{"label":"6th St, Austin","lat":"30.27","lon":"-97.74"}]`
	var got struct {
		path string
		body map[string]any
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got.body)
		if strings.Contains(string(b), "bad") {
			_, _ = io.WriteString(w, `{"not":"a list"}`)
			return
		}
		if strings.Contains(string(b), "down") {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	h := &HTTP{URL: srv.URL}
	a := reasonr.NewArena()
	call := func(text string) (reasonr.Value, error) {
		return h.Query(context.Background(), port.DefaultTenant, s, a, geo.Ref, q.Ref, a.Record(0, a.String(text)))
	}
	v, err := call("6th")
	if err != nil {
		t.Fatal(err)
	}
	if got.path != "/queries/Geocoder/suggest" || got.body["text"] != "6th" {
		t.Fatalf("the call: %s %v", got.path, got.body)
	}
	if n := len(a.Elems(v)); n != 1 {
		t.Fatalf("%d places, want 1", n)
	}
	if _, err := call("bad"); err == nil {
		t.Error("an answer of another type is accepted")
	}
	if _, err := call("down"); err == nil {
		t.Error("HTTP 502 is accepted")
	}
}
