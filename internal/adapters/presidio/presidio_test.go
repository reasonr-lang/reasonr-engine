package presidio

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// TestAnalyze: the kinds go as Presidio's entities, the findings come back
// as byte offsets of the text (Presidio's are code points).
func TestAnalyze(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		// "Rückruf für Jürgen: +1 512 555 0101" — the phone at code points 20..35.
		_, _ = w.Write([]byte(`[{"entity_type":"PHONE_NUMBER","start":20,"end":35,"score":0.75},{"entity_type":"URL","start":0,"end":3,"score":0.9}]`))
	}))
	defer srv.Close()
	r := &Recognizer{URL: srv.URL, Languages: []string{"en", "de"}}
	text := "Rückruf für Jürgen: +1 512 555 0101"
	found, err := r.Analyze(context.Background(), text, "fr", []string{"phone", "card"})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || text[found[0].Start:found[0].End] != "+1 512 555 0101" || found[0].Kind != "phone" {
		t.Fatalf("found %+v", found)
	}
	ents, _ := got["entities"].([]any)
	if got["language"] != "en" || len(ents) != 2 || ents[0] != "PHONE_NUMBER" || ents[1] != "CREDIT_CARD" {
		t.Errorf("the request %v", got)
	}
}

// TestPresidio runs against a real analyzer (REASONR_TEST_PRESIDIO=http://localhost:5002).
func TestPresidio(t *testing.T) {
	url := os.Getenv("REASONR_TEST_PRESIDIO")
	if url == "" {
		t.Skip("REASONR_TEST_PRESIDIO is not set")
	}
	r := &Recognizer{URL: url}
	text := "Pick up Maria Lopez at 8500 N Lamar Blvd, call +1 512-555-0101, card 4111 1111 1111 1111"
	found, err := r.Analyze(context.Background(), text, "en", []string{"phone", "card", "person"})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, f := range found {
		kinds[f.Kind] = text[f.Start:f.End]
	}
	if !strings.Contains(kinds["card"], "4111") || !strings.Contains(kinds["phone"], "555") || !strings.Contains(kinds["person"], "Maria") {
		t.Errorf("found %v", kinds)
	}
}
