package httpapi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/egress"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Assistant is the apps' assistant at POST /assistant (compiler plan 0045,
// T4): it answers a user's question with the instructions made from the
// lessons and acts in the system through the model's tools under the
// user's own session, so it can do nothing the user cannot. A command
// that changes data is proposed and runs only once the user confirms it;
// each command it runs is in the audit as made through the assistant.
type Assistant struct {
	// Model is the language model (Claude through the Anthropic API); ""
	// — none: the assistant finds the instructions and acts on nothing.
	Model string
	// URL is the API's address (https://api.anthropic.com by default), Key
	// its key.
	URL, Key string
	// Instructions are the pages it knows and links to.
	Instructions []Instruction
	// MonthlyTokens limits the model's tokens a month; 0 — no limit.
	MonthlyTokens int
	// Audit receives each command the assistant ran.
	Audit *slog.Logger

	mu        sync.Mutex
	proposals map[string]*proposal
	month     string
	used      int
}

// Instruction is a page the assistant knows: its title, its address, its
// text (the steps).
type Instruction struct {
	Title, URL, Text string
}

type proposal struct {
	auth    string
	tool    string
	title   string
	args    map[string]json.RawMessage
	expires time.Time
}

// LoadInstructions reads the instructions' pages of a directory (made by
// reasonrd test --driver web --record): a page's title is its first
// heading, its address base joined with its path.
func LoadInstructions(dir, base, lang string) ([]Instruction, error) {
	var out []Instruction
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, "."+lang+".md") || strings.HasPrefix(d.Name(), "README") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		text := string(b)
		title := strings.TrimPrefix(strings.SplitN(text, "\n", 2)[0], "# ")
		rel, _ := filepath.Rel(dir, p)
		out = append(out, Instruction{Title: title, URL: strings.TrimRight(base, "/") + "/" + filepath.ToSlash(rel), Text: text})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Title < out[j].Title })
	return out, err
}

type chatMessage struct {
	Role string `json:"role"` // user or assistant
	Text string `json:"text"`
}

type chatRequest struct {
	Messages []chatMessage `json:"messages"`
	// Confirm runs the proposal of this id, Cancel drops it.
	Confirm string `json:"confirm,omitempty"`
	Cancel  string `json:"cancel,omitempty"`
	// Tours are the app's tours the runtime can play (compiler plan 0059,
	// R4): one the question names is offered to start.
	Tours []chatTour `json:"tours,omitempty"`
}

// chatTour is a tour of the app: its name, its title, its steps' texts.
type chatTour struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	Text  string `json:"text,omitempty"`
}

type chatLink struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

type chatProposal struct {
	ID    string                     `json:"id"`
	Tool  string                     `json:"tool"`
	Title string                     `json:"title"`
	Args  map[string]json.RawMessage `json:"args"`
}

type chatReply struct {
	Reply    string        `json:"reply"`
	Links    []chatLink    `json:"links,omitempty"`
	Proposal *chatProposal `json:"proposal,omitempty"`
	Done     any           `json:"done,omitempty"`
	// Tours are the tours offered to start: the runtime plays one.
	Tours []chatTour `json:"tours,omitempty"`
}

// assistant is POST /assistant.
func (s *Server) assistant(w http.ResponseWriter, r *http.Request, c *call) {
	as := s.opts.Assistant
	a := reasonr.GetArena()
	defer reasonr.PutArena(a)
	_, caller, sc, ok := s.authenticate(w, r, c, a, false)
	if !ok {
		return
	}
	var req chatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.opts.MaxBody)).Decode(&req); err != nil {
		http.Error(w, "expected {messages, confirm, cancel}", http.StatusBadRequest)
		return
	}
	auth := r.Header.Get("Authorization")
	var out chatReply
	switch {
	case req.Confirm != "":
		out = as.confirm(s, r, auth, req.Confirm)
	case req.Cancel != "":
		as.take(auth, req.Cancel)
		out = chatReply{Reply: "Cancelled: nothing was done."}
	default:
		question := ""
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if req.Messages[i].Role == "user" {
				question = req.Messages[i].Text
				break
			}
		}
		links := as.find(question)
		if strings.TrimSpace(question) == "" {
			out = chatReply{Reply: "Ask how to do something, or what to do."}
			break
		}
		tours := findTours(question, req.Tours)
		if as.Model == "" && len(links) == 0 && len(tours) > 0 {
			out = chatReply{Reply: "The tour “" + tours[0].Title + "” shows it, step by step."}
		} else if as.Model == "" {
			out = as.withoutModel(question, links)
		} else {
			var err error
			out, err = as.withModel(s, r, c.tenant, sc, caller, auth, req.Messages, links)
			if err != nil {
				s.log.Error("assistant", "err", err)
				out = chatReply{Reply: "The assistant cannot answer now: " + err.Error()}
			}
		}
		out.Links = links
		out.Tours = tours
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

var wordRE = regexp.MustCompile(`[\pL\pN]+`)

// stop words carry no meaning for finding a page.
var stop = map[string]bool{"how": true, "do": true, "i": true, "a": true, "an": true, "the": true, "to": true, "is": true, "what": true, "my": true, "can": true, "of": true, "in": true, "on": true, "for": true, "wie": true, "ich": true, "ein": true, "eine": true, "der": true, "die": true, "das": true}

func words(text string) []string {
	var out []string
	for _, w := range wordRE.FindAllString(strings.ToLower(text), -1) {
		if !stop[w] && len(w) > 1 {
			out = append(out, strings.TrimSuffix(w, "s"))
		}
	}
	return out
}

// find gives the instructions the question's words name, the best first:
// a word of the title counts more than one of the steps.
func (as *Assistant) find(question string) []chatLink {
	q := words(question)
	type hit struct {
		in    Instruction
		score int
	}
	var hits []hit
	for _, in := range as.Instructions {
		title, text := " "+strings.Join(words(in.Title), " ")+" ", " "+strings.Join(words(in.Text), " ")+" "
		score := 0
		for _, w := range q {
			if strings.Contains(title, " "+w+" ") {
				score += 3
			} else if strings.Contains(text, " "+w+" ") {
				score++
			}
		}
		if score >= 2 {
			hits = append(hits, hit{in, score})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	var out []chatLink
	for i := 0; i < len(hits) && i < 2; i++ {
		out = append(out, chatLink{Title: hits[i].in.Title, URL: hits[i].in.URL})
	}
	return out
}

// findTours gives the tours the question's words name, the best one first,
// as find does the instructions: a word of the title counts more than one
// of the steps.
func findTours(question string, tours []chatTour) []chatTour {
	q := words(question)
	best, score := chatTour{}, 0
	for _, t := range tours {
		title, text := " "+strings.Join(words(t.Title), " ")+" ", " "+strings.Join(words(t.Text), " ")+" "
		n := 0
		for _, w := range q {
			if strings.Contains(title, " "+w+" ") {
				n += 3
			} else if strings.Contains(text, " "+w+" ") {
				n++
			}
		}
		if n >= 2 && n > score {
			best, score = chatTour{Name: t.Name, Title: cmp.Or(t.Title, t.Name)}, n
		}
	}
	if score == 0 {
		return nil
	}
	return []chatTour{best}
}

// withoutModel answers with the instructions found: their first step.
func (as *Assistant) withoutModel(question string, links []chatLink) chatReply {
	if len(links) == 0 {
		return chatReply{Reply: "I found no instruction for that. Try the words of the screen or the action, or ask a colleague."}
	}
	for _, in := range as.Instructions {
		if in.URL == links[0].URL {
			return chatReply{Reply: "See “" + in.Title + "”: " + firstStep(in.Text)}
		}
	}
	return chatReply{Reply: "See “" + links[0].Title + "”."}
}

// firstStep is the text of the page's first step.
func firstStep(page string) string {
	parts := strings.SplitN(page, "\n## ", 2)
	if len(parts) < 2 {
		return ""
	}
	lines := strings.Split(parts[1], "\n")
	var b []string
	for _, l := range lines[1:] {
		if strings.HasPrefix(l, "![") {
			break
		}
		if l = strings.TrimSpace(l); l != "" {
			b = append(b, l)
		}
	}
	return strings.Join(b, " ")
}

// toolName is a tool's name for the language model's API, which takes no
// dots: Dispatch.Job.Assign → Dispatch__Job__Assign.
func toolName(name string) string { return strings.ReplaceAll(name, ".", "__") }

func fromToolName(name string) string { return strings.ReplaceAll(name, "__", ".") }

type modelBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
}

type modelMessage struct {
	Role    string       `json:"role"`
	Content []modelBlock `json:"content"`
}

type modelResponse struct {
	Content    []modelBlock `json:"content"`
	StopReason string       `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// withModel asks the language model with the caller's tools: a query it
// calls runs at once, a command it calls is proposed to the user.
func (as *Assistant) withModel(s *Server, r *http.Request, tenant port.Tenant, sc *reasonr.Schema, caller reasonr.Caller, auth string, history []chatMessage, links []chatLink) (chatReply, error) {
	// What reaches the language model passes the egress guard (compiler
	// plan 0054): the sensitive values and the free text masked, given
	// back in its answer and in the calls it asks for.
	guard := s.egress("assistant", r, tenant)
	defer guard.Close()
	var tl []map[string]any
	for _, t := range tools(sc, caller) {
		tl = append(tl, map[string]any{"name": toolName(t["name"].(string)), "description": t["description"], "input_schema": t["inputSchema"]})
	}
	var sys strings.Builder
	sys.WriteString("You are the assistant of the apps of this system. Answer briefly, in the user's language. ")
	sys.WriteString("Act only through the tools: they run as the user, who may do nothing more through you than in the apps. ")
	sys.WriteString("A command you call is shown to the user to confirm before it runs; say what it will do. Find the records you need with the queries first.\n")
	if len(links) > 0 {
		sys.WriteString("Instructions that may answer the question (link them):\n")
		for _, l := range links {
			sys.WriteString("- " + l.Title + ": " + l.URL + "\n")
		}
	}
	var msgs []modelMessage
	for _, m := range history {
		if m.Text == "" || (m.Role != "user" && m.Role != "assistant") {
			continue
		}
		text, err := guard.Text(r.Context(), m.Text, nil)
		if err != nil {
			return refused(err)
		}
		msgs = append(msgs, modelMessage{Role: m.Role, Content: []modelBlock{{Type: "text", Text: text}}})
	}
	var said []string
	for round := 0; round < 6; round++ {
		resp, err := as.ask(sys.String(), msgs, tl)
		if err != nil {
			return chatReply{}, err
		}
		var calls []modelBlock
		for _, b := range resp.Content {
			switch b.Type {
			case "text":
				if t := strings.TrimSpace(b.Text); t != "" {
					said = append(said, t)
				}
			case "tool_use":
				calls = append(calls, b)
			}
		}
		if len(calls) == 0 || resp.StopReason != "tool_use" {
			return chatReply{Reply: guard.Rehydrate(strings.Join(said, "\n\n"))}, nil
		}
		msgs = append(msgs, modelMessage{Role: "assistant", Content: resp.Content})
		var results []modelBlock
		for _, call := range calls {
			name := fromToolName(call.Name)
			var args map[string]json.RawMessage
			_ = json.Unmarshal(guard.RehydrateJSON(call.Input), &args)
			i := strings.LastIndex(name, ".")
			var mi *reasonr.MethodInfo
			if i > 0 {
				mi = s.method(r, name[:i], name[i+1:])
			}
			if mi != nil && mi.Kind == reasonr.MethodCommand {
				p := as.propose(auth, name, title(mi), args)
				return chatReply{Reply: guard.Rehydrate(strings.Join(said, "\n\n")), Proposal: p}, nil
			}
			out, _, rerr := s.callTool(r, name, args, "")
			text := ""
			if rerr != nil {
				text = "error: " + rerr.Message
			} else {
				masked, err := s.maskTool(r.Context(), guard, sc, mi, out)
				if err != nil {
					return refused(err)
				}
				b, _ := json.Marshal(masked)
				text = string(b)
			}
			results = append(results, modelBlock{Type: "tool_result", ToolUseID: call.ID, Content: text})
		}
		msgs = append(msgs, modelMessage{Role: "user", Content: results})
	}
	return chatReply{Reply: guard.Rehydrate(strings.Join(said, "\n\n"))}, nil
}

// refused is the answer to a call the egress policy refuses: nothing went
// to the language model.
func refused(err error) (chatReply, error) {
	var b *egress.Blocked
	if errors.As(err, &b) {
		return chatReply{Reply: "The policy forbids sending " + b.Kind + " to the assistant's language model: it was not sent."}, nil
	}
	return chatReply{}, err
}

// title is how a command reads for the user to confirm: its doc's first
// sentence, its title, or its name.
func title(mi *reasonr.MethodInfo) string {
	if d := strings.Join(strings.Fields(mi.Doc), " "); d != "" {
		if i := strings.IndexAny(d, ".;"); i > 0 {
			d = d[:i]
		}
		return d
	}
	if mi.Title != "" {
		return mi.Title
	}
	return mi.Name
}

// ask calls the language model's Messages API once.
func (as *Assistant) ask(system string, msgs []modelMessage, tl []map[string]any) (*modelResponse, error) {
	month := time.Now().UTC().Format("2006-01")
	as.mu.Lock()
	if as.month != month {
		as.month, as.used = month, 0
	}
	over := as.MonthlyTokens > 0 && as.used >= as.MonthlyTokens
	as.mu.Unlock()
	if over {
		return nil, fmt.Errorf("the month's limit of the language model is used up")
	}
	body, _ := json.Marshal(map[string]any{"model": as.Model, "max_tokens": 1024, "system": system, "messages": msgs, "tools": tl})
	base := as.URL
	if base == "" {
		base = "https://api.anthropic.com"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", as.Key)
	req.Header.Set("anthropic-version", "2023-06-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var out modelResponse
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("the language model: %s", strings.TrimSpace(string(b)))
	}
	if out.Error != nil || resp.StatusCode >= 300 {
		msg := resp.Status
		if out.Error != nil {
			msg = out.Error.Message
		}
		return nil, fmt.Errorf("the language model: %s", msg)
	}
	as.mu.Lock()
	as.used += out.Usage.InputTokens + out.Usage.OutputTokens
	as.mu.Unlock()
	return &out, nil
}

// propose keeps a command for the user to confirm, for ten minutes.
func (as *Assistant) propose(auth, tool, title string, args map[string]json.RawMessage) *chatProposal {
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	p := &proposal{auth: auth, tool: tool, title: title, args: args, expires: time.Now().Add(10 * time.Minute)}
	as.mu.Lock()
	if as.proposals == nil {
		as.proposals = map[string]*proposal{}
	}
	now := time.Now()
	for k, old := range as.proposals {
		if now.After(old.expires) {
			delete(as.proposals, k)
		}
	}
	key := hex.EncodeToString(id)
	as.proposals[key] = p
	as.mu.Unlock()
	return &chatProposal{ID: key, Tool: tool, Title: title, Args: args}
}

// take gives the user's proposal of the id and drops it.
func (as *Assistant) take(auth, id string) *proposal {
	as.mu.Lock()
	defer as.mu.Unlock()
	p := as.proposals[id]
	if p == nil || p.auth != auth || time.Now().After(p.expires) {
		return nil
	}
	delete(as.proposals, id)
	return p
}

// confirm runs a proposed command as the user, in the audit as made
// through the assistant.
func (as *Assistant) confirm(s *Server, r *http.Request, auth, id string) chatReply {
	p := as.take(auth, id)
	if p == nil {
		return chatReply{Reply: "That proposal is gone: ask again."}
	}
	out, code, rerr := s.callTool(r, p.tool, p.args, "assistant:"+id)
	status := "accepted"
	switch {
	case rerr != nil:
		status = "failed: " + rerr.Message
	case code != http.StatusOK || out["status"] == "rejected":
		status = "rejected"
	}
	if as.Audit != nil {
		args, _ := json.Marshal(p.args)
		as.Audit.Info("assistant: command", "via", "assistant", "tool", p.tool, "args", string(args), "status", status, "by", callerLabel(auth))
	}
	if rerr != nil {
		return chatReply{Reply: "It did not run: " + rerr.Message}
	}
	if status == "rejected" {
		b, _ := json.Marshal(out["errors"])
		return chatReply{Reply: "The system refused it: " + string(b), Done: out}
	}
	return chatReply{Reply: "Done: " + p.title + ".", Done: out}
}

// callerLabel is the audit's who: the credentials' kind and their subject
// in test mode, never a token.
func callerLabel(auth string) string {
	if strings.HasPrefix(auth, "Test ") {
		return auth
	}
	if i := strings.IndexByte(auth, ' '); i > 0 {
		return auth[:i] + " credentials"
	}
	return "credentials"
}
