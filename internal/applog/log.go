package applog

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
)

type Level int

const (
	LevelOff Level = iota
	LevelError
	LevelWarn
	LevelInfo
	LevelDebug
)

type ctxKey struct{}

var discardLogger = slog.New(slog.DiscardHandler)

func (l Level) String() string {
	switch l {
	case LevelError:
		return "error"
	case LevelWarn:
		return "warn"
	case LevelInfo:
		return "info"
	case LevelDebug:
		return "debug"
	default:
		return "off"
	}
}

func (l Level) slogLevel() slog.Level {
	switch l {
	case LevelError:
		return slog.LevelError
	case LevelWarn:
		return slog.LevelWarn
	case LevelInfo:
		return slog.LevelInfo
	case LevelDebug:
		return slog.LevelDebug
	default:
		return slog.LevelError + 100
	}
}

func ParseLevel(raw string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "off", "none", "disabled":
		return LevelOff, nil
	case "error":
		return LevelError, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "info":
		return LevelInfo, nil
	case "debug":
		return LevelDebug, nil
	default:
		return LevelOff, fmt.Errorf("invalid log level %q (expected off, error, warn, info, or debug)", raw)
	}
}

func LevelFromEnv() (Level, error) {
	return ParseLevel(os.Getenv("ARGOCD_LS_LOG_LEVEL"))
}

func New(out io.Writer, level Level) *slog.Logger {
	if level == LevelOff || out == nil {
		return discardLogger
	}
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{
		Level: level.slogLevel(),
	}))
}

func Discard() *slog.Logger {
	return discardLogger
}

func WithLogger(ctx context.Context, logger *slog.Logger) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if logger == nil {
		logger = discardLogger
	}
	return context.WithValue(ctx, ctxKey{}, logger)
}

func FromContext(ctx context.Context) *slog.Logger {
	if ctx == nil {
		return discardLogger
	}
	if l, ok := ctx.Value(ctxKey{}).(*slog.Logger); ok && l != nil {
		return l
	}
	return discardLogger
}

func WithAttrs(ctx context.Context, args ...any) context.Context {
	l := FromContext(ctx)
	if l == discardLogger || len(args) == 0 {
		return ctx
	}
	return WithLogger(ctx, l.With(args...))
}
