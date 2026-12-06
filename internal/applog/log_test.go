package applog

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestParseLevel(t *testing.T) {
	cases := []struct {
		raw  string
		want Level
	}{
		{"", LevelOff},
		{"off", LevelOff},
		{"none", LevelOff},
		{"error", LevelError},
		{"warn", LevelWarn},
		{"WARNING", LevelWarn},
		{"info", LevelInfo},
		{"debug", LevelDebug},
	}
	for _, tc := range cases {
		got, err := ParseLevel(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("ParseLevel(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
		}
	}
	if _, err := ParseLevel("verbose"); err == nil {
		t.Fatal("expected error for invalid level")
	}
}

func TestContextLoggerFilteringAndAttrs(t *testing.T) {
	var buf bytes.Buffer
	ctx := WithLogger(context.Background(), New(&buf, LevelInfo))
	ctx = WithAttrs(ctx, "method", "textDocument/hover", "epoch", uint64(3))

	FromContext(ctx).Debug("hidden debug")
	FromContext(ctx).Info("handled request", "status", "ok")

	out := buf.String()
	if strings.Contains(out, "hidden debug") {
		t.Fatalf("unexpected debug output at info level: %s", out)
	}
	for _, want := range []string{"handled request", "method=textDocument/hover", "epoch=3", "status=ok"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in log output: %s", want, out)
		}
	}
}

func TestOffLoggerProducesNoOutput(t *testing.T) {
	var buf bytes.Buffer
	ctx := WithLogger(context.Background(), New(&buf, LevelOff))
	ctx = WithAttrs(ctx, "scope", "root")
	FromContext(ctx).Error("should not emit")
	if buf.Len() != 0 {
		t.Fatalf("expected silent logger for LevelOff, got %q", buf.String())
	}
}
