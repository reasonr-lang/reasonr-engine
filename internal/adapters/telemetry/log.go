package telemetry

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"

	"github.com/tycheg/reasonr-engine/kind/obs"
)

// Logger returns a logger in the format format (text, json) with the level
// level (debug, info, warn, error, critical, fatal; "" — obs.DefaultLevel)
// writing to w. Every line names its process: the host and the process id.
func Logger(w io.Writer, format, level string) (*slog.Logger, error) {
	if level == "" {
		level = obs.DefaultLevel
	}
	lv, err := obs.ParseLevel(level)
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}
	opts := &slog.HandlerOptions{Level: lv, ReplaceAttr: obs.ReplaceLevel}
	var h slog.Handler
	switch format {
	case "", "text":
		h = slog.NewTextHandler(w, opts)
	case "json":
		h = slog.NewJSONHandler(w, opts)
	default:
		return nil, fmt.Errorf("telemetry: unknown log format %q (text, json)", format)
	}
	return slog.New(h).With("process", Process()), nil
}

// Process names this process in the logs: the host and the process id.
func Process() string {
	host, _ := os.Hostname()
	return host + "/" + strconv.Itoa(os.Getpid())
}

// Discard is a logger that writes nothing.
func Discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
