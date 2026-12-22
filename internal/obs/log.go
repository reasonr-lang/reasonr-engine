package obs

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// The levels of the logs (plan 0048, §3): slog's four and two above
// them. By default only critical and fatal are written: a process that
// cannot serve, a broken invariant of the engine, a stop.
const (
	LevelDebug    = slog.LevelDebug
	LevelInfo     = slog.LevelInfo
	LevelWarn     = slog.LevelWarn
	LevelError    = slog.LevelError
	LevelCritical = slog.Level(12)
	LevelFatal    = slog.Level(16)
)

// DefaultLevel is the level of an environment's logs when its
// configuration names none; a test mode engine (reasonrd dev) logs from info.
const DefaultLevel = "critical"

// ParseLevel reads a level by name: debug, info, warn, error, critical, fatal.
func ParseLevel(name string) (slog.Level, error) {
	switch strings.ToLower(name) {
	case "debug":
		return LevelDebug, nil
	case "info":
		return LevelInfo, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "error":
		return LevelError, nil
	case "critical":
		return LevelCritical, nil
	case "fatal":
		return LevelFatal, nil
	}
	return 0, fmt.Errorf("unknown log level %q (debug, info, warn, error, critical, fatal)", name)
}

// LevelName is a level's name in the logs.
func LevelName(l slog.Level) string {
	switch {
	case l >= LevelFatal:
		return "fatal"
	case l >= LevelCritical:
		return "critical"
	case l >= LevelError:
		return "error"
	case l >= LevelWarn:
		return "warn"
	case l >= LevelInfo:
		return "info"
	}
	return "debug"
}

// Critical logs that the process cannot serve or that an invariant of the
// engine broke.
func Critical(ctx context.Context, l *slog.Logger, msg string, args ...any) {
	l.Log(ctx, LevelCritical, msg, args...)
}

// Fatal logs that the process stops.
func Fatal(ctx context.Context, l *slog.Logger, msg string, args ...any) {
	l.Log(ctx, LevelFatal, msg, args...)
}

// ReplaceLevel names the levels in a handler's output (slog.HandlerOptions.ReplaceAttr).
func ReplaceLevel(_ []string, a slog.Attr) slog.Attr {
	if a.Key == slog.LevelKey {
		if l, ok := a.Value.Any().(slog.Level); ok {
			return slog.String(slog.LevelKey, LevelName(l))
		}
	}
	return a
}

type callKey struct{}

// Call is what a context says of the call it serves: the tenant and the
// model's method, for the logs' and the traces' switches (§5).
type Call struct {
	Tenant port.Tenant
	Method string // Context.Type.Method; "" — not a call of one
}

// WithCall puts the call into the context.
func WithCall(ctx context.Context, tenant port.Tenant, method string) context.Context {
	return context.WithValue(ctx, callKey{}, Call{Tenant: tenant, Method: method})
}

// CallOf is the call of a context; zero without one.
func CallOf(ctx context.Context) Call {
	c, _ := ctx.Value(callKey{}).(Call)
	return c
}
