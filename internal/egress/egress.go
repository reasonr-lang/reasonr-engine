// Package egress is the guard of what leaves the deployment for an
// external model (compiler plan 0054): the apps' assistant's prompts and
// an agent's tool results over MCP pass it. A value the model marks
// @sensitive becomes a stable placeholder (⟨Rider.phone#1⟩) kept in the
// conversation's session; free text (@freetext fields, what a person typed
// in the chat) is scanned by a local recognizer — Presidio's analyzer in
// the perimeter — and its findings replaced the same way (⟨phone#2⟩); the
// external model's answer is rehydrated before it reaches the person or a
// command. The policy masks (the default), blocks a call that would send
// what it forbids, or allows; each session's masking is recorded — the
// kinds and their counts, never the values.
package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Modes of a policy.
const (
	Mask  = "mask"
	Block = "block"
	Allow = "allow"
)

// DefaultKinds are the kinds a recognizer's findings are masked by.
var DefaultKinds = []string{"phone", "email", "card", "iban", "person", "location", "document", "ip"}

// Guard applies a policy to what goes to external models.
type Guard struct {
	// Mode is mask, block or allow; "" — mask.
	Mode string
	// Kinds are the recognized kinds the policy masks (or blocks); nil —
	// DefaultKinds.
	Kinds []string
	// Threshold is the score below which a finding is not masked.
	Threshold float64
	// Recognizer scans free text; nil — none: free text is never sent
	// unscanned, so it is replaced whole (mask) or the call refused (block).
	Recognizer ports.PIIRecognizer
	// Log is the record: each session's masking, never the values.
	Log *slog.Logger
	// Count counts the masked values by way and kind (a metric); nil — none.
	Count func(via, kind string, n int)

	mu       sync.Mutex
	sessions map[string]*Session
}

// Blocked is a call the policy refuses: what it would have sent.
type Blocked struct {
	Kind string // a recognized kind, or a marked field (Rider.phone)
}

func (b *Blocked) Error() string {
	return fmt.Sprintf("the policy forbids sending %s to an external model", b.Kind)
}

// Session is one conversation with an external model: its placeholders
// and what they stand for, its record.
type Session struct {
	g       *Guard
	via     string
	tenant  string
	lang    string
	mu      sync.Mutex
	values  map[string]string // placeholder → value
	back    map[string]string // value → placeholder
	seq     int
	masked  map[string]int // by kind or field
	unscan  int
	blocked string
	used    time.Time
}

func (g *Guard) mode() string {
	if g == nil || g.Mode == "" {
		return Mask
	}
	return g.Mode
}

// Session starts a conversation: via is the assistant or mcp.
func (g *Guard) Session(via string, tenant port.Tenant, lang string) *Session {
	return &Session{g: g, via: via, tenant: string(tenant), lang: lang, values: map[string]string{}, back: map[string]string{}, masked: map[string]int{}, used: time.Now()}
}

// Keep is the session of a key (an MCP session across its calls), made on
// first use; sessions unused for an hour go.
func (g *Guard) Keep(key, via string, tenant port.Tenant, lang string) *Session {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sessions == nil {
		g.sessions = map[string]*Session{}
	}
	now := time.Now()
	for k, s := range g.sessions {
		if now.Sub(s.used) > time.Hour {
			s.Close()
			delete(g.sessions, k)
		}
	}
	s := g.sessions[key]
	if s == nil {
		s = g.Session(via, tenant, lang)
		g.sessions[key] = s
	}
	s.used = now
	return s
}

// placeholder is the stand-in of a value of a kind, the same each time.
func (s *Session) placeholder(kind, value string) string {
	if p, ok := s.back[value]; ok {
		return p
	}
	s.seq++
	p := fmt.Sprintf("⟨%s#%d⟩", kind, s.seq)
	s.values[p], s.back[value] = value, p
	return p
}

// Allowed reports whether the policy lets everything through.
func (s *Session) Allowed() bool { return s.g.mode() == Allow }

// Value masks a value of a type in canonical JSON: its sensitive fields'
// values become placeholders, its free text is scanned. carry are the
// fields (Type.field) the compiler knows carry sensitive data in this
// value though their type does not mark them: a query's answer's
// (MethodInfo.SensitiveResult).
func (s *Session) Value(ctx context.Context, sc *reasonr.Schema, t reasonr.Type, raw []byte, carry ...string) ([]byte, error) {
	return s.Answer(ctx, sc, t, raw, carry, nil)
}

// Answer is Value with the fields known to carry free text too (a query's
// FreeTextResult): scanned as @freetext fields are.
func (s *Session) Answer(ctx context.Context, sc *reasonr.Schema, t reasonr.Type, raw []byte, carry, text []string) ([]byte, error) {
	if s.Allowed() || len(raw) == 0 {
		return raw, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw, nil
	}
	w := &walker{s: s, sc: sc, carry: map[string]bool{}, text: map[string]bool{}}
	for _, f := range carry {
		w.carry[f] = true
	}
	for _, f := range text {
		w.text[f] = true
	}
	v, err := w.walk(ctx, t, v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// Fields masks a record's fields by their schema: the arguments of a
// notification, a command's answer.
func (s *Session) Fields(ctx context.Context, sc *reasonr.Schema, owner string, fields []reasonr.FieldInfo, v map[string]any) (map[string]any, error) {
	if s.Allowed() {
		return v, nil
	}
	return (&walker{s: s, sc: sc}).fields(ctx, owner, owner, fields, v)
}

// walker masks one value: carry are the fields known to carry sensitive data.
type walker struct {
	s     *Session
	sc    *reasonr.Schema
	carry map[string]bool
	text  map[string]bool
}

func (w *walker) fields(ctx context.Context, owner, full string, fields []reasonr.FieldInfo, v map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(v))
	for k, x := range v {
		out[k] = x
	}
	for i := range fields {
		f := &fields[i]
		x, ok := out[f.Name]
		if !ok || x == nil {
			continue
		}
		y, err := w.field(ctx, owner, full, f, x)
		if err != nil {
			return nil, err
		}
		out[f.Name] = y
	}
	return out, nil
}

func (w *walker) field(ctx context.Context, owner, full string, f *reasonr.FieldInfo, x any) (any, error) {
	switch {
	case f.Personal != nil, w.carry[full+"."+f.Name]:
		return w.s.marked(owner+"."+f.Name, x)
	case f.FreeText != nil:
		return w.s.freeValue(ctx, x, f.FreeText.Patterns)
	case w.text[full+"."+f.Name]:
		return w.s.freeValue(ctx, x, nil)
	}
	return w.walk(ctx, f.Type, x)
}

// marked replaces a sensitive value, a list's each, by placeholders.
func (s *Session) marked(name string, x any) (any, error) {
	if s.g.mode() == Block {
		s.block(name)
		return nil, &Blocked{Kind: name}
	}
	switch v := x.(type) {
	case nil:
		return nil, nil
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			y, _ := s.marked(name, e)
			out[i] = y
		}
		return out, nil
	case map[string]any:
		return s.placeholderOf(name, v), nil
	}
	return s.placeholderOf(name, x), nil
}

func (s *Session) placeholderOf(name string, x any) string {
	var text string
	switch v := x.(type) {
	case string:
		text = v
	default:
		b, _ := json.Marshal(v)
		text = string(b)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.masked[name]++
	return s.placeholder(name, text)
}

func (s *Session) freeValue(ctx context.Context, x any, patterns []string) (any, error) {
	switch v := x.(type) {
	case string:
		return s.Text(ctx, v, patterns)
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			y, err := s.freeValue(ctx, e, patterns)
			if err != nil {
				return nil, err
			}
			out[i] = y
		}
		return out, nil
	}
	return x, nil
}

// walk masks a value by its type: records by their fields, the items of
// lists, sets, pages and maps.
func (w *walker) walk(ctx context.Context, t reasonr.Type, x any) (any, error) {
	switch t.Kind {
	case reasonr.KindRecord:
		ti := w.sc.Type(t.Ref)
		m, ok := x.(map[string]any)
		if ti == nil || !ok {
			return x, nil
		}
		return w.fields(ctx, ti.Short(), ti.Name, ti.Fields, m)
	case reasonr.KindList, reasonr.KindSet:
		l, ok := x.([]any)
		if !ok || t.Elem == nil {
			return x, nil
		}
		out := make([]any, len(l))
		for i, e := range l {
			y, err := w.walk(ctx, *t.Elem, e)
			if err != nil {
				return nil, err
			}
			out[i] = y
		}
		return out, nil
	case reasonr.KindPage:
		m, ok := x.(map[string]any)
		if !ok || t.Elem == nil {
			return x, nil
		}
		out := map[string]any{}
		for k, v := range m {
			out[k] = v
		}
		items, err := w.walk(ctx, reasonr.Type{Kind: reasonr.KindList, Elem: t.Elem}, m["items"])
		if err != nil {
			return nil, err
		}
		out["items"] = items
		return out, nil
	case reasonr.KindMap:
		m, ok := x.(map[string]any)
		if !ok || t.Elem == nil {
			return x, nil
		}
		out := map[string]any{}
		for k, v := range m {
			y, err := w.walk(ctx, *t.Elem, v)
			if err != nil {
				return nil, err
			}
			out[k] = y
		}
		return out, nil
	}
	return x, nil
}

// unscanned stands for a text no recognizer could scan.
const unscanned = "⟨text, not scanned⟩"

// Text masks free text: the values already masked in the session, the
// model's own patterns, the recognizer's findings of the policy's kinds.
// Without a recognizer, or with it unavailable, the text is never sent as
// it is: it is replaced whole (mask) or the call is refused (block).
func (s *Session) Text(ctx context.Context, text string, patterns []string) (string, error) {
	if s.Allowed() || strings.TrimSpace(text) == "" {
		return text, nil
	}
	type span struct {
		start, end int
		kind       string
	}
	var spans []span
	// The values already masked: a phone read from a record, typed again.
	s.mu.Lock()
	for v, p := range s.back {
		if len(v) < 4 {
			continue
		}
		for i := 0; ; {
			j := strings.Index(text[i:], v)
			if j < 0 {
				break
			}
			kind := strings.TrimSuffix(strings.SplitN(strings.TrimPrefix(p, "⟨"), "#", 2)[0], "⟩")
			spans = append(spans, span{i + j, i + j + len(v), kind})
			i += j + len(v)
		}
	}
	s.mu.Unlock()
	for _, pat := range patterns {
		re, err := regexp.Compile(pat)
		if err != nil {
			continue
		}
		for _, m := range re.FindAllStringIndex(text, -1) {
			spans = append(spans, span{m[0], m[1], "pattern"})
		}
	}
	if s.g.Recognizer == nil {
		return s.cannotScan(errors.New("no recognizer"))
	}
	found, err := s.g.Recognizer.Analyze(ctx, text, s.lang, s.kinds())
	if err != nil {
		return s.cannotScan(err)
	}
	for _, f := range found {
		if f.Score < s.g.Threshold || f.Start < 0 || f.End > len(text) || f.Start >= f.End {
			continue
		}
		spans = append(spans, span{f.Start, f.End, f.Kind})
	}
	if len(spans) == 0 {
		return text, nil
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})
	var b strings.Builder
	at := 0
	for _, sp := range spans {
		if sp.start < at {
			continue // inside a longer finding
		}
		if s.g.mode() == Block {
			s.block(sp.kind)
			return "", &Blocked{Kind: sp.kind}
		}
		b.WriteString(text[at:sp.start])
		s.mu.Lock()
		s.masked[sp.kind]++
		b.WriteString(s.placeholder(sp.kind, text[sp.start:sp.end]))
		s.mu.Unlock()
		at = sp.end
	}
	b.WriteString(text[at:])
	return b.String(), nil
}

func (s *Session) cannotScan(err error) (string, error) {
	if s.g.mode() == Block {
		s.block("unscanned text")
		return "", fmt.Errorf("%w: %v", &Blocked{Kind: "text no recognizer could scan"}, err)
	}
	s.mu.Lock()
	s.unscan++
	s.mu.Unlock()
	return unscanned, nil
}

func (s *Session) kinds() []string {
	if len(s.g.Kinds) > 0 {
		return s.g.Kinds
	}
	return DefaultKinds
}

func (s *Session) block(kind string) {
	s.mu.Lock()
	s.blocked = kind
	s.mu.Unlock()
}

// Rehydrate gives the placeholders of a text their values back: the
// external model's answer, the arguments of a call it asks for.
func (s *Session) Rehydrate(text string) string {
	if !strings.Contains(text, "⟨") {
		return text
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for p, v := range s.values {
		text = strings.ReplaceAll(text, p, v)
	}
	return text
}

// RehydrateJSON gives back the values inside a JSON document's strings.
func (s *Session) RehydrateJSON(raw json.RawMessage) json.RawMessage {
	if !strings.Contains(string(raw), "⟨") {
		return raw
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	out, _ := json.Marshal(s.rehydrate(v))
	return out
}

func (s *Session) rehydrate(v any) any {
	switch x := v.(type) {
	case string:
		return s.Rehydrate(x)
	case []any:
		for i := range x {
			x[i] = s.rehydrate(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = s.rehydrate(x[k])
		}
	}
	return v
}

// Close records what the session masked since it was last recorded: the
// kinds and their counts, the texts not scanned, a refusal; never a value.
// A session kept across calls (MCP's) is recorded after each.
func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.masked) == 0 && s.unscan == 0 && s.blocked == "" {
		return
	}
	defer func() { s.masked, s.unscan, s.blocked = map[string]int{}, 0, "" }()
	if s.g.Count != nil {
		for k, n := range s.masked {
			s.g.Count(s.via, k, n)
		}
		if s.unscan > 0 {
			s.g.Count(s.via, "unscanned", s.unscan)
		}
	}
	if s.g.Log == nil {
		return
	}
	kinds := make([]string, 0, len(s.masked))
	for k, n := range s.masked {
		kinds = append(kinds, fmt.Sprintf("%s=%d", k, n))
	}
	sort.Strings(kinds)
	attrs := []any{"via", s.via, "tenant", s.tenant, "mode", s.g.mode(), "masked", strings.Join(kinds, ",")}
	if s.unscan > 0 {
		attrs = append(attrs, "unscanned", s.unscan)
	}
	if s.blocked != "" {
		attrs = append(attrs, "blocked", s.blocked)
	}
	s.g.Log.Info("egress", attrs...)
}

// runeToByte turns offsets in code points (Presidio's, Python's) into
// byte offsets of the text.
func RuneToByte(text string, runes ...int) []int {
	out := make([]int, len(runes))
	for i := range out {
		out[i] = -1
	}
	n := 0
	for b := range text {
		for i, r := range runes {
			if r == n {
				out[i] = b
			}
		}
		n++
	}
	for i, r := range runes {
		if r == n || r == utf8.RuneCountInString(text) {
			out[i] = len(text)
		}
	}
	return out
}
