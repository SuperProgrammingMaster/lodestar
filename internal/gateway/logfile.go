package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// OpenLogFile creates dir/gateway_<start time>.log for this run and deletes the oldest gateway logs so that at most keep remain.
// Until 2026-12-03 the gateway logged to its console only, so no drop of a real player was ever on record (docs/gateway.md "Diagnosing drops").
func OpenLogFile(dir string, now time.Time, keep int) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	name := filepath.Join(dir, "gateway_"+now.Format("20060102_150405")+".log")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	old, _ := filepath.Glob(filepath.Join(dir, "gateway_*.log"))
	slices.Sort(old) // the names sort by time
	for len(old) > keep && keep > 0 {
		if !strings.EqualFold(old[0], name) {
			_ = os.Remove(old[0])
		}
		old = old[1:]
	}
	return f, nil
}

// NewLogHandler writes every record at or above level to file and the same records to console, except the periodic per-player lines
// (healthMsg), which would scroll the console. file may be nil (console only).
func NewLogHandler(console, file io.Writer, level slog.Level) slog.Handler {
	opts := &slog.HandlerOptions{Level: level}
	h := fanoutHandler{console: slog.NewTextHandler(console, opts)}
	if file != nil {
		h.file = slog.NewTextHandler(file, opts)
	}
	return h
}

type fanoutHandler struct {
	console, file slog.Handler
}

func (h fanoutHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.console.Enabled(ctx, l) || (h.file != nil && h.file.Enabled(ctx, l))
}

func (h fanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	if r.Message != healthMsg && h.console.Enabled(ctx, r.Level) {
		errs = append(errs, h.console.Handle(ctx, r.Clone()))
	}
	if h.file != nil && h.file.Enabled(ctx, r.Level) {
		if err := h.file.Handle(ctx, r.Clone()); err != nil {
			errs = append(errs, fmt.Errorf("log file: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (h fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := fanoutHandler{console: h.console.WithAttrs(attrs)}
	if h.file != nil {
		out.file = h.file.WithAttrs(attrs)
	}
	return out
}

func (h fanoutHandler) WithGroup(name string) slog.Handler {
	out := fanoutHandler{console: h.console.WithGroup(name)}
	if h.file != nil {
		out.file = h.file.WithGroup(name)
	}
	return out
}
