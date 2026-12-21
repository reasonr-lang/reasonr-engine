package egress

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/ports"
)

const model = `role dispatcher

actor Rider
  id uuid
  name string
  @sensitive phone string?
  @freetext note string?

  @create
  @mcp(hidden)
  command(dispatcher) Add(riderName string, @sensitive riderPhone string?, @freetext riderNote string?)
    added(withName: riderName, withPhone: riderPhone, withNote: riderNote)

  event added(withName string, @sensitive withPhone string?, withNote string?)
    name = withName
    phone = withPhone
    note = withNote

  query(dispatcher) Cards(pageReq PageRequest) page<RiderCard>
    return [Rider].page(pageReq).select(RiderCard(name: name, phone: phone, note: note))

value RiderCard
  name string
  @sensitive phone string?
  @freetext(patterns: ["BK-[0-9]{{6}}"]) note string?
`

// cards is a recognizer that finds a card number and a person.
type cards struct{ down bool }

func (c cards) Analyze(_ context.Context, text, _ string, kinds []string) ([]ports.PIIFinding, error) {
	if c.down {
		return nil, errors.New("down")
	}
	var out []ports.PIIFinding
	if i := strings.Index(text, "4111 1111 1111 1111"); i >= 0 {
		out = append(out, ports.PIIFinding{Kind: "card", Start: i, End: i + 19, Score: 0.9})
	}
	if i := strings.Index(text, "Emma"); i >= 0 {
		out = append(out, ports.PIIFinding{Kind: "person", Start: i, End: i + 4, Score: 0.4})
	}
	return out, nil
}

func schema(t *testing.T) *reasonr.Schema {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "m.rr"), []byte(model), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := reasonr.Build(dir, reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	return m.Schema()
}

func pageOf(sc *reasonr.Schema, t *testing.T) reasonr.Type {
	for i := range sc.Types {
		for _, m := range sc.Types[i].Methods {
			if m.Name == "Cards" && m.Result != nil {
				return *m.Result
			}
		}
	}
	t.Fatal("no Cards")
	return reasonr.Type{}
}

func TestMaskAndRehydrate(t *testing.T) {
	sc := schema(t)
	var log bytes.Buffer
	counted := map[string]int{}
	g := &Guard{Recognizer: cards{}, Threshold: 0.5, Log: slog.New(slog.NewTextHandler(&log, nil)), Count: func(via, kind string, n int) { counted[kind] += n }}
	s := g.Session("assistant", "default", "en")
	raw := []byte(`{"items":[{"name":"Maria Lopez","phone":"+15125550101","note":"card 4111 1111 1111 1111, booking BK-123456, for Emma"},{"name":"Ann","phone":"+15125550101","note":null}],"next":null}`)
	out, err := s.Value(context.Background(), sc, pageOf(sc, t), raw)
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	for _, leak := range []string{"+15125550101", "4111", "BK-123456"} {
		if strings.Contains(text, leak) {
			t.Errorf("%s leaks: %s", leak, text)
		}
	}
	if !strings.Contains(text, "⟨RiderCard.phone#1⟩") || strings.Count(text, "⟨RiderCard.phone#1⟩") != 2 || !strings.Contains(text, "⟨card#") || !strings.Contains(text, "Emma") || !strings.Contains(text, "Maria Lopez") {
		t.Errorf("masked: %s", text)
	}
	// The question typed by the person: the phone read before is masked in it.
	q, err := s.Text(context.Background(), "Call +15125550101 about card 4111 1111 1111 1111", nil)
	if err != nil || strings.Contains(q, "555") || strings.Contains(q, "4111") {
		t.Errorf("the question: %q %v", q, err)
	}
	if back := s.Rehydrate("I will call ⟨RiderCard.phone#1⟩."); back != "I will call +15125550101." {
		t.Errorf("rehydrated: %q", back)
	}
	if args := string(s.RehydrateJSON([]byte(`{"phone":"⟨RiderCard.phone#1⟩","n":2}`))); !strings.Contains(args, `"+15125550101"`) {
		t.Errorf("the arguments: %s", args)
	}
	s.Close()
	s.Close()
	rec := log.String()
	if strings.Count(rec, "msg=egress") != 1 || !strings.Contains(rec, "RiderCard.phone=") || !strings.Contains(rec, "card=") || strings.Contains(rec, "555") {
		t.Errorf("the record: %s", rec)
	}
	if counted["RiderCard.phone"] != 3 || counted["pattern"] != 1 { // two read, one typed again
		t.Errorf("counted %v", counted)
	}
}

func TestBlockAndUnscanned(t *testing.T) {
	sc := schema(t)
	raw := []byte(`{"items":[{"name":"Maria","phone":null,"note":"card 4111 1111 1111 1111"}],"next":null}`)
	block := &Guard{Mode: Block, Kinds: []string{"card"}, Recognizer: cards{}}
	_, err := block.Session("assistant", "default", "en").Value(context.Background(), sc, pageOf(sc, t), raw)
	var b *Blocked
	if !errors.As(err, &b) || b.Kind != "card" {
		t.Errorf("blocked: %v", err)
	}
	// The recognizer is down: the free text is never sent as it is.
	down := &Guard{Recognizer: cards{down: true}}
	out, err := down.Session("mcp", "default", "en").Value(context.Background(), sc, pageOf(sc, t), raw)
	if err != nil || strings.Contains(string(out), "4111") || !strings.Contains(string(out), unscanned) {
		t.Errorf("unscanned: %s %v", out, err)
	}
	if _, err := (&Guard{Mode: Block}).Session("mcp", "default", "en").Text(context.Background(), "anything", nil); err == nil {
		t.Error("block without a recognizer sends text")
	}
	allow := &Guard{Mode: Allow}
	if out, _ := allow.Session("mcp", "default", "en").Value(context.Background(), sc, pageOf(sc, t), raw); string(out) != string(raw) {
		t.Errorf("allow: %s", out)
	}
	if got := RuneToByte("aüb", 0, 1, 2, 3); got[0] != 0 || got[1] != 1 || got[2] != 3 || got[3] != 4 {
		t.Errorf("runes %v", got)
	}
}
