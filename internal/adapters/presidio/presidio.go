// Package presidio is the recognizer of personal data in free text over
// Microsoft Presidio's analyzer (compiler plan 0054): a service in the
// deployment's perimeter (presidio-analyzer), POST /analyze with the
// text, its language and the entities; its rules, checksums, context words
// and NER find what nobody marked.
package presidio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/egress"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
)

// Entities are Presidio's entities of each kind of the policy.
var Entities = map[string][]string{
	"phone":    {"PHONE_NUMBER"},
	"email":    {"EMAIL_ADDRESS"},
	"card":     {"CREDIT_CARD"},
	"iban":     {"IBAN_CODE"},
	"person":   {"PERSON"},
	"location": {"LOCATION"},
	"document": {"US_PASSPORT", "US_DRIVER_LICENSE", "US_SSN", "UK_NHS", "IT_PASSPORT", "IT_IDENTITY_CARD", "ES_NIF", "IN_PASSPORT", "AU_TFN"},
	"ip":       {"IP_ADDRESS"},
	"crypto":   {"CRYPTO"},
	"url":      {"URL"},
	"date":     {"DATE_TIME"},
}

// Recognizer calls an analyzer.
type Recognizer struct {
	URL    string // the analyzer's address: http://presidio:3000
	Client *http.Client
	// Languages are those the analyzer has NLP models of; a text in
	// another is analyzed as the first one's (English by default).
	Languages []string
}

var _ ports.PIIRecognizer = (*Recognizer)(nil)

type finding struct {
	Entity string  `json:"entity_type"`
	Start  int     `json:"start"`
	End    int     `json:"end"`
	Score  float64 `json:"score"`
}

// Analyze asks the analyzer for the findings of the kinds; their offsets,
// in code points, become the text's byte offsets.
func (r *Recognizer) Analyze(ctx context.Context, text, lang string, kinds []string) ([]ports.PIIFinding, error) {
	kindOf := map[string]string{}
	var entities []string
	for _, k := range kinds {
		for _, e := range Entities[k] {
			kindOf[e] = k
			entities = append(entities, e)
		}
	}
	if len(entities) == 0 {
		return nil, nil
	}
	lang = r.language(lang)
	body, _ := json.Marshal(map[string]any{"text": text, "language": lang, "entities": entities})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(r.URL, "/")+"/analyze", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("presidio: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("presidio: HTTP %d %s", resp.StatusCode, bytes.TrimSpace(raw))
	}
	var found []finding
	if err := json.Unmarshal(raw, &found); err != nil {
		return nil, fmt.Errorf("presidio: %w", err)
	}
	out := make([]ports.PIIFinding, 0, len(found))
	for _, f := range found {
		k := kindOf[f.Entity]
		if k == "" {
			continue
		}
		at := egress.RuneToByte(text, f.Start, f.End)
		out = append(out, ports.PIIFinding{Kind: k, Start: at[0], End: at[1], Score: f.Score})
	}
	return out, nil
}

func (r *Recognizer) language(lang string) string {
	base, _, _ := strings.Cut(strings.ToLower(lang), "-")
	langs := r.Languages
	if len(langs) == 0 {
		langs = []string{"en"}
	}
	for _, l := range langs {
		if l == base {
			return l
		}
	}
	return langs[0]
}
