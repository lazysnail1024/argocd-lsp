package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/cli"
	"github.com/lazysnail1024/argocd-lsp/internal/lsp"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
)

const (
	fixtureConfig = "schemaVersion: 1\ntargetVersion: \"3.0.0\"\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
	fixtureApp    = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\nspec:\n  project: team\n  source: {repoURL: https://example.org/repo}\n  destination: {server: https://kubernetes.default.svc, namespace: default}\n"
	fixtureProj   = "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: team\n  namespace: argocd\nspec:\n  sourceRepos: [\"*\"]\n  destinations: [{server: \"*\", namespace: \"*\"}]\n"
)

var (
	repoRoot        string
	e2eBinary       string
	e2eBinarySHA256 string
	nativeHelperBin string
	devtoolBin      string
	sharedSchemas   = analysis.NewSchemaCache(128)
	reportMu        sync.Mutex
	recordedTests   []testRecord
	suiteStartTime  time.Time
)

type testRecord struct {
	Name       string         `json:"name"`
	Transport  string         `json:"transport"`
	DurationMs int64          `json:"durationMs"`
	Passed     bool           `json:"passed"`
	Details    map[string]any `json:"details,omitempty"`
}

type e2eReport struct {
	SchemaVersion int          `json:"schemaVersion"`
	Product       string       `json:"product"`
	Platform      string       `json:"platform"`
	GoVersion     string       `json:"goVersion"`
	BinaryPath    string       `json:"binaryPath"`
	BinarySHA256  string       `json:"binarySHA256"`
	ShortMode     bool         `json:"shortMode"`
	ElapsedMs     int64        `json:"elapsedMs"`
	TestCount     int          `json:"testCount"`
	PassedCount   int          `json:"passedCount"`
	FailedCount   int          `json:"failedCount"`
	Passed        bool         `json:"passed"`
	Tests         []testRecord `json:"tests"`
}

func recordTest(t *testing.T, transport string, details map[string]any) {
	t.Helper()
	start := time.Now()
	t.Cleanup(func() {
		reportMu.Lock()
		defer reportMu.Unlock()
		recordedTests = append(recordedTests, testRecord{
			Name:       t.Name(),
			Transport:  transport,
			DurationMs: time.Since(start).Milliseconds(),
			Passed:     !t.Failed(),
			Details:    details,
		})
	})
}

func TestMain(m *testing.M) {
	suiteStartTime = time.Now()
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "getwd:", err)
		os.Exit(2)
	}
	root, err := filepath.Abs(filepath.Join(wd, "..", ".."))
	if err != nil {
		fmt.Fprintln(os.Stderr, "resolve root:", err)
		os.Exit(2)
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	repoRoot = root

	tmpBinDir, err := os.MkdirTemp("", "argocd-e2e-bins-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mkdtemp:", err)
		os.Exit(2)
	}

	exeSuffix := ""
	if runtime.GOOS == "windows" {
		exeSuffix = ".exe"
	}

	if envBin := os.Getenv("ARGOCD_E2E_BINARY"); envBin != "" {
		abs, err := filepath.Abs(envBin)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ARGOCD_E2E_BINARY:", err)
			os.RemoveAll(tmpBinDir)
			os.Exit(2)
		}
		e2eBinary = abs
	} else {
		e2eBinary = filepath.Join(tmpBinDir, "argocd-ls"+exeSuffix)
		if err := buildGoBinary(repoRoot, e2eBinary, "./cmd/argocd-ls"); err != nil {
			fmt.Fprintln(os.Stderr, "build argocd-ls:", err)
			os.RemoveAll(tmpBinDir)
			os.Exit(2)
		}
	}
	binBytes, err := os.ReadFile(e2eBinary)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read e2e binary:", err)
		os.RemoveAll(tmpBinDir)
		os.Exit(2)
	}
	e2eBinarySHA256 = sha256Hex(binBytes)

	nativeHelperBin = filepath.Join(tmpBinDir, "native-helper"+exeSuffix)
	if err := buildGoBinary(repoRoot, nativeHelperBin, "./tests/native_helper"); err != nil {
		fmt.Fprintln(os.Stderr, "build native_helper:", err)
		os.RemoveAll(tmpBinDir)
		os.Exit(2)
	}

	devtoolBin = filepath.Join(tmpBinDir, "devtool"+exeSuffix)
	if err := buildGoBinary(repoRoot, devtoolBin, "./tools/devtool"); err != nil {
		fmt.Fprintln(os.Stderr, "build devtool:", err)
		os.RemoveAll(tmpBinDir)
		os.Exit(2)
	}

	code := m.Run()
	writeReport(code)
	os.RemoveAll(tmpBinDir)
	os.Exit(code)
}

func buildGoBinary(root, output, pkg string) error {
	cmd := exec.Command("go", "build", "-mod=vendor", "-buildvcs=false", "-trimpath", "-o", output, pkg)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, string(out))
	}
	return nil
}

func writeReport(exitCode int) {
	reportPath := os.Getenv("ARGOCD_E2E_REPORT")
	if reportPath == "" {
		return
	}
	reportMu.Lock()
	tests := append([]testRecord(nil), recordedTests...)
	reportMu.Unlock()
	sort.Slice(tests, func(i, j int) bool { return tests[i].Name < tests[j].Name })
	passedCount := 0
	failedCount := 0
	for _, r := range tests {
		if r.Passed {
			passedCount++
		} else {
			failedCount++
		}
	}
	rep := e2eReport{
		SchemaVersion: 1,
		Product:       "argo-cd",
		Platform:      runtime.GOOS + "/" + runtime.GOARCH,
		GoVersion:     runtime.Version(),
		BinaryPath:    e2eBinary,
		BinarySHA256:  e2eBinarySHA256,
		ShortMode:     testing.Short(),
		ElapsedMs:     time.Since(suiteStartTime).Milliseconds(),
		TestCount:     len(tests),
		PassedCount:   passedCount,
		FailedCount:   failedCount,
		Passed:        exitCode == 0 && len(tests) > 0 && failedCount == 0,
		Tests:         tests,
	}
	if err := os.MkdirAll(filepath.Dir(reportPath), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "mkdir report dir:", err)
		return
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "marshal report:", err)
		return
	}
	data = append(data, '\n')
	if err := os.WriteFile(reportPath, data, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write report:", err)
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return sha256Hex(b)
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir
	}
	return resolved
}

func writeFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func fileURI(path string) string {
	return workspace.FileURI(path)
}

func runCLISubprocess(t *testing.T, cwd string, envExtra []string, args ...string) (int, []byte, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e2eBinary, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = append(os.Environ(), envExtra...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			t.Fatalf("run %v failed: %v (stderr=%s)", args, err, stderr.String())
		}
	}
	return exitCode, stdout.Bytes(), stderr.Bytes()
}

func runCLIInProc(args ...string) (int, []byte, []byte) {
	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(args, &stdout, &stderr, cli.Options{SchemaCache: sharedSchemas})
	return code, stdout.Bytes(), stderr.Bytes()
}

type lspClientOpts struct {
	Snippets           *bool
	DocumentChanges    *bool
	ShowDocument       *bool
	CodeActionLiterals *bool
	DynamicWatch       bool
	TargetVersion      string
	Trace              bool
	ColdSchemas        bool
	Renderer           lsp.Renderer
	ServerRequest      func(msg map[string]any) (any, error)
}

type lspClient struct {
	t           *testing.T
	inWriter    io.WriteCloser
	outReader   io.ReadCloser
	stderrBuf   *lockedBuffer
	proc        *exec.Cmd
	inprocDone  chan int
	mu          sync.Mutex
	writeMu     sync.Mutex
	seq         int
	incoming    chan map[string]any
	pending     []map[string]any
	allMessages []map[string]any
	hostReqs    []map[string]any
	serverReqFn func(map[string]any) (any, error)
	closed      bool
	exitCode    int
	readerDone  chan struct{}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func boolPtr(v bool) *bool { return &v }

func newInProcLSP(t *testing.T, roots []string, opts lspClientOpts) *lspClient {
	t.Helper()
	srvIn, cliOut := io.Pipe()
	cliIn, srvOut := io.Pipe()
	stderr := &lockedBuffer{}
	done := make(chan int, 1)
	cache := sharedSchemas
	if opts.ColdSchemas {
		cache = nil
	}
	go func() {
		code := lsp.RunWithOptions(srvIn, srvOut, stderr, lsp.Options{
			Renderer:    opts.Renderer,
			SchemaCache: cache,
			Trace:       opts.Trace,
		})
		_ = srvOut.Close()
		done <- code
	}()
	c := &lspClient{
		t:           t,
		inWriter:    cliOut,
		outReader:   cliIn,
		stderrBuf:   stderr,
		inprocDone:  done,
		seq:         10,
		incoming:    make(chan map[string]any, 256),
		serverReqFn: opts.ServerRequest,
		readerDone:  make(chan struct{}),
	}
	c.startAndInitialize(roots, opts)
	return c
}

func newSubprocessLSP(t *testing.T, roots []string, opts lspClientOpts) *lspClient {
	t.Helper()
	cmd := exec.Command(e2eBinary, "serve", "--stdio")
	env := os.Environ()
	if opts.Trace {
		env = append(env, "ARGOCD_LS_TRACE=1")
	}
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start argocd-ls serve: %v", err)
	}
	c := &lspClient{
		t:           t,
		inWriter:    stdin,
		outReader:   stdout,
		stderrBuf:   stderr,
		proc:        cmd,
		seq:         10,
		incoming:    make(chan map[string]any, 256),
		serverReqFn: opts.ServerRequest,
		readerDone:  make(chan struct{}),
	}
	c.startAndInitialize(roots, opts)
	return c
}

func (c *lspClient) startAndInitialize(roots []string, opts lspClientOpts) {
	c.t.Helper()
	go c.readLoop()
	c.t.Cleanup(func() {
		if !c.closed {
			_ = c.Close()
		}
	})

	docChanges := true
	if opts.DocumentChanges != nil {
		docChanges = *opts.DocumentChanges
	}
	caps := map[string]any{
		"workspace": map[string]any{
			"workspaceEdit": map[string]any{"documentChanges": docChanges},
		},
		"textDocument": map[string]any{
			"publishDiagnostics": map[string]any{"versionSupport": true},
		},
	}
	if opts.DynamicWatch {
		caps["workspace"].(map[string]any)["didChangeWatchedFiles"] = map[string]any{"dynamicRegistration": true}
	}
	if opts.Snippets != nil {
		caps["textDocument"].(map[string]any)["completion"] = map[string]any{
			"completionItem": map[string]any{"snippetSupport": *opts.Snippets},
		}
	}
	if opts.CodeActionLiterals != nil && *opts.CodeActionLiterals {
		caps["textDocument"].(map[string]any)["codeAction"] = map[string]any{
			"codeActionLiteralSupport": map[string]any{
				"codeActionKind": map[string]any{"valueSet": []string{"quickfix", "source", "source.openReferenceCandidate"}},
			},
		}
	}
	if opts.ShowDocument != nil {
		caps["window"] = map[string]any{"showDocument": map[string]any{"support": *opts.ShowDocument}}
	}
	folders := make([]map[string]any, 0, len(roots))
	for _, r := range roots {
		folders = append(folders, map[string]any{"uri": fileURI(r), "name": filepath.Base(r)})
	}
	params := map[string]any{
		"processId":        nil,
		"workspaceFolders": folders,
		"capabilities":     caps,
	}
	if len(roots) > 0 {
		params["rootUri"] = fileURI(roots[0])
	}
	if opts.TargetVersion != "" {
		params["initializationOptions"] = map[string]any{"targetVersion": opts.TargetVersion}
	}
	c.sendRaw("initialize", params, 1)
	resp, err := c.Wait(func(m map[string]any) bool { return jsonIDEquals(m["id"], 1) }, 15*time.Second)
	if err != nil {
		c.t.Fatalf("initialize failed: %v (stderr=%s)", err, c.stderrBuf.String())
	}
	if resp["error"] != nil {
		c.t.Fatalf("initialize error: %v", resp["error"])
	}
	c.Notify("initialized", map[string]any{})
}

func (c *lspClient) readLoop() {
	defer close(c.readerDone)
	br := bufio.NewReader(c.outReader)
	for {
		contentLength := -1
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				if !errors.Is(err, io.EOF) {
					c.incoming <- map[string]any{"_readerError": err.Error()}
				}
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			k, v, ok := strings.Cut(line, ":")
			if ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
				n, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil {
					c.incoming <- map[string]any{"_readerError": err.Error()}
					return
				}
				contentLength = n
			}
		}
		if contentLength < 0 {
			c.incoming <- map[string]any{"_readerError": "missing Content-Length"}
			return
		}
		body := make([]byte, contentLength)
		if _, err := io.ReadFull(br, body); err != nil {
			c.incoming <- map[string]any{"_readerError": err.Error()}
			return
		}
		var msg map[string]any
		if err := json.Unmarshal(body, &msg); err != nil {
			c.incoming <- map[string]any{"_readerError": err.Error()}
			return
		}
		c.mu.Lock()
		c.allMessages = append(c.allMessages, msg)
		c.mu.Unlock()
		if _, hasMethod := msg["method"]; hasMethod && msg["id"] != nil {
			c.mu.Lock()
			c.hostReqs = append(c.hostReqs, msg)
			c.mu.Unlock()
			if c.serverReqFn != nil {
				res, err := c.serverReqFn(msg)
				reply := map[string]any{"jsonrpc": "2.0", "id": msg["id"]}
				if err != nil {
					reply["error"] = map[string]any{"code": -32603, "message": err.Error()}
				} else {
					reply["result"] = res
				}
				_ = c.writeFrame(reply)
				continue
			}
		}
		c.incoming <- msg
	}
}

func (c *lspClient) writeFrame(msg map[string]any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	frame := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = io.WriteString(c.inWriter, frame)
	return err
}

func (c *lspClient) sendRaw(method string, params any, id any) {
	if method == "textDocument/didOpen" || method == "textDocument/didChange" || method == "textDocument/didClose" ||
		method == "workspace/didChangeConfiguration" || method == "workspace/didChangeWatchedFiles" || method == "workspace/didChangeWorkspaceFolders" {
		c.pruneStaleDiagnostics(params)
	}
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	if id != nil {
		msg["id"] = id
	}
	if err := c.writeFrame(msg); err != nil {
		c.t.Fatalf("write LSP frame %s: %v", method, err)
	}
}

func (c *lspClient) pruneStaleDiagnostics(params any) {
	for {
		select {
		case m := <-c.incoming:
			c.pending = append(c.pending, m)
		default:
			goto drained
		}
	}
drained:
	var targetURI string
	if pm, ok := params.(map[string]any); ok {
		if td, ok := pm["textDocument"].(map[string]any); ok {
			targetURI, _ = td["uri"].(string)
		}
	}
	kept := c.pending[:0]
	for _, m := range c.pending {
		if m["method"] == "textDocument/publishDiagnostics" {
			if targetURI == "" {
				continue
			}
			if p, ok := m["params"].(map[string]any); ok && p["uri"] == targetURI {
				continue
			}
		}
		kept = append(kept, m)
	}
	c.pending = kept
}

func (c *lspClient) Notify(method string, params any) {
	c.sendRaw(method, params, nil)
}

func (c *lspClient) Request(method string, params any) map[string]any {
	c.t.Helper()
	c.seq++
	id := c.seq
	c.sendRaw(method, params, id)
	resp, err := c.Wait(func(m map[string]any) bool { return jsonIDEquals(m["id"], id) }, 15*time.Second)
	if err != nil {
		c.t.Fatalf("LSP request %s (id=%d): %v (stderr=%s)", method, id, err, c.stderrBuf.String())
	}
	return resp
}

func (c *lspClient) RequestSettled(method string, params any) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		resp := c.Request(method, params)
		errObj, _ := resp["error"].(map[string]any)
		if errObj == nil || time.Now().After(deadline) {
			return resp
		}
		code := intFromAny(errObj["code"])
		if code != -32801 && code != -32803 {
			return resp
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (c *lspClient) Open(path, text string, version int) {
	c.Notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri":        fileURI(path),
			"languageId": "yaml",
			"version":    version,
			"text":       text,
		},
	})
}

func (c *lspClient) Change(path, text string, version int) {
	c.Notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": fileURI(path), "version": version},
		"contentChanges": []map[string]any{{"text": text}},
	})
}

func (c *lspClient) ChangeRange(path string, version int, rng map[string]any, text string) {
	c.Notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": fileURI(path), "version": version},
		"contentChanges": []map[string]any{{"range": rng, "text": text}},
	})
}

func (c *lspClient) CloseDoc(path string) {
	c.Notify("textDocument/didClose", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(path)},
	})
}

func (c *lspClient) WaitDiagnostics(path string, version int, scope string) []map[string]any {
	c.t.Helper()
	if scope == "" {
		scope = "workspace"
	}
	wantURI := fileURI(path)
	msg, err := c.Wait(func(m map[string]any) bool {
		if m["method"] != "textDocument/publishDiagnostics" {
			return false
		}
		p, _ := m["params"].(map[string]any)
		if p["uri"] != wantURI {
			return false
		}
		if p["version"] == nil || intFromAny(p["version"]) != version {
			return false
		}
		gotScope, _ := p["x-argocd-analysis-scope"].(string)
		if gotScope == "" {
			gotScope = "workspace"
		}
		return gotScope == scope
	}, 15*time.Second)
	if err != nil {
		c.t.Fatalf("WaitDiagnostics(%s, v=%d, scope=%s): %v (stderr=%s)", path, version, scope, err, c.stderrBuf.String())
	}
	return mapSlice(msg["params"].(map[string]any)["diagnostics"])
}

func (c *lspClient) Wait(pred func(map[string]any) bool, timeout time.Duration) (map[string]any, error) {
	for i, m := range c.pending {
		if errStr, ok := m["_readerError"].(string); ok {
			return nil, errors.New(errStr)
		}
		if pred(m) {
			c.pending = append(c.pending[:i], c.pending[i+1:]...)
			return m, nil
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case m := <-c.incoming:
			if errStr, ok := m["_readerError"].(string); ok {
				return nil, errors.New(errStr)
			}
			if pred(m) {
				return m, nil
			}
			c.pending = append(c.pending, m)
		case <-timer.C:
			return nil, fmt.Errorf("LSP response deadline after %s", timeout)
		}
	}
}

func (c *lspClient) Messages() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.allMessages...)
}

func (c *lspClient) HostRequests() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.hostReqs...)
}

func (c *lspClient) WorkRecords() []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(c.stderrBuf.String(), "\n") {
		if strings.HasPrefix(line, "argocd-work ") {
			var rec map[string]any
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "argocd-work ")), &rec) == nil {
				out = append(out, rec)
			}
		}
	}
	return out
}

func (c *lspClient) AnalysisTraces() []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(c.stderrBuf.String(), "\n") {
		if strings.HasPrefix(line, "argocd-analysis ") {
			var rec map[string]any
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "argocd-analysis ")), &rec) == nil {
				out = append(out, rec)
			}
		}
	}
	return out
}

func (c *lspClient) Close() int {
	if c.closed {
		return c.exitCode
	}
	c.closed = true
	c.seq++
	shutID := c.seq
	_ = c.writeFrame(map[string]any{"jsonrpc": "2.0", "id": shutID, "method": "shutdown", "params": map[string]any{}})
	_, _ = c.Wait(func(m map[string]any) bool { return jsonIDEquals(m["id"], shutID) }, 5*time.Second)
	_ = c.writeFrame(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	_ = c.inWriter.Close()
	if c.inprocDone != nil {
		select {
		case code := <-c.inprocDone:
			c.exitCode = code
		case <-time.After(5 * time.Second):
			c.exitCode = -1
		}
	} else if c.proc != nil {
		waitCh := make(chan error, 1)
		go func() { waitCh <- c.proc.Wait() }()
		select {
		case err := <-waitCh:
			if err == nil {
				c.exitCode = 0
			} else if ee, ok := err.(*exec.ExitError); ok {
				c.exitCode = ee.ExitCode()
			} else {
				c.exitCode = -1
			}
		case <-time.After(5 * time.Second):
			_ = c.proc.Process.Kill()
			<-waitCh
			c.exitCode = -1
		}
	}
	<-c.readerDone
	return c.exitCode
}

func jsonIDEquals(raw any, want int) bool {
	if raw == nil {
		return false
	}
	return intFromAny(raw) == want
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	default:
		return -999999
	}
}

func mapSlice(v any) []map[string]any {
	raw, _ := v.([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func positionUTF16(text string, byteOffset int) map[string]any {
	prefix := text[:byteOffset]
	line := strings.Count(prefix, "\n")
	lastNL := strings.LastIndexByte(prefix, '\n')
	linePrefix := prefix[lastNL+1:]
	col := len(utf16.Encode([]rune(linePrefix)))
	return map[string]any{"line": line, "character": col}
}

func offsetUTF16(text string, pos map[string]any) int {
	wantLine := intFromAny(pos["line"])
	wantCol := intFromAny(pos["character"])
	line := 0
	lineStart := 0
	for i := 0; i < len(text) && line < wantLine; i++ {
		if text[i] == '\n' {
			line++
			lineStart = i + 1
		}
	}
	if line < wantLine {
		return len(text)
	}
	lineEnd := strings.IndexByte(text[lineStart:], '\n')
	var lineStr string
	if lineEnd < 0 {
		lineStr = text[lineStart:]
	} else {
		lineStr = text[lineStart : lineStart+lineEnd+1]
	}
	col := 0
	byteIdx := 0
	for idx, r := range lineStr {
		if col >= wantCol {
			byteIdx = idx
			return lineStart + byteIdx
		}
		col += len(utf16.Encode([]rune{r}))
		byteIdx = idx + len(string(r))
	}
	return lineStart + byteIdx
}

func applyTextEdits(text string, edits []map[string]any) string {
	type spanEdit struct {
		start, end int
		newText    string
	}
	spans := make([]spanEdit, 0, len(edits))
	for _, e := range edits {
		rng := e["range"].(map[string]any)
		a := offsetUTF16(text, rng["start"].(map[string]any))
		b := offsetUTF16(text, rng["end"].(map[string]any))
		nt, _ := e["newText"].(string)
		spans = append(spans, spanEdit{start: a, end: b, newText: nt})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start > spans[j].start })
	res := text
	for _, sp := range spans {
		res = res[:sp.start] + sp.newText + res[sp.end:]
	}
	return res
}

func hasDiagCode(diags []map[string]any, code string) bool {
	for _, d := range diags {
		if d["code"] == code {
			return true
		}
	}
	return false
}
