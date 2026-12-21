package obs

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// The keys of the run-time switches (plan 0048, §5).
const (
	KeyLogsLevel    = "logs.level"
	KeyTracesSample = "traces.sample"
)

// DefaultExpiry is how long a switch below critical or with traces on
// lives when it is set without --for (D9).
const DefaultExpiry = 24 * time.Hour

// Refresh is how often a process rereads the switches from the store.
const Refresh = 2 * time.Second

// CheckSwitch checks a switch's key and value: a level of the logs, a
// share of the calls traced (0–100%, or 0–1).
func CheckSwitch(key, value string) error {
	switch key {
	case KeyLogsLevel:
		_, err := ParseLevel(value)
		return err
	case KeyTracesSample:
		_, err := ParseSample(value)
		return err
	}
	return fmt.Errorf("unknown switch %q (%s, %s)", key, KeyLogsLevel, KeyTracesSample)
}

// ParseSample reads a share of the calls traced: "100%", "5%", "0.05".
func ParseSample(v string) (float64, error) {
	s := strings.TrimSpace(v)
	pct := strings.HasSuffix(s, "%")
	f, err := strconv.ParseFloat(strings.TrimSuffix(s, "%"), 64)
	if err == nil && pct {
		f /= 100
	}
	if err != nil || f < 0 || f > 1 {
		return 0, fmt.Errorf("traces.sample %q: a share from 0%% to 100%%", v)
	}
	return f, nil
}

// Expires is when a switch set at now ends: for > 0 — after it, for < 0
// (--for 0) — never, for == 0 (no --for) — after DefaultExpiry when the
// switch adds detail (a level below critical, traces on), never otherwise.
func Expires(key, value string, now time.Time, forD time.Duration) time.Time {
	switch {
	case forD > 0:
		return now.Add(forD)
	case forD < 0:
		return time.Time{}
	}
	if key == KeyLogsLevel {
		if l, err := ParseLevel(value); err == nil && l < LevelCritical {
			return now.Add(DefaultExpiry)
		}
	}
	if key == KeyTracesSample {
		if f, err := ParseSample(value); err == nil && f > 0 {
			return now.Add(DefaultExpiry)
		}
	}
	return time.Time{}
}

// Apply applies a change to a list of switches: a set replaces the key's
// switch of the same scope, a reset removes it (or, with no key, every
// switch of the scope).
func Apply(list []port.TelemetrySwitch, c port.TelemetryChange) []port.TelemetrySwitch {
	out := list[:0:0]
	for _, s := range list {
		if s.Scope == c.Scope && (s.Key == c.Key || c.Reset && c.Key == "") {
			continue
		}
		out = append(out, s)
	}
	if !c.Reset {
		out = append(out, c.TelemetrySwitch)
	}
	return out
}

// Switches are the switches in effect in a process: the defaults of
// engine.yaml under the store's switches, reread every Refresh.
type Switches struct {
	Store port.TelemetryStore // nil — only the defaults
	Now   func() time.Time
	Log   *slog.Logger

	mu       sync.RWMutex
	defaults map[string]string
	list     []port.TelemetrySwitch
}

// NewSwitches returns the switches with the defaults of engine.yaml:
// logs.level and traces.sample.
func NewSwitches(store port.TelemetryStore, level string, sample float64) *Switches {
	if level == "" {
		level = DefaultLevel
	}
	return &Switches{Store: store, Now: time.Now, defaults: map[string]string{
		KeyLogsLevel: level, KeyTracesSample: strconv.FormatFloat(sample, 'g', -1, 64)}}
}

// Load rereads the switches from the store.
func (s *Switches) Load(ctx context.Context) error {
	if s == nil || s.Store == nil {
		return nil
	}
	list, err := s.Store.TelemetrySwitches(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.list = list
	s.mu.Unlock()
	return nil
}

// Run rereads the switches every Refresh until ctx ends.
func (s *Switches) Run(ctx context.Context) error {
	if s == nil || s.Store == nil {
		return nil
	}
	t := time.NewTicker(Refresh)
	defer t.Stop()
	for {
		if err := s.Load(ctx); err != nil && ctx.Err() == nil && s.Log != nil {
			s.Log.Warn("telemetry switches not reread", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Effective is a key's value in effect for a call and where it comes
// from: the narrowest unexpired switch that matches, else the default.
func (s *Switches) Effective(key string, c Call) (string, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, from, best := s.defaults[key], "engine.yaml", -1
	now := s.Now()
	ctxName, _, _ := strings.Cut(c.Method, ".")
	for _, sw := range s.list {
		if sw.Key != key || !sw.Expires.IsZero() && !now.Before(sw.Expires) {
			continue
		}
		sc := sw.Scope
		if sc.Tenant != "" && sc.Tenant != c.Tenant || sc.Method != "" && sc.Method != c.Method || sc.Context != "" && sc.Context != ctxName {
			continue
		}
		rank := 0 // a method over a context over a tenant over the environment
		if sc.Tenant != "" {
			rank++
		}
		if sc.Context != "" {
			rank += 2
		}
		if sc.Method != "" {
			rank += 4
		}
		if rank > best {
			value, from, best = sw.Value, "switch "+sc.String(), rank
		}
	}
	return value, from
}

// Level is the logs' level in effect for the call of ctx.
func (s *Switches) Level(ctx context.Context) slog.Level {
	v, _ := s.Effective(KeyLogsLevel, CallOf(ctx))
	l, err := ParseLevel(v)
	if err != nil {
		return LevelCritical
	}
	return l
}

// Sample is the share of calls traced in effect for the call of ctx.
func (s *Switches) Sample(ctx context.Context) float64 {
	v, _ := s.Effective(KeyTracesSample, CallOf(ctx))
	f, _ := ParseSample(v)
	return f
}

// Lowest is the lowest level any switch or the default allows: a
// handler below it may skip the lookup.
func (s *Switches) lowest() slog.Level {
	s.mu.RLock()
	defer s.mu.RUnlock()
	low, _ := ParseLevel(s.defaults[KeyLogsLevel])
	now := s.Now()
	for _, sw := range s.list {
		if sw.Key != KeyLogsLevel || !sw.Expires.IsZero() && !now.Before(sw.Expires) {
			continue
		}
		if l, err := ParseLevel(sw.Value); err == nil && l < low {
			low = l
		}
	}
	return low
}

// Handler is a log handler whose level follows the switches: a line is
// written when its level reaches the level in effect for its context's call.
type Handler struct {
	slog.Handler // created at LevelDebug: the switches decide
	S            *Switches
}

// Enabled decides by the switches.
func (h Handler) Enabled(ctx context.Context, l slog.Level) bool {
	if l >= LevelCritical {
		return true
	}
	if l < h.S.lowest() {
		return false
	}
	return l >= h.S.Level(ctx)
}

// WithAttrs keeps the switches.
func (h Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return Handler{Handler: h.Handler.WithAttrs(attrs), S: h.S}
}

// WithGroup keeps the switches.
func (h Handler) WithGroup(name string) slog.Handler {
	return Handler{Handler: h.Handler.WithGroup(name), S: h.S}
}

// NewLogger is a logger in format (text, json) to w whose level follows
// the switches.
func NewLogger(w io.Writer, format string, s *Switches) (*slog.Logger, error) {
	opts := &slog.HandlerOptions{Level: LevelDebug, ReplaceAttr: ReplaceLevel}
	var h slog.Handler
	switch format {
	case "", "text":
		h = slog.NewTextHandler(w, opts)
	case "json":
		h = slog.NewJSONHandler(w, opts)
	default:
		return nil, fmt.Errorf("telemetry: unknown log format %q (text, json)", format)
	}
	return slog.New(Handler{Handler: h, S: s}), nil
}
