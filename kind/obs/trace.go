package obs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	mrand "math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Traces (plan 0048, §4): OpenTelemetry's model, exported by OTLP over
// HTTP in its JSON encoding, without the SDK. Off by default: a call is
// recorded only when the share in effect for it (traces.sample) is above
// zero; then it is kept by the head's draw, and always when it failed or
// ran over its objective.

// SpanContext names a span across processes: the W3C traceparent.
type SpanContext struct {
	Trace [16]byte
	Span  [8]byte
	// Sampled: the trace is kept (the flag 01 of traceparent).
	Sampled bool
}

// Valid reports whether the context names a span.
func (c SpanContext) Valid() bool { return c.Trace != [16]byte{} && c.Span != [8]byte{} }

// TraceParent formats the context as a traceparent header; "" — none.
func (c SpanContext) TraceParent() string {
	if !c.Valid() {
		return ""
	}
	flags := "00"
	if c.Sampled {
		flags = "01"
	}
	return "00-" + hex.EncodeToString(c.Trace[:]) + "-" + hex.EncodeToString(c.Span[:]) + "-" + flags
}

// ParseTraceParent reads a traceparent header; the zero context for a
// missing or malformed one.
func ParseTraceParent(h string) SpanContext {
	var c SpanContext
	parts := strings.Split(strings.TrimSpace(h), "-")
	if len(parts) < 4 || len(parts[0]) != 2 || parts[0] == "ff" || len(parts[1]) != 32 || len(parts[2]) != 16 || len(parts[3]) != 2 {
		return SpanContext{}
	}
	if _, err := hex.Decode(c.Trace[:], []byte(parts[1])); err != nil {
		return SpanContext{}
	}
	if _, err := hex.Decode(c.Span[:], []byte(parts[2])); err != nil {
		return SpanContext{}
	}
	flags, err := strconv.ParseUint(parts[3], 16, 8)
	if err != nil || !c.Valid() {
		return SpanContext{}
	}
	c.Sampled = flags&1 == 1
	return c
}

// SpanKind is OpenTelemetry's kind of a span.
type SpanKind int

const (
	SpanInternal SpanKind = 1
	SpanServer   SpanKind = 2
	SpanClient   SpanKind = 3
	SpanProducer SpanKind = 4
	SpanConsumer SpanKind = 5
)

// Span is a recorded part of a trace; a nil *Span records nothing, so
// the code that makes spans needs no check of whether tracing is on.
type Span struct {
	t      *Tracer
	root   *trace
	ctx    SpanContext
	parent [8]byte
	name   string
	kind   SpanKind
	start  time.Time
	end    time.Time
	attrs  map[string]string
	links  []SpanContext
	err    string
	slow   bool
}

// trace is the spans of one process's part of a trace, kept until its
// root ends: then all of them are exported or dropped together.
type trace struct {
	mu      sync.Mutex
	spans   []*Span
	sampled bool // the head's draw
	keep    bool // an error or a slow call
	open    int
}

// Context is the span's context, for a child in another process.
func (s *Span) Context() SpanContext {
	if s == nil {
		return SpanContext{}
	}
	return s.ctx
}

// SetAttr sets an attribute: a name of the model, an outcome, a count —
// never a value of the application (only names reach the traces).
func (s *Span) SetAttr(key, value string) {
	if s == nil {
		return
	}
	s.root.mu.Lock()
	s.attrs[key] = value
	s.root.mu.Unlock()
}

// Link links the span to another trace's span (a consumer's delivery to
// the call that committed the unit).
func (s *Span) Link(c SpanContext) {
	if s == nil || !c.Valid() {
		return
	}
	s.root.mu.Lock()
	s.links = append(s.links, c)
	s.root.mu.Unlock()
}

// Slow marks the span over its objective: its trace is kept.
func (s *Span) Slow() {
	if s == nil {
		return
	}
	s.root.mu.Lock()
	s.slow, s.root.keep = true, true
	s.root.mu.Unlock()
}

// End ends the span; a non-nil err marks it failed, and its trace is kept.
func (s *Span) End(err error) {
	if s == nil {
		return
	}
	r := s.root
	r.mu.Lock()
	s.end = time.Now()
	if err != nil {
		s.err, r.keep = err.Error(), true
	}
	r.open--
	done := r.open == 0
	r.mu.Unlock()
	if done {
		s.t.finish(r)
	}
}

type spanKey struct{}

// SpanOf is the span of a context; nil without one.
func SpanOf(ctx context.Context) *Span {
	s, _ := ctx.Value(spanKey{}).(*Span)
	return s
}

type remoteKey struct{}

// WithRemote puts a remote parent's context, from a traceparent header,
// into the context: the next span started is its child.
func WithRemote(ctx context.Context, c SpanContext) context.Context {
	if !c.Valid() {
		return ctx
	}
	return context.WithValue(ctx, remoteKey{}, c)
}

// TraceParentOf is the traceparent of the context's span for an outgoing
// call; "" — none.
func TraceParentOf(ctx context.Context) string {
	if s := SpanOf(ctx); s != nil {
		return s.ctx.TraceParent()
	}
	return ""
}

// Tracer makes spans and exports the kept traces.
type Tracer struct {
	// Switches give the share of calls traced for a call (traces.sample);
	// nil — none is traced.
	Switches *Switches
	// Export receives the spans of each kept trace; nil — dropped.
	Export func([]*Span)
	// Service is the process's name in the traces (service.name).
	Service string
}

// Start starts a span: a child of the context's span, or a root — of a
// remote parent or of none. A root is recorded when the share in effect
// for the call of ctx is above zero, or when the remote parent is
// sampled; otherwise Start returns ctx and a nil span.
func (t *Tracer) Start(ctx context.Context, name string, kind SpanKind) (context.Context, *Span) {
	if t == nil {
		return ctx, nil
	}
	parent := SpanOf(ctx)
	s := &Span{t: t, name: name, kind: kind, start: time.Now(), attrs: map[string]string{}}
	if parent != nil {
		s.root, s.ctx.Trace, s.parent, s.ctx.Sampled = parent.root, parent.ctx.Trace, parent.ctx.Span, parent.ctx.Sampled
	} else {
		remote, _ := ctx.Value(remoteKey{}).(SpanContext)
		share := 0.0
		if t.Switches != nil {
			share = t.Switches.Sample(ctx)
		}
		if share <= 0 && !remote.Sampled {
			return ctx, nil
		}
		r := &trace{sampled: remote.Sampled || share >= 1 || mrand.Float64() < share}
		s.root = r
		if remote.Valid() {
			s.ctx.Trace, s.parent = remote.Trace, remote.Span
		} else {
			_, _ = rand.Read(s.ctx.Trace[:])
		}
		s.ctx.Sampled = r.sampled
	}
	_, _ = rand.Read(s.ctx.Span[:])
	s.root.mu.Lock()
	s.root.spans = append(s.root.spans, s)
	s.root.open++
	s.root.mu.Unlock()
	return context.WithValue(ctx, spanKey{}, s), s
}

func (t *Tracer) finish(r *trace) {
	if t.Export == nil || !r.sampled && !r.keep {
		return
	}
	r.mu.Lock()
	spans := r.spans
	r.mu.Unlock()
	t.Export(spans)
}

// OTLP exports spans to an OpenTelemetry collector by OTLP/HTTP with the
// JSON encoding, in batches, from a queue of its own: a slow collector
// drops spans, it never slows a call.
type OTLP struct {
	Endpoint string // http://collector:4318 — the spans go to Endpoint/v1/traces
	Service  string
	Headers  map[string]string
	Client   *http.Client
	Log      *slog.Logger

	once  sync.Once
	queue chan []*Span
}

// Export queues the spans of a kept trace.
func (o *OTLP) Export(spans []*Span) {
	o.init()
	select {
	case o.queue <- spans:
	default: // the queue is full: the trace is lost, a call never waits
	}
}

func (o *OTLP) init() {
	o.once.Do(func() {
		o.queue = make(chan []*Span, 1024)
		if o.Client == nil {
			o.Client = &http.Client{Timeout: 10 * time.Second}
		}
	})
}

// Run sends the queued spans every second, or when 512 are waiting,
// until ctx ends.
func (o *OTLP) Run(ctx context.Context) error {
	o.init()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var batch []*Span
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := o.send(ctx, batch); err != nil && o.Log != nil && ctx.Err() == nil {
			o.Log.Warn("traces not exported", "spans", len(batch), "error", err)
		}
		batch = batch[:0]
	}
	for {
		select {
		case <-ctx.Done():
			flush()
			return nil
		case spans := <-o.queue:
			batch = append(batch, spans...)
			if len(batch) >= 512 {
				flush()
			}
		case <-t.C:
			flush()
		}
	}
}

func (o *OTLP) send(ctx context.Context, spans []*Span) error {
	body, err := json.Marshal(OTLPJSON(o.Service, spans))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(o.Endpoint, "/")+"/v1/traces", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range o.Headers {
		req.Header.Set(k, v)
	}
	resp, err := o.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the collector answered %s", resp.Status)
	}
	return nil
}

// OTLPJSON is the OTLP/JSON request body of spans.
func OTLPJSON(service string, spans []*Span) map[string]any {
	out := make([]map[string]any, 0, len(spans))
	for _, s := range spans {
		s.root.mu.Lock()
		attrs := make([]map[string]any, 0, len(s.attrs))
		for k, v := range s.attrs {
			attrs = append(attrs, map[string]any{"key": k, "value": map[string]any{"stringValue": v}})
		}
		span := map[string]any{
			"traceId":           hex.EncodeToString(s.ctx.Trace[:]),
			"spanId":            hex.EncodeToString(s.ctx.Span[:]),
			"name":              s.name,
			"kind":              int(s.kind),
			"startTimeUnixNano": strconv.FormatInt(s.start.UnixNano(), 10),
			"endTimeUnixNano":   strconv.FormatInt(s.end.UnixNano(), 10),
			"attributes":        attrs,
			"status":            map[string]any{"code": 1},
		}
		if s.parent != [8]byte{} {
			span["parentSpanId"] = hex.EncodeToString(s.parent[:])
		}
		if s.err != "" {
			span["status"] = map[string]any{"code": 2, "message": s.err}
		}
		if len(s.links) > 0 {
			links := make([]map[string]any, len(s.links))
			for i, l := range s.links {
				links[i] = map[string]any{"traceId": hex.EncodeToString(l.Trace[:]), "spanId": hex.EncodeToString(l.Span[:])}
			}
			span["links"] = links
		}
		s.root.mu.Unlock()
		out = append(out, span)
	}
	return map[string]any{"resourceSpans": []any{map[string]any{
		"resource": map[string]any{"attributes": []any{
			map[string]any{"key": "service.name", "value": map[string]any{"stringValue": service}},
		}},
		"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "reasonr"}, "spans": out}},
	}}}
}

// Duration is a span's duration (tests).
func (s *Span) Duration() time.Duration { return s.end.Sub(s.start) }

// Name is the span's name (tests).
func (s *Span) Name() string { return s.name }

// Attr is an attribute of the span (tests).
func (s *Span) Attr(key string) string {
	s.root.mu.Lock()
	defer s.root.mu.Unlock()
	return s.attrs[key]
}

// Parent is the parent span's id, zero for a root (tests).
func (s *Span) Parent() [8]byte { return s.parent }

// Links are the span's links (tests).
func (s *Span) Links() []SpanContext { return s.links }

// LogAttrs are the trace's and the span's ids of the context for a log
// line; none without a span.
func LogAttrs(ctx context.Context) []slog.Attr {
	s := SpanOf(ctx)
	if s == nil {
		return nil
	}
	return []slog.Attr{slog.String("trace", hex.EncodeToString(s.ctx.Trace[:])), slog.String("span", hex.EncodeToString(s.ctx.Span[:]))}
}

type originKey struct{}

// Origin is where a call comes from: the app and its screen.
type Origin struct{ App, Screen string }

// WithOrigin puts the app and the screen of a call into the context.
func WithOrigin(ctx context.Context, app, screen string) context.Context {
	return context.WithValue(ctx, originKey{}, Origin{App: app, Screen: screen})
}

// OriginOf is the app and the screen of the context's call; zero without them.
func OriginOf(ctx context.Context) Origin {
	o, _ := ctx.Value(originKey{}).(Origin)
	return o
}

// FromHeader puts a traceparent header's remote parent into the context.
func FromHeader(ctx context.Context, traceparent string) context.Context {
	return WithRemote(ctx, ParseTraceParent(traceparent))
}

// RemoteOf is the traceparent of the context's remote parent, for a call
// this process does not record but passes on; "" — none.
func RemoteOf(ctx context.Context) string {
	c, _ := ctx.Value(remoteKey{}).(SpanContext)
	return c.TraceParent()
}
