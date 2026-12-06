package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInvalidCommandsFail(t *testing.T) {
	for _, args := range [][]string{
		{"lint-official"},
		{"check", "--format", "xml"},
		{"check", "--unsupported"},
		{"version", "surprise"},
	} {
		var out, errOut bytes.Buffer
		if got := Run(args, &out, &errOut); got != 2 {
			t.Fatalf("%v: %d", args, got)
		}
	}
}

func TestSubcommandHelpExitsZeroWithFlagDescriptions(t *testing.T) {
	cases := []struct {
		cmd          string
		wantContains string
	}{
		{"version", "-json"},
		{"explain-config", "-target-version"},
		{"check", "-warnings-as-errors"},
		{"explain-compatibility", "-file"},
		{"render-check", "-profile"},
		{"render-cache", "-remove"},
		{"serve", "-log-level"},
	}
	for _, tc := range cases {
		var out, errOut bytes.Buffer
		got := Run([]string{tc.cmd, "--help"}, &out, &errOut)
		if got != 0 {
			t.Fatalf("%s --help: exit=%d stderr=%q", tc.cmd, got, errOut.String())
		}
		if errOut.Len() != 0 {
			t.Fatalf("%s --help: expected empty stderr, got %q", tc.cmd, errOut.String())
		}
		if !strings.Contains(out.String(), tc.wantContains) {
			t.Fatalf("%s --help: expected %q in help output, got:\n%s", tc.cmd, tc.wantContains, out.String())
		}
	}
}

func TestVersionTextAndJSON(t *testing.T) {
	var textOut, textErr bytes.Buffer
	if got := Run([]string{"version"}, &textOut, &textErr); got != 0 {
		t.Fatalf("version exit=%d stderr=%q", got, textErr.String())
	}
	txt := textOut.String()
	for _, want := range []string{"argocd-ls", "Environment:", runtime.Version(), runtime.GOOS + "/" + runtime.GOARCH, "Catalog:"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("version text missing %q:\n%s", want, txt)
		}
	}

	var jsonOut, jsonErr bytes.Buffer
	if got := Run([]string{"version", "--json"}, &jsonOut, &jsonErr); got != 0 {
		t.Fatalf("version --json exit=%d stderr=%q", got, jsonErr.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(jsonOut.Bytes(), &payload); err != nil {
		t.Fatalf("decode version --json: %v", err)
	}
	if payload["goVersion"] != runtime.Version() {
		t.Fatalf("goVersion=%v want %s", payload["goVersion"], runtime.Version())
	}
	if payload["platform"] != runtime.GOOS+"/"+runtime.GOARCH {
		t.Fatalf("platform=%v want %s", payload["platform"], runtime.GOOS+"/"+runtime.GOARCH)
	}
}

func TestExplainConfigDeprecations(t *testing.T) {
	runExplain := func(t *testing.T, configYAML string) map[string]any {
		t.Helper()
		dir := t.TempDir()
		if configYAML != "" {
			if err := os.WriteFile(filepath.Join(dir, ".argocd-ls.yaml"), []byte(configYAML), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		var out, errOut bytes.Buffer
		if got := Run([]string{"explain-config", "--root", dir}, &out, &errOut); got != 0 {
			t.Fatalf("explain-config exit=%d stderr=%q", got, errOut.String())
		}
		var m map[string]any
		if err := json.Unmarshal(out.Bytes(), &m); err != nil {
			t.Fatalf("decode explain-config: %v", err)
		}
		return m
	}

	t.Run("no config omits deprecations", func(t *testing.T) {
		m := runExplain(t, "")
		if _, ok := m["deprecations"]; ok {
			t.Fatalf("expected deprecations omitted when no config exists, got %v", m["deprecations"])
		}
	})

	t.Run("v2 config omits deprecations", func(t *testing.T) {
		m := runExplain(t, "schemaVersion: 2\ntargetVersion: auto\n")
		if _, ok := m["deprecations"]; ok {
			t.Fatalf("expected deprecations omitted for v2 config, got %v", m["deprecations"])
		}
	})

	t.Run("v1 config reports legacy deprecation", func(t *testing.T) {
		m := runExplain(t, "schemaVersion: 1\ntargetVersion: auto\n")
		deps, ok := m["deprecations"].([]any)
		if !ok || len(deps) != 1 {
			t.Fatalf("expected 1 deprecation for v1 config, got %v", m["deprecations"])
		}
		first := deps[0].(map[string]any)
		if first["code"] != "CONFIG_SCHEMA_V1_LEGACY" {
			t.Fatalf("expected CONFIG_SCHEMA_V1_LEGACY, got %v", first)
		}
	})

	t.Run("omitted schemaVersion reports deprecation", func(t *testing.T) {
		m := runExplain(t, "targetVersion: auto\n")
		deps, ok := m["deprecations"].([]any)
		if !ok || len(deps) != 1 {
			t.Fatalf("expected 1 deprecation for omitted schemaVersion, got %v", m["deprecations"])
		}
		first := deps[0].(map[string]any)
		if first["code"] != "CONFIG_SCHEMA_VERSION_OMITTED" {
			t.Fatalf("expected CONFIG_SCHEMA_VERSION_OMITTED, got %v", first)
		}
	})
}

func TestServeFlagValidation(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		env      map[string]string
		wantText string
	}{
		{
			name:     "invalid log level flag",
			args:     []string{"serve", "--stdio", "--log-level", "verbose"},
			wantText: "invalid log level",
		},
		{
			name:     "non-loopback pprof flag",
			args:     []string{"serve", "--stdio", "--pprof", "0.0.0.0:6060"},
			wantText: "loopback",
		},
		{
			name:     "invalid log level env",
			args:     []string{"serve", "--stdio"},
			env:      map[string]string{"ARGOCD_LS_LOG_LEVEL": "bogus"},
			wantText: "invalid log level",
		},
		{
			name:     "non-loopback pprof env",
			args:     []string{"serve", "--stdio"},
			env:      map[string]string{"ARGOCD_LS_PPROF": "192.168.1.5:6060"},
			wantText: "loopback",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			var out, errOut bytes.Buffer
			if got := Run(tc.args, &out, &errOut); got != 2 {
				t.Fatalf("expected exit 2, got %d (stderr=%q)", got, errOut.String())
			}
			if !strings.Contains(errOut.String(), tc.wantText) {
				t.Fatalf("expected %q in stderr, got %q", tc.wantText, errOut.String())
			}
		})
	}
}
