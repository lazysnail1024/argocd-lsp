package lsp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/applog"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
)

func TestValidateLoopbackAddr(t *testing.T) {
	valid := []string{
		"127.0.0.1:6060",
		"127.0.0.1:0",
		"127.0.0.2:6060",
		"[::1]:6060",
		"[::1]:0",
		"localhost:6060",
		"LOCALHOST:0",
	}
	for _, addr := range valid {
		if err := ValidateLoopbackAddr(addr); err != nil {
			t.Errorf("ValidateLoopbackAddr(%q) unexpected error: %v", addr, err)
		}
	}

	invalid := []string{
		"",
		"6060",
		":6060",
		"0.0.0.0:6060",
		"[::]:6060",
		"192.168.1.10:6060",
		"10.0.0.1:6060",
		"example.com:6060",
		"not-a-host:6060",
	}
	for _, addr := range invalid {
		if err := ValidateLoopbackAddr(addr); err == nil {
			t.Errorf("ValidateLoopbackAddr(%q) expected error, got nil", addr)
		}
	}
}

func TestServerRejectsNonLoopbackPprof(t *testing.T) {
	var out, errOut bytes.Buffer
	code := RunWithOptions(bytes.NewReader(nil), &out, &errOut, Options{
		PprofAddr: "0.0.0.0:6060",
	})
	if code != 2 {
		t.Fatalf("expected exit code 2 for non-loopback pprof, got %d (stderr=%q)", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "loopback") {
		t.Fatalf("expected loopback error message on stderr, got %q", errOut.String())
	}
}

func frameLSP(t *testing.T, payload any) []byte {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal LSP payload: %v", err)
	}
	return []byte(fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body))
}

func TestServerLifecycleAndStructuredLogs(t *testing.T) {
	var in bytes.Buffer
	in.Write(frameLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"rootUri": workspace.FileURI(t.TempDir()),
		},
	}))
	in.Write(frameLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "shutdown",
	}))
	in.Write(frameLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"method":  "exit",
	}))

	var out, errOut, logBuf bytes.Buffer
	code := RunWithOptions(&in, &out, &errOut, Options{
		Logger: applog.New(&logBuf, applog.LevelDebug),
	})
	if code != 0 {
		t.Fatalf("expected exit code 0, got %d (stderr=%q)", code, errOut.String())
	}
	if errOut.Len() != 0 {
		t.Fatalf("expected empty stderr when custom logger is used, got %q", errOut.String())
	}
	if !strings.Contains(out.String(), `"capabilities"`) {
		t.Fatalf("expected initialize capabilities in stdout, got %q", out.String())
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "lsp server started") || !strings.Contains(logs, "lsp server closed") {
		t.Fatalf("expected lifecycle logs, got %q", logs)
	}
}

func TestServerLoopbackPprofLifecycle(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()

	var out, errOut, logBuf bytes.Buffer
	srv := NewServer(pr, &out, &errOut, Options{
		PprofAddr: "127.0.0.1:0",
		Logger:    applog.New(&logBuf, applog.LevelInfo),
	})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start() with loopback pprof failed: %v", err)
	}
	defer func() {
		_ = pw.Close()
		srv.Close()
	}()

	addr := srv.PprofAddr()
	if addr == "" || !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("expected bound 127.0.0.1 address, got %q", addr)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + addr + "/debug/pprof/")
	if err != nil {
		t.Fatalf("GET /debug/pprof/ failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from /debug/pprof/, got %d", resp.StatusCode)
	}
	if !strings.Contains(logBuf.String(), "pprof diagnostic endpoint started") {
		t.Fatalf("expected pprof startup log, got %q", logBuf.String())
	}
}
