package e2e_test

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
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
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
)

type (
	M          = map[string]any
	testRecord struct {
		Name       string `json:"name"`
		Transport  string `json:"transport"`
		DurationMs int64  `json:"durationMs"`
		Passed     bool   `json:"passed"`
		Details    M      `json:"details,omitempty"`
	}
	lspClientOpts struct {
		Snippets, DocumentChanges, ShowDocument, CodeActionLiterals *bool
		DynamicWatch, Trace, ColdSchemas                            bool
		TargetVersion                                               string
		Renderer                                                    lsp.Renderer
		ServerRequest                                               func(M) (any, error)
	}
	lockedBuffer struct {
		mu  sync.Mutex
		buf bytes.Buffer
	}
	lspClient struct {
		t                          *testing.T
		inWriter                   io.WriteCloser
		outReader                  io.ReadCloser
		stderrBuf                  *lockedBuffer
		proc                       *exec.Cmd
		inprocDone                 chan int
		mu, writeMu                sync.Mutex
		seq, exitCode              int
		incoming                   chan M
		pending, allMsgs, hostReqs []M
		serverReqFn                func(M) (any, error)
		closed                     bool
		readerDone                 chan struct{}
	}
	failingWriter struct{}
)

const (
	fixtureConfig = "schemaVersion: 1\ntargetVersion: \"3.0.0\"\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
	fixtureApp    = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\nspec:\n  project: team\n  source: {repoURL: https://example.org/repo}\n  destination: {server: https://kubernetes.default.svc, namespace: default}\n"
	fixtureProj   = "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: team\n  namespace: argocd\nspec:\n  sourceRepos: [\"*\"]\n  destinations: [{server: \"*\", namespace: \"*\"}]\n"
)

var (
	repoRoot, e2eBinary, e2eBinarySHA256, nativeHelperBin, devtoolBin string
	sharedSchemas, reportMu, recordedTests, suiteStartTime            = analysis.NewSchemaCache(128), sync.Mutex{}, []testRecord(nil), time.Time{}
)

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *lockedBuffer) String() string          { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }
func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("simulated stdout write error") }
func recordTest(t *testing.T, transport string, details M) {
	t.Helper()
	start := time.Now()
	t.Cleanup(func() {
		reportMu.Lock()
		recordedTests = append(recordedTests, testRecord{t.Name(), transport, time.Since(start).Milliseconds(), !t.Failed(), details})
		reportMu.Unlock()
	})
}
func TestMain(m *testing.M) {
	suiteStartTime = time.Now()
	code, err := func() (code int, err error) {
		defer wt.Catch(&err)
		exe, wd := wt.Pick(runtime.GOOS == "windows", ".exe", ""), wt.Must(os.Getwd())
		root := wt.Must(filepath.Abs(filepath.Join(wd, "..", "..")))
		r, e := filepath.EvalSymlinks(root)
		repoRoot = wt.Pick(e == nil, r, root)
		tmpBinDir := wt.Must(os.MkdirTemp("", "argocd-e2e-bins-"))
		defer os.RemoveAll(tmpBinDir)
		buildBin := func(out, pkg string) {
			cmd := exec.Command("go", "build", "-mod=readonly", "-buildvcs=false", "-trimpath", "-o", out, pkg)
			cmd.Dir, cmd.Env = repoRoot, append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local")
			b, be := cmd.CombinedOutput()
			wt.Reqf(be == nil, "build %s: %v\n%s", pkg, be, string(b))
		}
		if envBin := os.Getenv("ARGOCD_E2E_BINARY"); envBin != "" {
			e2eBinary = wt.Must(filepath.Abs(envBin))
		} else {
			e2eBinary = filepath.Join(tmpBinDir, "argocd-ls"+exe)
			buildBin(e2eBinary, "./cmd/argocd-ls")
		}
		e2eBinarySHA256, nativeHelperBin, devtoolBin = wt.SHA256Hex(wt.Must(os.ReadFile(e2eBinary))), filepath.Join(tmpBinDir, "native-helper"+exe), filepath.Join(tmpBinDir, "devtool"+exe)
		buildBin(nativeHelperBin, "./tests/native_helper")
		buildBin(devtoolBin, "./tools/devtool")
		code = m.Run()
		if reportPath := os.Getenv("ARGOCD_E2E_REPORT"); reportPath != "" {
			reportMu.Lock()
			tests := slices.Clone(recordedTests)
			reportMu.Unlock()
			slices.SortFunc(tests, func(a, b testRecord) int { return cmp.Compare(a.Name, b.Name) })
			passed := 0
			wt.Each(tests, func(rec testRecord) { passed += wt.B2i(rec.Passed) })
			rep := M{"schemaVersion": 1, "product": "argo-cd", "platform": runtime.GOOS + "/" + runtime.GOARCH, "goVersion": runtime.Version(), "binaryPath": e2eBinary, "binarySHA256": e2eBinarySHA256, "shortMode": testing.Short(), "elapsedMs": time.Since(suiteStartTime).Milliseconds(), "testCount": len(tests), "passedCount": passed, "failedCount": len(tests) - passed, "passed": code == 0 && len(tests) > 0 && passed == len(tests), "tests": tests}
			if data, je := json.MarshalIndent(rep, "", "  "); je == nil && os.MkdirAll(filepath.Dir(reportPath), 0o755) == nil {
				_ = os.WriteFile(reportPath, append(data, '\n'), 0o644)
			}
		}
		return code, nil
	}()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(2)
	}
	os.Exit(code)
}
func need(t *testing.T, ok bool, f string, a ...any) {
	t.Helper()
	wt.DoIf(!ok, func() { t.Fatalf(f, a...) })
}
func noErr(t *testing.T, err error) { t.Helper(); need(t, err == nil, "%v", err) }
func eq(t *testing.T, got, want any, label string) {
	t.Helper()
	need(t, reflect.DeepEqual(got, want), "%s: got=%#v want=%#v", label, got, want)
}
func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, e := os.ReadFile(p)
	noErr(t, e)
	return string(b)
}
func mustUnmarshal[T any](t *testing.T, data []byte) (v T) {
	t.Helper()
	need(t, json.Unmarshal(data, &v) == nil, "unmarshal failed: body=%s", string(data))
	return v
}
func mustReadJSON[T any](t *testing.T, p string) T {
	t.Helper()
	return mustUnmarshal[T](t, []byte(mustRead(t, p)))
}
func toJSON(v any) string           { b, _ := json.Marshal(v); return string(b) }
func toJSONIndent(v any) string     { b, _ := json.MarshalIndent(v, "", "  "); return string(b) + "\n" }
func fileURI(p string) string       { return workspace.FileURI(p) }
func jpath(root, rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }
func boolPtr(v bool) *bool          { return &v }
func deepCloneMap(m M) (out M)      { _ = json.Unmarshal([]byte(toJSON(m)), &out); return }
func realTempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	r, err := filepath.EvalSymlinks(d)
	return wt.Pick(err == nil, r, d)
}
func writeFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	p := jpath(root, rel)
	noErr(t, cmp.Or(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(content), 0o600)))
	return p
}
func setupWS(t *testing.T, files map[string]string) string {
	t.Helper()
	ws := realTempDir(t)
	for rel, body := range files {
		writeFile(t, ws, rel, body)
	}
	return ws
}
func runBin(t *testing.T, bin, cwd string, envExtra []string, args ...string) (int, []byte, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd, stdout, stderr := exec.CommandContext(ctx, bin, args...), &bytes.Buffer{}, &bytes.Buffer{}
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = cwd, append(os.Environ(), envExtra...), stdout, stderr
	if err := cmd.Run(); err != nil {
		ee := (*exec.ExitError)(nil)
		need(t, errors.As(err, &ee), "run %s %v failed: %v (stderr=%s)", bin, args, err, stderr.String())
		return ee.ExitCode(), stdout.Bytes(), stderr.Bytes()
	}
	return 0, stdout.Bytes(), stderr.Bytes()
}
func runCLIInProc(args ...string) (int, []byte, []byte) {
	stdout, stderr := bytes.Buffer{}, bytes.Buffer{}
	return cli.RunWithOptions(args, &stdout, &stderr, cli.Options{SchemaCache: sharedSchemas}), stdout.Bytes(), stderr.Bytes()
}
func checkCLI(t *testing.T, args ...string) (int, M, []byte) {
	t.Helper()
	ec, out, errOut := runCLIInProc(args...)
	return ec, mustUnmarshal[M](t, out), errOut
}
func checkSub(t *testing.T, cwd string, env []string, args ...string) (int, M, []byte) {
	t.Helper()
	ec, out, errOut := runBin(t, e2eBinary, cwd, env, args...)
	return ec, mustUnmarshal[M](t, out), errOut
}
func startLSP(t *testing.T, roots []string, subproc bool, opts lspClientOpts) *lspClient {
	t.Helper()
	c := &lspClient{t: t, stderrBuf: &lockedBuffer{}, seq: 10, incoming: make(chan M, 256), serverReqFn: opts.ServerRequest, readerDone: make(chan struct{})}
	if subproc {
		c.proc = exec.Command(e2eBinary, "serve", "--stdio")
		wt.Set(&c.proc.Env, opts.Trace, append(os.Environ(), "ARGOCD_LS_TRACE=1"))
		var e1, e2 error
		c.inWriter, e1 = c.proc.StdinPipe()
		c.outReader, e2 = c.proc.StdoutPipe()
		c.proc.Stderr = c.stderrBuf
		noErr(t, cmp.Or(e1, e2, c.proc.Start()))
	} else {
		srvIn, cliOut := io.Pipe()
		cliIn, srvOut := io.Pipe()
		c.inWriter, c.outReader, c.inprocDone = cliOut, cliIn, make(chan int, 1)
		go func() {
			c.inprocDone <- lsp.RunWithOptions(srvIn, srvOut, c.stderrBuf, lsp.Options{Renderer: opts.Renderer, SchemaCache: wt.Pick(opts.ColdSchemas, nil, sharedSchemas), Trace: opts.Trace})
			_ = srvOut.Close()
		}()
	}
	go c.readLoop()
	t.Cleanup(func() { need(t, c.Close() == 0, "close exit=%d", c.exitCode) })
	wsCaps, tdCaps := M{"workspaceEdit": M{"documentChanges": opts.DocumentChanges == nil || *opts.DocumentChanges}}, M{"publishDiagnostics": M{"versionSupport": true}}
	wt.SetIf(opts.DynamicWatch, wsCaps, "didChangeWatchedFiles", any(M{"dynamicRegistration": true}))
	wt.SetIf(opts.Snippets != nil, tdCaps, "completion", any(M{"completionItem": M{"snippetSupport": opts.Snippets != nil && *opts.Snippets}}))
	wt.SetIf(opts.CodeActionLiterals != nil && *opts.CodeActionLiterals, tdCaps, "codeAction", any(M{"codeActionLiteralSupport": M{"codeActionKind": M{"valueSet": []string{"quickfix", "source", "source.openReferenceCandidate"}}}}))
	caps := M{"workspace": wsCaps, "textDocument": tdCaps}
	wt.SetIf(opts.ShowDocument != nil, caps, "window", any(M{"showDocument": M{"support": opts.ShowDocument != nil && *opts.ShowDocument}}))
	params := M{"processId": nil, "workspaceFolders": wt.Map(roots, func(r string) M { return M{"uri": fileURI(r), "name": filepath.Base(r)} }), "capabilities": caps}
	wt.DoIf(len(roots) > 0, func() { params["rootUri"] = fileURI(roots[0]) })
	wt.SetIf(opts.TargetVersion != "", params, "initializationOptions", any(M{"targetVersion": opts.TargetVersion}))
	c.sendRaw("initialize", params, 1)
	resp, err := c.Wait(func(m M) bool { return jsonIDEquals(m["id"], 1) }, 15*time.Second)
	need(t, err == nil && resp["error"] == nil, "initialize failed: err=%v resp=%v stderr=%s", err, resp, c.stderrBuf.String())
	c.Notify("initialized", M{})
	return c
}
func (c *lspClient) readLoop() {
	defer close(c.readerDone)
	for br := bufio.NewReader(c.outReader); ; {
		msg, err := func() (msg M, err error) {
			defer wt.Catch(&err)
			n := -1
			for line := strings.TrimRight(wt.Must(br.ReadString('\n')), "\r\n"); line != ""; line = strings.TrimRight(wt.Must(br.ReadString('\n')), "\r\n") {
				if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
					n = wt.Must(strconv.Atoi(strings.TrimSpace(v)))
				}
			}
			wt.Reqf(n >= 0, "missing Content-Length")
			body := make([]byte, n)
			wt.Must(io.ReadFull(br, body))
			return msg, json.Unmarshal(body, &msg)
		}()
		if err != nil {
			wt.DoIf(!errors.Is(err, io.EOF), func() { c.incoming <- M{"_readerError": err.Error()} })
			return
		}
		c.mu.Lock()
		_, hasMethod := msg["method"]
		isReq := hasMethod && msg["id"] != nil
		c.allMsgs = append(c.allMsgs, msg)
		wt.AppendIf(&c.hostReqs, isReq, msg)
		c.mu.Unlock()
		if isReq && c.serverReqFn != nil {
			res, rerr := c.serverReqFn(msg)
			_ = c.writeFrame(M{"jsonrpc": "2.0", "id": msg["id"], wt.Pick(rerr != nil, "error", "result"): wt.Pick(rerr != nil, any(M{"code": -32603, "message": fmt.Sprint(rerr)}), res)})
			continue
		}
		c.incoming <- msg
	}
}
func (c *lspClient) writeFrame(msg M) error {
	body, err := json.Marshal(msg)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	wt.DoIf(err == nil, func() { _, err = fmt.Fprintf(c.inWriter, "Content-Length: %d\r\n\r\n%s", len(body), body) })
	return err
}
func (c *lspClient) sendRaw(method string, params, id any) {
	if slices.Contains([]string{"textDocument/didOpen", "textDocument/didChange", "textDocument/didClose", "workspace/didChangeConfiguration", "workspace/didChangeWatchedFiles", "workspace/didChangeWorkspaceFolders"}, method) {
		for drained := false; !drained; {
			select {
			case m := <-c.incoming:
				c.pending = append(c.pending, m)
			default:
				drained = true
			}
		}
		pm, _ := params.(M)
		td, _ := pm["textDocument"].(M)
		targetURI, _ := td["uri"].(string)
		c.pending = slices.DeleteFunc(c.pending, func(m M) bool {
			p, _ := m["params"].(M)
			return m["method"] == "textDocument/publishDiagnostics" && (targetURI == "" || p["uri"] == targetURI)
		})
	}
	msg := M{"jsonrpc": "2.0", "method": method}
	wt.SetIf(params != nil, msg, "params", params)
	wt.SetIf(id != nil, msg, "id", id)
	need(c.t, c.writeFrame(msg) == nil, "write LSP frame %s failed", method)
}
func (c *lspClient) Notify(method string, params any) { c.sendRaw(method, params, nil) }
func (c *lspClient) Request(method string, params any) M {
	c.t.Helper()
	c.seq++
	id := c.seq
	c.sendRaw(method, params, id)
	resp, err := c.Wait(func(m M) bool { return jsonIDEquals(m["id"], id) }, 15*time.Second)
	need(c.t, err == nil, "LSP request %s (id=%d): %v (stderr=%s)", method, id, err, c.stderrBuf.String())
	return resp
}
func (c *lspClient) RequestSettled(method string, params any) M {
	c.t.Helper()
	for dl := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		resp := c.Request(method, params)
		errObj, _ := resp["error"].(M)
		if errObj == nil || time.Now().After(dl) || (intFromAny(errObj["code"]) != -32801 && intFromAny(errObj["code"]) != -32803) {
			return resp
		}
	}
}
func (c *lspClient) ReqList(method string, params any) []M {
	c.t.Helper()
	return mapSlice(c.RequestSettled(method, params)["result"])
}
func (c *lspClient) open(p, s string, v int, wait bool) []M {
	c.t.Helper()
	c.Notify("textDocument/didOpen", M{"textDocument": M{"uri": fileURI(p), "languageId": "yaml", "version": v, "text": s}})
	return wt.Pick(wait, func() []M { return c.WaitDiagnostics(p, v, "") }, func() []M { return nil })()
}
func (c *lspClient) edit(p string, v int, ch M, wait bool) []M {
	c.t.Helper()
	c.Notify("textDocument/didChange", M{"textDocument": M{"uri": fileURI(p), "version": v}, "contentChanges": []M{ch}})
	return wt.Pick(wait, func() []M { return c.WaitDiagnostics(p, v, "") }, func() []M { return nil })()
}
func (c *lspClient) WaitDiagnostics(path string, ver int, scope string) []M {
	c.t.Helper()
	scope, wantURI := cmp.Or(scope, "workspace"), fileURI(path)
	msg, err := c.Wait(func(m M) bool {
		p, _ := m["params"].(M)
		gs, _ := p["x-argocd-analysis-scope"].(string)
		return m["method"] == "textDocument/publishDiagnostics" && p["uri"] == wantURI && p["version"] != nil && intFromAny(p["version"]) == ver && cmp.Or(gs, "workspace") == scope
	}, 15*time.Second)
	need(c.t, err == nil, "WaitDiagnostics(%s, v=%d, scope=%s): %v (stderr=%s)", path, ver, scope, err, c.stderrBuf.String())
	return mapSlice(msg["params"].(M)["diagnostics"])
}
func (c *lspClient) Wait(pred func(M) bool, timeout time.Duration) (M, error) {
	for i, m := range c.pending {
		if e, ok := m["_readerError"].(string); ok {
			return nil, errors.New(e)
		} else if pred(m) {
			c.pending = slices.Delete(c.pending, i, i+1)
			return m, nil
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case m := <-c.incoming:
			if e, ok := m["_readerError"].(string); ok {
				return nil, errors.New(e)
			} else if pred(m) {
				return m, nil
			}
			c.pending = append(c.pending, m)
		case <-timer.C:
			return nil, fmt.Errorf("LSP response deadline after %s", timeout)
		}
	}
}
func (c *lspClient) WorkRecords() (out []M) {
	for _, line := range strings.Split(c.stderrBuf.String(), "\n") {
		if body, ok := strings.CutPrefix(line, "argocd-work "); ok {
			rec := M{}
			wt.AppendIf(&out, json.Unmarshal([]byte(body), &rec) == nil, rec)
		}
	}
	return out
}
func (c *lspClient) CodeActions(path string, start, end M, only ...string) []M {
	ctx := M{"diagnostics": []any{}}
	wt.SetIf(len(only) > 0, ctx, "only", any(only))
	return c.ReqList("textDocument/codeAction", M{"textDocument": M{"uri": fileURI(path)}, "range": M{"start": start, "end": end}, "context": ctx})
}
func (c *lspClient) ResolveDocChange(act M) M {
	return mapSlice(c.Request("codeAction/resolve", act)["result"].(M)["edit"].(M)["documentChanges"])[0]
}
func (c *lspClient) Close() int {
	if c.closed {
		return c.exitCode
	}
	c.closed, c.seq = true, c.seq+1
	shutID := c.seq
	_ = c.writeFrame(M{"jsonrpc": "2.0", "id": shutID, "method": "shutdown", "params": M{}})
	_, _ = c.Wait(func(m M) bool { return jsonIDEquals(m["id"], shutID) }, 5*time.Second)
	_ = c.writeFrame(M{"jsonrpc": "2.0", "method": "exit"})
	_ = c.inWriter.Close()
	exitCh := c.inprocDone
	if exitCh == nil && c.proc != nil {
		exitCh = make(chan int, 1)
		go func() {
			err, ee := c.proc.Wait(), (*exec.ExitError)(nil)
			code := wt.Pick(err == nil, 0, -1)
			wt.DoIf(errors.As(err, &ee), func() { code = ee.ExitCode() })
			exitCh <- code
		}()
	}
	if exitCh != nil {
		select {
		case c.exitCode = <-exitCh:
		case <-time.After(5 * time.Second):
			if c.proc != nil {
				_ = c.proc.Process.Kill()
				<-exitCh
			}
			c.exitCode = -1
		}
	}
	<-c.readerDone
	return c.exitCode
}
func jsonIDEquals(raw any, want int) bool { return raw != nil && intFromAny(raw) == want }
func intFromAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	}
	return -999999
}
func mapSlice(v any) (out []M) {
	raw, _ := v.([]any)
	wt.Each(raw, func(item any) { m, ok := item.(M); wt.AppendIf(&out, ok, m) })
	return out
}
func tdPos(path string, p M) M           { return M{"textDocument": M{"uri": fileURI(path)}, "position": p} }
func pos(line, col int) M                { return M{"line": line, "character": col} }
func rng(l1, c1, l2, c2 int) M           { return M{"start": pos(l1, c1), "end": pos(l2, c2)} }
func posAt(text, needle string, d int) M { return positionUTF16(text, strings.Index(text, needle)+d) }
func positionUTF16(text string, off int) M {
	p := text[:off]
	return M{"line": strings.Count(p, "\n"), "character": len(utf16.Encode([]rune(p[strings.LastIndexByte(p, '\n')+1:])))}
}
func offsetUTF16(text string, p M) (off int) {
	defer wt.CatchStop()
	wantLine, wantCol, lines, start := intFromAny(p["line"]), intFromAny(p["character"]), strings.SplitAfter(text, "\n"), 0
	wt.SetStop(&off, wantLine >= len(lines), len(text))
	wt.Each(lines[:wantLine], func(l string) { start += len(l) })
	col, end := 0, 0
	for idx, r := range lines[wantLine] {
		wt.SetStop(&off, col >= wantCol, start+idx)
		col, end = col+len(utf16.Encode([]rune{r})), idx+len(string(r))
	}
	return start + end
}
func applyTextEdits(text string, edits []M) string {
	type span struct {
		a, b int
		s    string
	}
	spans := wt.Map(edits, func(e M) span {
		r, s := e["range"].(M), ""
		s, _ = e["newText"].(string)
		return span{offsetUTF16(text, r["start"].(M)), offsetUTF16(text, r["end"].(M)), s}
	})
	slices.SortFunc(spans, func(x, y span) int { return cmp.Compare(y.a, x.a) })
	wt.Each(spans, func(sp span) { text = text[:sp.a] + sp.s + text[sp.b:] })
	return text
}
func findItem(items []M, key, val string) M {
	if i := slices.IndexFunc(items, func(it M) bool { return it[key] == val }); i >= 0 {
		return items[i]
	}
	return nil
}
func hasDiagCode(diags []M, code string) bool { return findItem(diags, "code", code) != nil }
func findFix(acts []M, code, newText string) M {
	if i := slices.IndexFunc(acts, func(a M) bool {
		d, ok := a["data"].(M)
		return ok && d["fixCode"] == code && (newText == "" || d["newText"] == newText)
	}); i >= 0 {
		return acts[i]
	}
	return nil
}
func extractStrings(items []M, key string, doSort bool) []string {
	out := wt.Map(items, func(it M) string { return it[key].(string) })
	wt.Call1(doSort, slices.Sort[[]string], out)
	return out
}
func sortedCopy(in []string) []string { out := slices.Clone(in); slices.Sort(out); return out }
func sampleResource(kind string) M {
	appSpec := M{"project": "", "source": M{"repoURL": "https://example.com/repo"}, "destination": M{"server": "https://kubernetes.default.svc", "namespace": "default"}}
	spec := wt.Pick(kind == "AppProject", M{"sourceRepos": []any{"*"}, "destinations": []any{M{"server": "*", "namespace": "*"}}}, wt.Pick(kind == "ApplicationSet", M{"generators": []any{M{"list": M{"elements": []any{}}}}, "template": M{"metadata": M{"name": "child"}, "spec": appSpec}}, appSpec))
	return M{"apiVersion": "argoproj.io/v1alpha1", "kind": kind, "metadata": M{"name": "sample"}, "spec": spec}
}
func parseSemver3(v string) (res [3]int) {
	_, _ = fmt.Sscanf(v, "%d.%d.%d", &res[0], &res[1], &res[2])
	return
}
func TestCLICasesJSON(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-cli", M{"fixture": "tests/cli-cases.json"})
	cases := mustReadJSON[[]struct {
		ID, Contains, StderrContains       string
		Args, NonEmptyFields, SHA256Fields []string
		Exit                               int
		Stdout                             *string
		JSON                               M
	}](t, jpath(repoRoot, "tests/cli-cases.json"))
	need(t, len(cases) > 0, "cli-cases.json is empty")
	sha64Re, ws := regexp.MustCompile(`^[0-9a-f]{64}$`), realTempDir(t)
	for _, c := range cases {
		t.Run(c.ID, func(t *testing.T) {
			code, stdout, stderr := runBin(t, e2eBinary, ws, nil, c.Args...)
			need(t, code == c.Exit && (c.Stdout == nil || string(stdout) == *c.Stdout) && (c.Contains == "" || strings.Contains(string(stdout), c.Contains)) && (c.StderrContains == "" || strings.Contains(string(stderr), c.StderrContains)), "exit=%d want=%d stdout=%s stderr=%s", code, c.Exit, string(stdout), string(stderr))
			if len(c.NonEmptyFields)+len(c.SHA256Fields)+len(c.JSON) > 0 {
				dec := mustUnmarshal[M](t, stdout)
				wt.Each(c.NonEmptyFields, func(k string) { need(t, dec[k] != nil && dec[k] != "", "missing %q", k) })
				wt.Each(c.SHA256Fields, func(k string) { s, _ := dec[k].(string); need(t, sha64Re.MatchString(s), "bad sha256 %q=%q", k, s) })
				for k, want := range c.JSON {
					eq(t, dec[k], want, "json["+k+"]")
				}
			}
		})
	}
}
func TestTargetCasesJSON(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-cli", M{"fixture": "tests/target-cases.json"})
	cases := mustReadJSON[[]struct {
		ID                       string
		Args, ConfigurationCodes []string
		Exit                     int
		Complete                 bool
		Targets                  *[]any
		Target                   M
	}](t, jpath(repoRoot, "tests/target-cases.json"))
	ws := realTempDir(t)
	for _, c := range cases {
		t.Run(c.ID, func(t *testing.T) {
			code, r, stderr := checkSub(t, ws, nil, c.Args...)
			need(t, code == c.Exit && r["analysisComplete"] == c.Complete && intFromAny(r["filesAnalyzed"]) == 0 && intFromAny(r["resourcesAnalyzed"]) == 0 && len(mapSlice(r["diagnostics"])) == 0, "exit=%d want=%d stderr=%s rep=%v", code, c.Exit, string(stderr), r)
			eq(t, extractStrings(mapSlice(r["configurationErrors"]), "code", false), c.ConfigurationCodes, "configurationCodes")
			wt.DoIf(c.Targets != nil, func() { eq(t, r["targets"], *c.Targets, "targets") })
			if c.Target != nil {
				tgts := mapSlice(r["targets"])
				need(t, len(tgts) == 1, "targets=%d", len(tgts))
				for k, want := range c.Target {
					eq(t, tgts[0][k], want, "target["+k+"]")
				}
			}
		})
	}
}
func TestReadinessAndDefaultAuto(t *testing.T) {
	t.Parallel()
	recordTest(t, "hybrid-cli-lsp", nil)
	cat := mustReadJSON[struct {
		LatestVersion string
		Versions      []struct{ Version string }
	}](t, jpath(repoRoot, "compat/catalog.lock.json"))
	code, id, stderr := checkSub(t, "", nil, "version", "--json")
	sw, _ := id["supportedVersions"].(M)
	need(t, code == 0 && id["analysisReady"] == true && id["product"] == "argo-cd" && id["defaultTargetVersion"] == "auto" && sw["min"] == cat.Versions[0].Version && sw["max"] == cat.LatestVersion && intFromAny(sw["releaseCount"]) == len(cat.Versions), "identity (%d %s): %v", code, string(stderr), id)
	const baseCfg = "schemaVersion: 1\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
	for _, tc := range []struct {
		name, cfg              string
		files                  map[string]string
		noCfg, complete        bool
		flags, codes           []string
		exit, filesCnt, resCnt int
		targets                map[string]bool
	}{
		{name: "clean", files: map[string]string{"app.yaml": fixtureApp, "project.yaml": fixtureProj}, complete: true, filesCnt: 3, resCnt: 2, codes: []string{}},
		{name: "schema-error", files: map[string]string{"app.yaml": strings.Replace(fixtureApp, "project: team", "project: 42", 1)}, exit: 1, complete: true, filesCnt: 2, resCnt: 1, codes: []string{"SCHEMA_TYPE"}},
		{name: "warning", files: map[string]string{"app.yaml": strings.Replace(fixtureApp, "  project: team", "  mystery: true\n  project: team", 1), "project.yaml": fixtureProj}, complete: true, filesCnt: 3, resCnt: 2, codes: []string{"SCHEMA_UNKNOWN_FIELD"}},
		{name: "warning-strict", files: map[string]string{"app.yaml": strings.Replace(fixtureApp, "  project: team", "  mystery: true\n  project: team", 1), "project.yaml": fixtureProj}, flags: []string{"--warnings-as-errors"}, exit: 1, complete: true, filesCnt: 3, resCnt: 2, codes: []string{"SCHEMA_UNKNOWN_FIELD"}},
		{name: "domain-error", files: map[string]string{"app.yaml": fixtureApp}, exit: 1, complete: true, filesCnt: 2, resCnt: 1, codes: []string{"CD_PROJECT_UNRESOLVED"}},
		{name: "projection", files: map[string]string{"app.yaml": strings.Replace(fixtureApp, "project: team", "project: &x [*x]", 1)}, exit: 2, filesCnt: 1, codes: []string{"YAML_PROJECTION_INCOMPLETE"}},
		{name: "unknown-malformed", files: map[string]string{"app.yaml": "metadata: [\n"}, exit: 2, filesCnt: 1, codes: []string{}},
		{name: "foreign", files: map[string]string{"foreign.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: x}\n"}, complete: true, filesCnt: 2, codes: []string{}},
		{name: "zero", files: map[string]string{}, noCfg: true, complete: true, codes: []string{}},
		{name: "mixed", files: map[string]string{"mixed.yaml": fixtureApp + "---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: x}\n", "project.yaml": fixtureProj}, complete: true, filesCnt: 3, resCnt: 2, codes: []string{}},
		{name: "file-dependencies", files: map[string]string{"app.yaml": fixtureApp, "project.yaml": fixtureProj}, flags: []string{"--file", "app.yaml"}, complete: true, filesCnt: 3, resCnt: 2, codes: []string{}},
		{name: "file-output-filter", files: map[string]string{"app.yaml": fixtureApp, "project.yaml": strings.Replace(fixtureProj, "spec:\n", "spec:\n  mystery: true\n", 1)}, flags: []string{"--file", "app.yaml"}, complete: true, filesCnt: 3, resCnt: 2, codes: []string{}},
		{name: "scope-partial", files: map[string]string{"good/app.yaml": fixtureApp, "good/project.yaml": fixtureProj, "bad/app.yaml": strings.Replace(fixtureApp, "project: team", "project: &x [*x]", 1)}, cfg: baseCfg + "scopes:\n- name: good\n  include: [\"good/**\"]\n- name: bad\n  include: [\"bad/**\"]\n", exit: 2, filesCnt: 3, resCnt: 2, codes: []string{"YAML_PROJECTION_INCOMPLETE"}, targets: map[string]bool{"good": true, "bad": false, "unassigned": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := setupWS(t, tc.files)
			wt.DoIf(!tc.noCfg, func() { writeFile(t, ws, ".argocd-ls.yaml", cmp.Or(tc.cfg, baseCfg)) })
			ec, r, errOut := checkCLI(t, append([]string{"check", "--root", ws, "--format", "json"}, tc.flags...)...)
			need(t, ec == tc.exit && r["analysisComplete"] == tc.complete && intFromAny(r["filesAnalyzed"]) == tc.filesCnt && intFromAny(r["resourcesAnalyzed"]) == tc.resCnt, "exit=%d want=%d stderr=%s rep=%v", ec, tc.exit, string(errOut), r)
			eq(t, extractStrings(mapSlice(r["diagnostics"]), "code", true), sortedCopy(tc.codes), "codes")
			gotTargets := map[string]bool{}
			for _, tgt := range mapSlice(r["targets"]) {
				gotTargets[tgt["scope"].(string)] = tgt["complete"].(bool)
				need(t, tgt["version"] == "auto" && tgt["source"] == "default", "target %v", tgt)
			}
			eq(t, gotTargets, wt.Pick(tc.targets != nil, tc.targets, map[string]bool{"root": tc.complete}), "targets")
		})
	}
	for _, ec := range []struct {
		name, code string
		files      map[string]string
		args       []string
	}{{"invalid-config", "CONFIG_INVALID", map[string]string{".argocd-ls.yaml": "schemaVersion: 9\n"}, nil}, {"unknown-target", "TARGET_UNKNOWN", nil, []string{"--target-version", "9.9.9"}}, {"missing-file", "INPUT_INCOMPLETE", nil, []string{"--file", "absent.yaml"}}} {
		t.Run(ec.name, func(t *testing.T) {
			exitCode, r, _ := checkCLI(t, append([]string{"check", "--root", setupWS(t, ec.files), "--format", "json"}, ec.args...)...)
			errs := mapSlice(r["configurationErrors"])
			need(t, exitCode == 2 && r["analysisComplete"] == false && intFromAny(r["resourcesAnalyzed"]) == 0 && intFromAny(r["filesAnalyzed"]) == 0 && len(errs) == 1 && errs[0]["code"] == ec.code, "exit=%d rep=%v", exitCode, r)
		})
	}
	ws := realTempDir(t)
	appPath := writeFile(t, ws, "app.yaml", fixtureApp)
	ec, explain, _ := checkCLI(t, "explain-config", "--root", ws)
	tgts := mapSlice(explain["targets"])
	need(t, ec == 0 && explain["analysisReady"] == true && len(tgts) == 1 && tgts[0]["version"] == "auto" && tgts[0]["source"] == "default", "explain-config: %v", explain)
	ec, out, _ := runCLIInProc("check", "--root", ws)
	need(t, ec == 0 && strings.Contains(string(out), "analysis complete") && !strings.Contains(string(out), "analysis incomplete"), "human out: %s", string(out))
	client := startLSP(t, []string{ws}, false, lspClientOpts{})
	diags := client.open(appPath, fixtureApp, 1, true)
	need(t, len(diags) == 1 && intFromAny(diags[0]["severity"]) == 3 && strings.Contains(toJSON(client.Request("textDocument/hover", tdPos(appPath, pos(5, 4)))), "auto"), "zero-config LSP: %v", diags)
}
func TestWorkspaceScopesAndConfigURIs(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli", nil)
	const app, cfg = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: sample\nspec:\n  project: 42\n", "schemaVersion: 1\ntargetVersion: \"3.0.0\"\nscopes:\n  - name: dev\n    include: [\"dev/**/*.yaml\"]\n    targetVersion: \"3.5.6\"\n  - name: prod\n    include: [\"prod/**/*.yaml\"]\n"
	for _, tc := range []struct {
		name, config, wantError string
		args, wantTargets       []string
		wantDiag                bool
	}{
		{"scope", cfg, "", []string{"--scope", "dev"}, []string{"3.5.6"}, true}, {"override", cfg, "", []string{"--scope", "dev", "--target-version", "3.0.0"}, []string{"3.0.0"}, true},
		{"file-scope-mismatch", cfg, "FILE_SCOPE_MISMATCH", []string{"--scope", "prod", "--file", "dev/app.yaml"}, nil, false}, {"unknown-field", cfg + "mystery: true\n", "CONFIG_INVALID", nil, nil, false},
		{"overlap", strings.Replace(cfg, "prod/**/*.yaml", "dev/**/*.yaml", 1), "SCOPE_OVERLAP", nil, nil, false}, {"unknown-scope", cfg, "SCOPE_UNKNOWN", []string{"--scope", "missing"}, nil, false},
		{"excluded", cfg + "exclude: [\"dev/**\"]\n", "", []string{"--scope", "dev"}, []string{"3.5.6"}, false}, {"invalid-glob", strings.Replace(cfg, "dev/**/*.yaml", "dev/[", 1), "CONFIG_INVALID", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := setupWS(t, map[string]string{".argocd-ls.yaml": tc.config, "dev/app.yaml": app})
			ec, r, _ := checkCLI(t, append([]string{"check", "--root", ws, "--format", "json"}, tc.args...)...)
			if tc.wantError != "" {
				errs := mapSlice(r["configurationErrors"])
				need(t, ec == 2 && r["analysisComplete"] == false && len(errs) > 0 && errs[0]["code"] == tc.wantError, "want %s got %d %v", tc.wantError, ec, r)
				return
			}
			need(t, r["analysisComplete"] == true && hasDiagCode(mapSlice(r["diagnostics"]), "SCHEMA_TYPE") == tc.wantDiag, "rep=%v", r)
			eq(t, extractStrings(mapSlice(r["targets"]), "version", false), tc.wantTargets, "targets")
		})
	}
}
func TestCatalogProvenanceIntegrity(t *testing.T) {
	t.Parallel()
	recordTest(t, "catalog-integrity", nil)
	catalog := mustReadJSON[M](t, jpath(repoRoot, "compat/catalog.lock.json"))
	need(t, catalog["ready"] == true && catalog["defaultVersion"] == "auto", "catalog not ready/auto")
	tagRe, shaRe, cutoff, newest := regexp.MustCompile(`^v\d+\.\d+\.\d+$`), regexp.MustCompile(`^[0-9a-f]{64}$`), catalog["cutoff"].(string), parseSemver3(catalog["latestVersion"].(string))
	majors, majorList := map[int]bool{}, wt.Map(catalog["supportedMajors"].([]any), intFromAny)
	wt.Each(majorList, func(v int) { majors[v] = true })
	eq(t, majorList, []int{newest[0] - 1, newest[0]}, "rolling major window")
	observed, actual, versions, refs, objects := map[string]bool{}, map[string]bool{}, mapSlice(catalog["versions"]), map[string]M{}, map[string]M{}
	readPinned := func(src M) []byte {
		data := []byte(mustRead(t, jpath(repoRoot, src["file"].(string))))
		need(t, wt.SHA256Hex(data) == src["sha256"], "source %s", src["file"])
		return data
	}
	for _, src := range mapSlice(catalog["inventorySources"]) {
		for _, row := range mustUnmarshal[[]M](t, readPinned(src)) {
			tag, _ := row["tag_name"].(string)
			pub, _ := row["published_at"].(string)
			wt.SetIf(tagRe.MatchString(tag) && row["draft"] != true && row["prerelease"] != true && pub <= cutoff && majors[parseSemver3(tag[min(1, len(tag)):])[0]], observed, tag[min(1, len(tag)):], true)
		}
	}
	wt.Each(versions, func(tgt M) { actual[tgt["version"].(string)] = true })
	for v := range observed {
		need(t, actual[v], "missing release %s", v)
	}
	for _, src := range mapSlice(catalog["tagSources"]) {
		if data := readPinned(src); src["type"] == "refs" {
			for _, row := range mustUnmarshal[[]M](t, data) {
				parts := strings.Split(row["ref"].(string), "/")
				if tag := parts[len(parts)-1]; tagRe.MatchString(tag) {
					sv := parseSemver3(tag[1:])
					wt.SetIf(majors[sv[0]] && cmp.Or(cmp.Compare(sv[0], newest[0]), cmp.Compare(sv[1], newest[1]), cmp.Compare(sv[2], newest[2])) <= 0, refs, tag[1:], row["object"].(M))
				}
			}
		} else {
			obj := mustUnmarshal[M](t, data)
			objects[obj["sha"].(string)] = obj["object"].(M)
		}
	}
	need(t, len(refs) == len(actual), "tag refs=%d versions=%d", len(refs), len(actual))
	checkedEvidence, checkedSchemas := map[string]bool{}, map[string]bool{}
	for _, target := range versions {
		ver, obj, seen := target["version"].(string), refs[target["version"].(string)], map[string]bool{}
		for obj != nil && obj["type"] == "tag" && !seen[obj["sha"].(string)] {
			seen[obj["sha"].(string)], obj = true, objects[obj["sha"].(string)]
		}
		need(t, obj != nil && obj["type"] == "commit" && obj["sha"] == target["upstreamCommit"], "tag commit %s", ver)
		for _, src := range mapSlice(target["sources"]) {
			if lp, wantHash, srcPath := src["localPath"].(string), src["sha256"].(string), src["path"].(string); !checkedEvidence[lp] {
				if b, err := os.ReadFile(jpath(repoRoot, lp)); err == nil {
					need(t, wt.SHA256Hex(b) == wantHash, "evidence digest %s", lp)
				} else {
					url, _ := src["url"].(string)
					need(t, srcPath != "LICENSE" && srcPath != "NOTICE" && os.IsNotExist(err) && strings.HasPrefix(url, "https://") && shaRe.MatchString(wantHash), "evidence pin %s: %v", lp, err)
				}
				checkedEvidence[lp] = true
			}
		}
		for _, s := range mapSlice(target["schemas"]) {
			if h := s["sha256"].(string); !checkedSchemas[h] {
				need(t, wt.SHA256Hex([]byte(mustRead(t, jpath(repoRoot, s["path"].(string))))) == h, "schema digest %s", s["path"])
				checkedSchemas[h] = true
			}
		}
	}
	wt.Each(mapSlice(catalog["autoSchemas"]), func(a M) {
		need(t, wt.SHA256Hex([]byte(mustRead(t, jpath(repoRoot, a["path"].(string))))) == a["sha256"], "auto schema %s", a["path"])
	})
	projVersions := wt.Map(versions, func(tgt M) any {
		item := M{}
		wt.Each([]string{"version", "upstreamCommit", "schemas", "semanticsVerified", "localRules"}, func(k string) { v, ok := tgt[k]; wt.SetIf(ok, item, k, v) })
		return item
	})
	eq(t, mustReadJSON[M](t, jpath(repoRoot, "internal/assets/catalog.json")), M{"product": catalog["product"], "defaultVersion": catalog["defaultVersion"], "latestVersion": catalog["latestVersion"], "supportedMajors": catalog["supportedMajors"], "autoSchemas": catalog["autoSchemas"], "ready": catalog["ready"], "versions": projVersions}, "embedded runtime catalog")
}
func TestMultiVersionCatalogAndAuto(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", M{"short": testing.Short()})
	catalog := mustReadJSON[struct {
		Versions []struct {
			Version string
			Schemas []struct{ Kind, SHA256 string }
		}
	}](t, jpath(repoRoot, "compat/catalog.lock.json"))
	type targetSpec struct {
		version string
		kinds   []string
	}
	selected, seenBundles := []targetSpec{}, map[string]bool{}
	for _, v := range catalog.Versions {
		key := strings.Join(wt.Map(v.Schemas, func(s struct{ Kind, SHA256 string }) string { return s.SHA256 }), ",")
		if !testing.Short() || !seenBundles[key] {
			seenBundles[key], selected = true, append(selected, targetSpec{v.Version, wt.Map(v.Schemas, func(s struct{ Kind, SHA256 string }) string { return s.Kind })})
		}
	}
	selected = append(selected, targetSpec{"", []string{"Application", "AppProject", "ApplicationSet"}})
	checkTarget := func(spec targetSpec, useSub bool) (err error) {
		defer wt.Catch(&err)
		ws, expectations := realTempDir(t), map[string][]string{}
		for _, kind := range spec.kinds {
			base := sampleResource(kind)
			invType, invReq := deepCloneMap(base), deepCloneMap(base)
			switch kind {
			case "Application":
				invType["spec"].(M)["project"] = 42
				delete(invReq["spec"].(M), "destination")
			case "AppProject":
				invType["spec"].(M)["sourceRepos"], invReq["spec"].(M)["roles"] = 42, []any{M{}}
			default:
				invType["spec"].(M)["template"].(M)["spec"].(M)["project"] = 42
				delete(invReq["spec"].(M), "template")
			}
			type subCase struct {
				name string
				val  M
				want []string
			}
			subCases := []subCase{{"valid", base, []string{}}, {"type", invType, []string{"SCHEMA_TYPE"}}, {"required", invReq, []string{"SCHEMA_REQUIRED"}}}
			if kind == "Application" {
				invConf := deepCloneMap(base)
				invConf["spec"].(M)["destination"].(M)["name"] = "cluster"
				subCases = append(subCases, subCase{"conflict", invConf, []string{"CD_DESTINATION_CONFLICT"}})
			}
			for _, c := range subCases {
				p := filepath.Join(ws, kind+"-"+c.name+".yaml")
				wt.Chk(os.WriteFile(p, []byte(toJSONIndent(c.val)), 0o600))
				expectations[fileURI(p)] = c.want
			}
		}
		args := append([]string{"check", "--root", ws, "--format", "json"}, wt.Pick(spec.version != "", []string{"--target-version", spec.version}, nil)...)
		ec, stdout, _ := wt.Pick(useSub, func() (int, []byte, []byte) { return runBin(t, e2eBinary, "", nil, args...) }, func() (int, []byte, []byte) { return runCLIInProc(args...) })()
		rep := M{}
		wt.Reqf(ec == 1 && json.Unmarshal(stdout, &rep) == nil, "%s: exit=%d", spec.version, ec)
		tgts := mapSlice(rep["targets"])
		wt.Reqf(rep["analysisComplete"] == true && len(mapSlice(rep["configurationErrors"])) == 0 && intFromAny(rep["resourcesAnalyzed"]) == len(expectations) && len(tgts) == 1 && tgts[0]["version"] == cmp.Or(spec.version, "auto"), "%s: bad report envelope", spec.version)
		gotByURI := map[string]map[string]bool{}
		for _, d := range mapSlice(rep["diagnostics"]) {
			if intFromAny(d["severity"]) == 1 {
				u := d["uri"].(string)
				wt.SetIf(gotByURI[u] == nil, gotByURI, u, map[string]bool{})
				gotByURI[u][d["code"].(string)] = true
			}
		}
		for uri, want := range expectations {
			got := slices.Sorted(maps.Keys(gotByURI[uri]))
			wt.Reqf(reflect.DeepEqual(wt.Pick(got != nil, got, []string{}), want), "%s %s: got=%v want=%v", spec.version, uri, got, want)
		}
		return nil
	}
	ch, wg, errMu, errs := make(chan targetSpec, len(selected)), sync.WaitGroup{}, sync.Mutex{}, []error{}
	wt.Each(selected, func(s targetSpec) { ch <- s })
	close(ch)
	for range max(1, min(runtime.GOMAXPROCS(0), wt.Pick(testing.Short(), 2, 4))) {
		wg.Go(func() {
			for spec := range ch {
				if err := checkTarget(spec, false); err != nil {
					errMu.Lock()
					errs = append(errs, err)
					errMu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	need(t, len(errs) == 0, "multi-version failures: %v", errs)
	noErr(t, checkTarget(targetSpec{"", []string{"Application", "AppProject", "ApplicationSet"}}, true))
	t.Run("auto-old-new-combination", func(t *testing.T) {
		ws, wantByURI := realTempDir(t), map[string][]string{}
		for _, kind := range []string{"Application", "ApplicationSet"} {
			for _, c := range []struct {
				name   string
				fields M
				codes  []string
			}{
				{"legacy-valid", M{"source": M{"repoURL": "x", "ksonnet": M{"environment": "dev"}}}, []string{}}, {"legacy-type", M{"source": M{"repoURL": "x", "ksonnet": M{"environment": 42}}}, []string{"SCHEMA_TYPE"}},
				{"current-valid", M{"syncPolicy": M{"automated": M{"enabled": true}}}, []string{}}, {"current-type", M{"syncPolicy": M{"automated": M{"enabled": "yes"}}}, []string{"SCHEMA_TYPE"}},
				{"impossible-combination", M{"source": M{"repoURL": "x", "ksonnet": M{"environment": "dev"}}, "syncPolicy": M{"automated": M{"enabled": true}}}, []string{"SCHEMA_VERSION_COMBINATION"}}, {"unknown-warning", M{"mystery": true}, []string{"SCHEMA_UNKNOWN_FIELD"}},
			} {
				val := sampleResource(kind)
				dst := val["spec"].(M)
				wt.DoIf(kind == "ApplicationSet", func() { dst = dst["template"].(M)["spec"].(M) })
				maps.Copy(dst, c.fields)
				wantByURI[fileURI(writeFile(t, ws, wt.Pick(kind == "ApplicationSet", "appset-", "")+c.name+".yaml", toJSON(val)))] = c.codes
			}
		}
		val := sampleResource("ApplicationSet")
		val["spec"].(M)["template"].(M)["spec"].(M)["source"].(M)["ksonnet"] = M{"parameters": []any{M{"name": "missing-value"}}}
		wantByURI[fileURI(writeFile(t, ws, "appset-legacy-required.yaml", toJSON(val)))] = []string{"SCHEMA_REQUIRED"}
		ec, rep, _ := checkCLI(t, "check", "--root", ws, "--format", "json")
		need(t, ec == 1, "exit=%d", ec)
		gotByURI := map[string][]string{}
		wt.Each(mapSlice(rep["diagnostics"]), func(d M) { u := d["uri"].(string); gotByURI[u] = append(gotByURI[u], d["code"].(string)) })
		for uri, want := range wantByURI {
			eq(t, sortedCopy(wt.Pick(gotByURI[uri] != nil, gotByURI[uri], []string{})), want, uri)
		}
	})
	t.Run("auto-lsp-completion", func(t *testing.T) {
		ws := realTempDir(t)
		appPath, client, rev := writeFile(t, ws, "app.yaml", fixtureApp), startLSP(t, []string{ws}, false, lspClientOpts{}), 0
		const (
			head, req, legacy, current = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: demo}\nspec:\n", "  project: \"\"\n  destination: {}\n", "  source: {repoURL: x, ksonnet: {environment: dev}}\n", "  syncPolicy: {automated: {enabled: true}}\n"
			automated, source          = "  syncPolicy:\n    automated:\n      |\n", "  source:\n    repoURL: x\n    |\n"
			asHead, asReq              = "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata: {name: demo}\nspec:\n  generators: [{list: {elements: []}}]\n  template:\n    metadata: {name: child}\n    spec:\n", "      project: \"\"\n      destination: {}\n"
			asLegacy, asCurrent        = "      source: {repoURL: x, ksonnet: {environment: dev}}\n", "      syncPolicy: {automated: {enabled: true}}\n"
		)
		for _, tc := range []struct {
			name, text        string
			labels, forbidden []string
		}{
			{"legacy-field", head + req + "  source:\n    repoURL: x\n    kson|\n", []string{"ksonnet"}, nil}, {"current-field", head + req + "  source: {repoURL: x}\n  syncPolicy:\n    automated:\n      ena|\n", []string{"enabled"}, nil},
			{"legacy-selects-whole-version", head + req + legacy + automated, []string{"prune"}, []string{"enabled"}}, {"current-selects-whole-version", head + req + current + source, []string{"helm"}, []string{"ksonnet"}},
			{"active-legacy-field-excluded", head + req + current + "  source:\n    repoURL: x\n    ksonnet|: {environment: dev}\n", nil, []string{"ksonnet"}}, {"active-current-field-excluded", head + req + legacy + "  syncPolicy:\n    automated:\n      enabled|: true\n", nil, []string{"enabled"}},
			{"missing-required-still-completes", head + legacy + automated, []string{"prune"}, []string{"enabled"}}, {"ordinary-type-errors-still-complete", head + "  project: 42\n  destination: {}\n" + strings.Replace(legacy, "environment: dev", "environment: 42", 1) + automated, []string{"prune"}, []string{"enabled"}},
			{"current-type-error-still-selects", head + req + strings.Replace(current, "enabled: true", "enabled: \"yes\"", 1) + source, []string{"helm"}, []string{"ksonnet"}}, {"array-selects-whole-version", head + req + "  source: {repoURL: x}\n" + automated + "status:\n  history:\n    - source: {repoURL: x, ksonnet: {environment: dev}}\n", []string{"prune"}, []string{"enabled"}},
			{"unknown-sibling-repair", head + req + "  unknown: true\n" + current + source, []string{"helm"}, nil}, {"conflicting-siblings-repair", head + req + current + "  source:\n    repoURL: x\n    ksonnet: {environment: dev}\n    hel|\n", []string{"helm"}, nil},
			{"appset-legacy-field", asHead + asReq + "      source:\n        repoURL: x\n        kson|\n", []string{"ksonnet"}, nil}, {"appset-legacy-selects-whole-version", asHead + asReq + asLegacy + "      syncPolicy:\n        automated:\n          |\n", []string{"prune"}, []string{"enabled"}},
			{"appset-current-selects-whole-version", asHead + asReq + asCurrent + "      source:\n        repoURL: x\n        |\n", []string{"helm"}, []string{"ksonnet"}},
		} {
			rev++
			idx, plain := strings.IndexByte(tc.text, '|'), strings.Replace(tc.text, "|", "", 1)
			wt.Pick(rev == 1, func() []M { return client.open(appPath, plain, rev, true) }, func() []M { return client.edit(appPath, rev, M{"text": plain}, true) })()
			resp := client.Request("textDocument/completion", tdPos(appPath, positionUTF16(plain, idx)))
			need(t, resp["error"] == nil, "%s: %v", tc.name, resp["error"])
			got := map[string]bool{}
			wt.Each(mapSlice(resp["result"]), func(it M) { got[it["label"].(string)] = true })
			wt.Each(tc.labels, func(w string) { need(t, got[w], "%s missing %q", tc.name, w) })
			wt.Each(tc.forbidden, func(f string) { need(t, !got[f], "%s has forbidden %q", tc.name, f) })
		}
		rev++
		hoverMarked := asHead + asReq + "      source:\n        repoURL: x\n        ksonnet:\n          environ|ment: dev\n"
		idx, plain := strings.IndexByte(hoverMarked, '|'), strings.Replace(hoverMarked, "|", "", 1)
		need(t, len(client.edit(appPath, rev, M{"text": plain}, true)) == 0, "appset-legacy-hover diags")
		val, _ := client.Request("textDocument/hover", tdPos(appPath, positionUTF16(plain, idx)))["result"].(M)["contents"].(M)["value"].(string)
		need(t, strings.Contains(val, "Type: string") && strings.Contains(val, "Target: auto"), "hover: %q", val)
	})
}
func TestDomainRulesAndMatrix(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", M{"fixture": "tests/domain-matrix-cases.json"})
	t.Run("domain-core-and-helm-static", func(t *testing.T) {
		ws := setupWS(t, map[string]string{".argocd-ls.yaml": "schemaVersion: 1\ntargetVersion: \"3.0.0\"\ncontrolPlaneNamespace: argocd\n", "chart/Chart.yaml": "apiVersion: v2\nname: demo\nversion: 0.1.0\n", "chart/templates/app.yaml": "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Release.Name }}\nspec:\n  project: 42\n", "plain.yaml": fixtureApp, "project.yaml": fixtureProj})
		ec, rep, _ := checkCLI(t, "check", "--root", ws, "--format", "json")
		need(t, ec == 0 && slices.Contains(rep["notEvaluated"].([]any), any("unrendered-helm-templates")) && rep["analysisComplete"] == true && len(mapSlice(rep["diagnostics"])) == 0, "helm-static: %v", rep)
	})
	type matrixCase struct {
		ID, Config           string
		Application, Project M
		Files                map[string]string
		Expected, Expected35 [][]any
	}
	matrix := mustReadJSON[struct{ Cases []matrixCase }](t, jpath(repoRoot, "tests/domain-matrix-cases.json"))
	pairList := func(diags []M, want [][]any) ([]string, []string, bool) {
		return sortedCopy(wt.Map(diags, func(d M) string { return fmt.Sprintf("%s:%d", d["code"], intFromAny(d["severity"])) })), sortedCopy(wt.Map(want, func(w []any) string { return fmt.Sprintf("%s:%d", w[0], intFromAny(w[1])) })), slices.ContainsFunc(want, func(w []any) bool { return intFromAny(w[1]) == 1 })
	}
	for _, ver := range wt.Pick(testing.Short(), []string{"3.4.12", "3.5.6"}, []string{"3.0.0", "3.4.12", "3.5.0", "3.5.6"}) {
		t.Run("matrix-"+ver, func(t *testing.T) {
			t.Parallel()
			is35 := ver == "3.5.0" || ver == "3.5.6"
			for _, tc := range matrix.Cases {
				ws := setupWS(t, tc.Files)
				writeFile(t, ws, ".argocd-ls.yaml", "schemaVersion: 1\ntargetVersion: \""+ver+"\"\n"+wt.Pick(strings.Contains(tc.Config, "controlPlaneNamespace:"), "", "controlPlaneNamespace: argocd\n")+tc.Config)
				writeFile(t, ws, "input.yaml", toJSONIndent(tc.Application))
				wt.DoIf(tc.Project != nil, func() { writeFile(t, ws, "project.yaml", toJSONIndent(tc.Project)) })
				ec, rep, _ := checkCLI(t, "check", "--root", ws, "--format", "json")
				gotP, wantP, hasErr := pairList(mapSlice(rep["diagnostics"]), wt.Pick(is35 && tc.Expected35 != nil, tc.Expected35, tc.Expected))
				need(t, rep["analysisComplete"] == true && len(mapSlice(rep["configurationErrors"])) == 0 && ec == wt.Pick(hasErr, 1, 0) && reflect.DeepEqual(gotP, wantP), "%s/%s exit=%d got=%v want=%v", ver, tc.ID, ec, gotP, wantP)
			}
		})
	}
	t.Run("domain-matrix-lsp-transitions", func(t *testing.T) {
		byID := map[string]matrixCase{}
		wt.Each(matrix.Cases, func(tc matrixCase) { byID[tc.ID] = tc })
		cfgText := func(v string) string {
			return "schemaVersion: 1\ntargetVersion: \"" + v + "\"\ncontrolPlaneNamespace: argocd\n"
		}
		initApp := toJSONIndent(byID["resolved"].Application)
		ws := setupWS(t, map[string]string{".argocd-ls.yaml": cfgText("3.0.0"), "project.yaml": toJSONIndent(byID["resolved"].Project), "input.yaml": initApp})
		cfgPath, appPath, client, rev := filepath.Join(ws, ".argocd-ls.yaml"), filepath.Join(ws, "input.yaml"), startLSP(t, []string{ws}, false, lspClientOpts{}), 1
		client.open(appPath, initApp, rev, true)
		for _, target := range []string{"3.0.0", "3.4.12", "3.5.0", "3.5.6", "3.4.12"} {
			writeFile(t, ws, ".argocd-ls.yaml", cfgText(target))
			client.Notify("workspace/didChangeWatchedFiles", M{"changes": []M{{"uri": fileURI(cfgPath), "type": 2}}})
			is35 := target == "3.5.0" || target == "3.5.6"
			for _, name := range []string{"sole-source-ref-version", "invalid-ref-dot", "file-parameter-ref-missing", "appset-dynamic-project-static-conflict", "resolved"} {
				fx, text := byID[name], toJSONIndent(byID[name].Application)
				rev++
				gotP, wantP, _ := pairList(client.edit(appPath, rev, M{"text": text}, true), wt.Pick(is35 && fx.Expected35 != nil, fx.Expected35, fx.Expected))
				eq(t, gotP, wantP, target+"/"+name)
				if name == "sole-source-ref-version" {
					p, wantCount := tdPos(appPath, positionUTF16(text, strings.Index(text, "$values")+len("$values"))), wt.Pick(is35, 1, 0)
					need(t, len(mapSlice(client.Request("textDocument/definition", p)["result"])) == wantCount && len(mapSlice(client.Request("textDocument/completion", p)["result"])) == wantCount, "LSP %s sole-source-ref", target)
				}
			}
		}
	})
}
func TestSubprocessRenderProcessBoundaries(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-process", nil)
	pidAlive := func(pid int) bool {
		if runtime.GOOS == "windows" {
			out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/FO", "CSV", "/NH").Output()
			return err == nil && strings.Contains(string(out), fmt.Sprintf(`"%d"`, pid))
		}
		out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "stat=").Output()
		s := strings.TrimSpace(string(out))
		return err == nil && s != "" && !strings.HasPrefix(s, "Z")
	}
	for _, mode := range wt.Pick(testing.Short(), []string{"parent-exit", "output", "nonzero"}, []string{"parent-exit", "output", "nonzero", "deadline"}) {
		t.Run("helper-"+mode, func(t *testing.T) {
			t.Parallel()
			dir := realTempDir(t)
			root, chart, marker, pidsFile, stopFile := filepath.Join(dir, "workspace"), filepath.Join(dir, "workspace", "chart"), filepath.Join(dir, "child-heartbeat"), filepath.Join(dir, "pids.json"), filepath.Join(dir, "stop")
			writeFile(t, chart, "Chart.yaml", "apiVersion: v2\nname: native-helper\nversion: 0.1.0\n")
			defer func() { _ = os.WriteFile(stopFile, []byte("stop"), 0o600) }()
			env := []string{"CD_HELPER_MODE=" + mode, "CD_HELPER_CHILD=" + marker, "CD_HELPER_PIDS=" + pidsFile, "CD_HELPER_STOP=" + stopFile}
			ec, r, _ := checkSub(t, "", env, "render-check", "--root", root, "--chart", chart, "--helm-binary", nativeHelperBin, "--output", filepath.Join(dir, "generated"), "--format", "json")
			tool, _ := r["renderer"].(M)
			need(t, ec == wt.Pick(mode == "deadline", 3, 2) && r["analysisComplete"] == false && len(mapSlice(r["configurationErrors"])) > 0 && strings.Contains(fmt.Sprint(tool["stdout"]), "renderer-started") && strings.Contains(fmt.Sprint(tool["stderr"]), "renderer-stderr") && (mode != "nonzero" || intFromAny(tool["exit"]) == 7), "%s: exit=%d rep=%v", mode, ec, r)
			before, _ := os.ReadFile(marker)
			time.Sleep(250 * time.Millisecond)
			after, _ := os.ReadFile(marker)
			need(t, bytes.Equal(before, after), "%s heartbeat kept running", mode)
			if mode != "nonzero" {
				pids := mustReadJSON[[]int](t, pidsFile)
				need(t, len(pids) == 2 && !pidAlive(pids[0]) && !pidAlive(pids[1]), "%s pids alive: %v", mode, pids)
			}
		})
	}
	for _, tc := range []struct {
		name, mode, wantCode string
		flags                []string
		wantExit             int
	}{{"render-warning", "application", "SCHEMA_UNKNOWN_FIELD", nil, 0}, {"render-warning-strict", "application", "SCHEMA_UNKNOWN_FIELD", []string{"--warnings-as-errors"}, 1}, {"render-schema-error", "application-error", "SCHEMA_TYPE", nil, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := realTempDir(t)
			root, chart, genDir := filepath.Join(dir, "workspace"), filepath.Join(dir, "workspace", "chart"), filepath.Join(dir, "generated")
			writeFile(t, root, ".argocd-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.0.0\"\n")
			writeFile(t, chart, "Chart.yaml", "apiVersion: v2\nname: native-helper\nversion: 0.1.0\n")
			env := []string{"CD_HELPER_MODE=" + tc.mode, "CD_HELPER_CHILD=" + filepath.Join(dir, "child"), "CD_HELPER_PIDS=" + filepath.Join(dir, "pids.json"), "CD_HELPER_STOP=" + filepath.Join(dir, "stop")}
			rExit, rJSON, rErr := checkSub(t, "", env, append([]string{"render-check", "--root", root, "--chart", chart, "--helm-binary", nativeHelperBin, "--output", genDir, "--format", "json"}, tc.flags...)...)
			cExit, cJSON, cErr := checkSub(t, "", env, append([]string{"check", "--root", genDir, "--file", filepath.Join(genDir, "generated.yaml"), "--target-version", "3.0.0", "--format", "json"}, tc.flags...)...)
			hExit, hOut, hErr := runBin(t, e2eBinary, "", env, append([]string{"render-check", "--root", root, "--chart", chart, "--helm-binary", nativeHelperBin, "--output", genDir, "--format", "human"}, tc.flags...)...)
			need(t, rExit == tc.wantExit && cExit == tc.wantExit && hExit == tc.wantExit && len(rErr)+len(cErr)+len(hErr) == 0 && rJSON["inputSource"] == "helm-generated" && cJSON["inputSource"] == "filesystem" && hasDiagCode(mapSlice(rJSON["diagnostics"]), tc.wantCode) && strings.Contains(string(hOut), tc.wantCode) && strings.Contains(string(hOut), "analysisComplete=true"), "parity mismatch")
		})
	}
	t.Run("stdout-write-failure-exit-2", func(t *testing.T) {
		var inprocStderr bytes.Buffer
		ec := cli.RunWithOptions([]string{"version", "--json"}, failingWriter{}, &inprocStderr, cli.Options{SchemaCache: sharedSchemas})
		need(t, ec == 2 && strings.Contains(inprocStderr.String(), "simulated stdout write error"), "in-process exit=%d", ec)
		if runtime.GOOS == "linux" {
			devFull, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
			noErr(t, err)
			defer devFull.Close()
			cmd, stderr, ee := exec.Command(e2eBinary, "version", "--json"), &bytes.Buffer{}, (*exec.ExitError)(nil)
			cmd.Stdout, cmd.Stderr = devFull, stderr
			need(t, errors.As(cmd.Run(), &ee) && ee.ExitCode() == 2 && strings.Contains(strings.ToLower(stderr.String()), "no space left on device"), "/dev/full: %s", stderr.String())
		}
	})
}
func TestRetainedInputBudgets(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", nil)
	const cfg356, appBase = "schemaVersion: 1\ntargetVersion: \"3.5.6\"\n", "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: item}\nspec:\n  project: default\n  source: {repoURL: https://example.test/repo, path: app}\n  destination: {server: local}\n"
	t.Run("single-file-budget-refusal-and-recovery", func(t *testing.T) {
		oversized := appBase + "#" + strings.Repeat("x", 5*1024*1024-len(appBase)+64) + "\n"
		cliWS := setupWS(t, map[string]string{".argocd-ls.yaml": cfg356, "big.yaml": oversized})
		ec, rep, _ := checkCLI(t, "check", "--root", cliWS, "--file", filepath.Join(cliWS, "big.yaml"), "--format", "json")
		errs := mapSlice(rep["configurationErrors"])
		need(t, ec == 2 && rep["analysisComplete"] == false && len(errs) == 1 && errs[0]["code"] == "INPUT_INCOMPLETE" && strings.Contains(fmt.Sprint(errs[0]["message"]), "exceeds input budget"), "CLI budget: %v", rep)
		ws := setupWS(t, map[string]string{".argocd-ls.yaml": cfg356, "app.yaml": appBase})
		appPath, client := filepath.Join(ws, "app.yaml"), startLSP(t, []string{ws}, false, lspClientOpts{})
		client.open(appPath, appBase, 1, true)
		need(t, hasDiagCode(client.edit(appPath, 2, M{"text": oversized}, true), "INPUT_BUDGET_EXCEEDED") && client.Request("textDocument/hover", tdPos(appPath, pos(5, 12)))["error"] != nil && hasDiagCode(client.edit(appPath, 3, M{"range": rng(0, 0, 0, 0), "text": "#"}, true), "INPUT_BUDGET_EXCEEDED"), "budget refusal")
		rec := client.edit(appPath, 4, M{"text": appBase}, true)
		need(t, !hasDiagCode(rec, "INPUT_BUDGET_EXCEEDED") && hasDiagCode(rec, "CD_PROJECT_NAMESPACE_UNBOUND"), "recovery: %v", rec)
		client.Notify("textDocument/didClose", M{"textDocument": M{"uri": fileURI(appPath)}})
		need(t, hasDiagCode(client.open(appPath, appBase, 20, true), "CD_PROJECT_NAMESPACE_UNBOUND"), "close-reopen")
	})
}
func TestRealHelm3AndHelm4Integration(t *testing.T) {
	helm3, helm4, required := os.Getenv("ARGOCD_TEST_HELM3"), os.Getenv("ARGOCD_TEST_HELM4"), os.Getenv("ARGOCD_TEST_HELM_REQUIRED") == "1"
	if helm3 == "" && helm4 == "" {
		need(t, !required, "ARGOCD_TEST_HELM_REQUIRED=1 but HELM3/HELM4 unset")
		t.Skip("real Helm binaries not provided")
	}
	need(t, !required || (helm3 != "" && helm4 != ""), "ARGOCD_TEST_HELM_REQUIRED=1 requires both HELM3 and HELM4")
	recordTest(t, "subprocess-helm", M{"helm3": helm3 != "", "helm4": helm4 != ""})
	const tplYAML = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Release.Name }}-{{ .Values.environment }}\n  annotations:\n    kube: {{ .Capabilities.KubeVersion.Version | quote }}\n    special: {{ .Capabilities.APIVersions.Has \"example.org/v1/Widget\" | quote }}\nspec:\n  project: default\n  source: {repoURL: https://example.org/repo}\n  destination: {server: https://kubernetes.default.svc, namespace: {{ .Release.Namespace }}}\n"
	for _, ht := range []struct{ label, bin, verPrefix string }{{"helm3", helm3, "v3."}, {"helm4", helm4, "v4."}} {
		if ht.bin == "" {
			continue
		}
		t.Run(ht.label, func(t *testing.T) {
			cacheEnv := []string{"XDG_CACHE_HOME=" + realTempDir(t)}
			basicWS := setupWS(t, map[string]string{".argocd-ls.yaml": "schemaVersion: 1\ntargetVersion: \"3.0.0\"\n", "chart/Chart.yaml": "apiVersion: v2\nname: argocd-e2e\nversion: 0.1.0\n", "chart/values.yaml": "project: 42\n", "chart/templates/app.yaml": "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Release.Name }}\nspec:\n  project: {{ .Values.project }}\n  source: {repoURL: https://example.org/repo}\n  destination: {server: https://kubernetes.default.svc, namespace: {{ .Release.Namespace }}}\n"})
			ec, rep, stderr := checkSub(t, "", cacheEnv, "render-check", "--root", basicWS, "--chart", filepath.Join(basicWS, "chart"), "--helm-binary", ht.bin, "--output", filepath.Join(realTempDir(t), "generated"), "--format", "json")
			need(t, ec == 1 && rep["analysisComplete"] == true && hasDiagCode(mapSlice(rep["diagnostics"]), "SCHEMA_TYPE") && strings.HasPrefix(rep["renderer"].(M)["version"].(string), ht.verPrefix), "basic helm: %d %s %v", ec, string(stderr), rep)
			prof := func(vals ...string) M {
				return M{"chart": "charts/demo", "values": vals, "releaseName": "acceptance", "namespace": "testing", "kubeVersion": "1.31.0", "apiVersions": []string{"example.org/v1/Widget"}}
			}
			profWS := setupWS(t, map[string]string{".argocd-ls.yaml": toJSONIndent(M{"schemaVersion": 2, "targetVersion": "3.6.1", "renderProfiles": M{"dev": prof("env/common.yaml", "env/dev.yaml"), "prod": prof("env/common.yaml", "env/prod.yaml", "env/common.yaml", "env/prod.yaml"), "reverse": prof("env/dev.yaml", "env/common.yaml")}}), "charts/demo/Chart.yaml": "apiVersion: v2\nname: profiles\nversion: 0.1.0\n", "charts/demo/values.yaml": "environment: default\n", "env/common.yaml": "environment: base\n", "env/dev.yaml": "environment: dev\n", "env/prod.yaml": "environment: prod\n", "charts/demo/templates/app.yaml": tplYAML})
			tplPath := jpath(profWS, "charts/demo/templates/app.yaml")
			for _, pc := range []struct{ prof, wantEnv string }{{"dev", "dev"}, {"prod", "prod"}, {"reverse", "base"}} {
				ec, pr, _ := checkSub(t, "", cacheEnv, "render-check", "--root", profWS, "--file", tplPath, "--helm-binary", ht.bin, "--profile", pc.prof, "--format", "json")
				genText := mustRead(t, pr["renderer"].(M)["output"].(string))
				need(t, ec == 0 && pr["analysisComplete"] == true && intFromAny(pr["resourcesAnalyzed"]) == 1 && strings.Contains(genText, "name: acceptance-"+pc.wantEnv) && strings.Contains(genText, "namespace: testing") && strings.Contains(genText, `special: "true"`), "profile %s", pc.prof)
			}
			ec, pr, _ := checkSub(t, "", cacheEnv, "render-check", "--root", profWS, "--file", tplPath, "--helm-binary", ht.bin, "--values", "env/dev.yaml", "--values", "env/common.yaml", "--format", "json")
			need(t, ec == 0 && strings.Contains(mustRead(t, pr["renderer"].(M)["output"].(string)), "name: argo-ls-base"), "ordered --values")
			for _, extra := range [][]string{{"--chart", "charts/demo"}, {"--values", "env/dev.yaml"}, {"--release-name", "other"}, {"--namespace", "other"}, {"--kube-version", "1.30.0"}, {"--api-version", "other/v1"}} {
				ec, _, errOut := runBin(t, e2eBinary, "", cacheEnv, append([]string{"render-check", "--root", profWS, "--file", tplPath, "--helm-binary", ht.bin, "--profile", "dev", "--format", "json"}, extra...)...)
				need(t, ec == 2 && strings.Contains(strings.ToLower(string(errOut)), "override"), "conflict %v", extra)
			}
			ec, rc, _ := checkSub(t, "", cacheEnv, "render-cache")
			entries := mapSlice(rc["entries"])
			need(t, ec == 0 && len(entries) > 0, "render-cache list")
			firstDir := entries[0]["directory"].(string)
			ec, _, _ = runBin(t, e2eBinary, "", cacheEnv, "render-cache", "--remove", firstDir)
			_, err := os.Stat(firstDir)
			need(t, ec == 0 && os.IsNotExist(err), "render-cache --remove")
		})
	}
}
func TestNativeBuildPackageAndRelease(t *testing.T) {
	if os.Getenv("ARGOCD_TEST_PACKAGING") != "1" {
		t.Skip("packaging/release E2E disabled")
	}
	platform, work := runtime.GOOS+"/"+runtime.GOARCH, realTempDir(t)
	recordTest(t, "subprocess-packaging", M{"platform": platform})
	fixture := filepath.Join(work, "fixture-repo")
	noErr(t, os.MkdirAll(fixture, 0o755))
	lsOut, err := exec.Command("git", "-C", repoRoot, "ls-files", "--cached", "--others", "--exclude-standard", "-z").Output()
	noErr(t, err)
	for _, entry := range bytes.Split(lsOut, []byte{0}) {
		if rel := string(entry); rel != "" {
			if info, e := os.Lstat(jpath(repoRoot, rel)); e == nil && info.Mode().IsRegular() {
				writeFile(t, fixture, rel, mustRead(t, jpath(repoRoot, rel)))
			}
		}
	}
	gitEnv := append(os.Environ(), "GIT_AUTHOR_NAME=Release E2E", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_COMMITTER_NAME=Release E2E", "GIT_COMMITTER_EMAIL=fixture@example.invalid", "GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z")
	for _, args := range [][]string{{"init"}, {"-c", "core.autocrlf=false", "add", "."}, {"-c", "commit.gpgsign=false", "commit", "-m", "Synthetic clean release E2E tree"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = fixture, gitEnv
		out, err := cmd.CombinedOutput()
		need(t, err == nil, "git %v: %v\n%s", args, err, string(out))
	}
	commitBytes, err := exec.Command("git", "-C", fixture, "rev-parse", "HEAD").Output()
	noErr(t, err)
	commit, version := strings.TrimSpace(string(commitBytes)), strings.TrimSpace(mustRead(t, filepath.Join(fixture, "VERSION")))
	runDevtool := func(wantExit int, args ...string) []byte {
		t.Helper()
		got, stdout, stderr := runBin(t, devtoolBin, fixture, nil, args...)
		need(t, got == wantExit, "devtool %v exit=%d want=%d\nstdout=%s\nstderr=%s", args, got, wantExit, string(stdout), string(stderr))
		return stdout
	}
	eq(t, strings.TrimSpace(string(runDevtool(0, "release-version", "--root", fixture, "--tag", "v"+version, "--source-commit", commit))), "version="+version, "release-version")
	runDevtool(2, "release-version", "--root", fixture, "--tag", "v999.0.0", "--source-commit", commit)
	runDevtool(2, "release-version", "--root", fixture, "--tag", "v../escape", "--source-commit", commit)
	buildDir, buildDir2, pkg1, pkg2, stage1, stage2 := filepath.Join(work, "native-release"), filepath.Join(work, "native-release-2"), filepath.Join(work, "pkg-1"), filepath.Join(work, "pkg-2"), filepath.Join(work, "stage-1"), filepath.Join(work, "stage-2")
	runDevtool(0, "native-build", "--root", fixture, "--platform", platform, "--output", buildDir, "--mode", "release", "--version", version, "--source-commit", commit)
	manifestPath := filepath.Join(buildDir, "manifest.json")
	m1, ignoredPath, excludePath := mustReadJSON[M](t, manifestPath), jpath(fixture, "cmd/argocd-ls/ignored_delivery.go"), jpath(fixture, ".git/info/exclude")
	origExclude, _ := os.ReadFile(excludePath)
	_ = os.WriteFile(ignoredPath, []byte("package main\nfunc init(){println(\"UNCOMMITTED\")}\n"), 0o644)
	_ = os.WriteFile(excludePath, append(origExclude, []byte("\n/cmd/argocd-ls/ignored_delivery.go\n")...), 0o644)
	runDevtool(0, "native-build", "--root", fixture, "--platform", platform, "--output", buildDir2, "--mode", "release", "--version", version, "--source-commit", commit)
	eq(t, mustReadJSON[M](t, filepath.Join(buildDir2, "manifest.json"))["binarySHA256"], m1["binarySHA256"], "rebuild determinism")
	_ = os.Remove(ignoredPath)
	_ = os.WriteFile(excludePath, origExclude, 0o644)
	runDevtool(2, "native-build", "--root", fixture, "--platform", "unsupported/amd64", "--output", filepath.Join(work, "bad-plat"))
	runDevtool(2, "native-build", "--root", fixture, "--platform", platform, "--output", filepath.Join(work, "bad-commit"), "--mode", "release", "--version", version, "--source-commit", strings.Repeat("0", 40))
	runDevtool(0, "native-package", "--root", fixture, "--manifest", manifestPath, "--output", pkg1)
	runDevtool(0, "native-package", "--root", fixture, "--manifest", manifestPath, "--output", pkg2)
	eq(t, mustReadJSON[M](t, filepath.Join(pkg1, "package.json"))["archiveSHA256"], mustReadJSON[M](t, filepath.Join(pkg2, "package.json"))["archiveSHA256"], "native-package determinism")
	tampered, tamperedManifest := deepCloneMap(m1), filepath.Join(buildDir, "tampered.json")
	tampered["binarySHA256"] = strings.Repeat("0", 64)
	_ = os.WriteFile(tamperedManifest, []byte(toJSON(tampered)), 0o644)
	runDevtool(2, "native-package", "--root", fixture, "--manifest", tamperedManifest, "--output", filepath.Join(work, "tampered-pkg"))
	runDevtool(0, "release-stage", "--root", fixture, "--manifest", manifestPath, "--version", version, "--source-commit", commit, "--output", stage1)
	runDevtool(0, "release-stage", "--root", fixture, "--manifest", manifestPath, "--version", version, "--source-commit", commit, "--output", stage2)
	runDevtool(2, "release-stage", "--root", fixture, "--manifest", manifestPath, "--version", version, "--source-commit", commit, "--output", stage1)
	recMatches, _ := filepath.Glob(filepath.Join(stage1, "release-*.json"))
	identOut, err := exec.Command(filepath.Join(stage1, mustReadJSON[M](t, recMatches[0])["binaryAsset"].(string)), "version", "--json").Output()
	noErr(t, err)
	live, aggInputs := mustUnmarshal[M](t, identOut), filepath.Join(work, "agg-inputs")
	need(t, live["buildMode"] == "release" && live["sourceCommit"] == commit && live["dirty"] == false, "staged binary identity: %v", live)
	for _, plat := range []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64"} {
		dst := filepath.Join(aggInputs, strings.ReplaceAll(plat, "/", "-"))
		if plat == platform {
			entries, err := os.ReadDir(stage1)
			noErr(t, err)
			wt.Each(entries, func(e os.DirEntry) { writeFile(t, dst, e.Name(), mustRead(t, filepath.Join(stage1, e.Name()))) })
		} else {
			writeSyntheticReleasePlatform(t, dst, plat, version, commit)
		}
	}
	combined := filepath.Join(work, "combined")
	runDevtool(0, "release-collect", "--root", fixture, "--inputs", aggInputs, "--version", version, "--source-commit", commit, "--output", combined)
	sumLines := strings.Split(strings.TrimSpace(mustRead(t, filepath.Join(combined, "SHA256SUMS"))), "\n")
	need(t, len(sumLines) == 15, "SHA256SUMS lines=%d", len(sumLines))
	for _, line := range sumLines {
		digest, name, ok := strings.Cut(line, "  ")
		need(t, ok && name != "SHA256SUMS" && wt.SHA256Hex([]byte(mustRead(t, filepath.Join(combined, name)))) == digest, "SHA256SUMS %q", line)
	}
	held, chosen := filepath.Join(work, "held-linux-amd64"), filepath.Join(aggInputs, "linux-amd64")
	_ = os.Rename(chosen, held)
	runDevtool(2, "release-collect", "--root", fixture, "--inputs", aggInputs, "--version", version, "--source-commit", commit, "--output", filepath.Join(work, "missing-plat"))
	_ = os.Rename(held, chosen)
}
func writeSyntheticReleasePlatform(t *testing.T, folder, platform, version, commit string) {
	t.Helper()
	noErr(t, os.MkdirAll(folder, 0o755))
	suffix, isWin := strings.ReplaceAll(platform, "/", "-"), strings.HasPrefix(platform, "windows/")
	root := "argocd-ls-" + version + "-" + suffix
	exe, asset, archiveName, bin := wt.Pick(isWin, "argocd-ls.exe", "argocd-ls"), root+wt.Pick(isWin, ".exe", ""), root+wt.Pick(isWin, ".zip", ".tar.gz"), []byte("Synthetic aggregate fixture, not a native executable: "+platform)
	ident := M{"product": "argo-cd", "serverVersion": version, "adapterContractVersion": 1, "analysisReady": true, "configSchemaVersions": []int{1, 2}, "reportSchemaVersions": []int{1}, "toolkitVersion": "fixture", "catalogHash": strings.Repeat("a", 64), "sourceCommit": commit, "dirty": false, "buildMode": "release"}
	provBytes := []byte(toJSONIndent(M{"identity": ident, "platform": platform, "binarySHA256": wt.SHA256Hex(bin)}))
	files := map[string][]byte{exe: bin, "LICENSE": []byte("fixture license"), "NOTICE.txt": []byte("fixture notice"), "licenses/go/LICENSE": []byte("fixture Go license"), "licenses/go/PATENTS": []byte("fixture patent grant"), "licenses/argo-cd/fixture/LICENSE": []byte("fixture upstream license"), "provenance/build.json": provBytes}
	names, digests, arcBuf := slices.Sorted(maps.Keys(files)), map[string]string{}, &bytes.Buffer{}
	if isWin {
		zw := zip.NewWriter(arcBuf)
		for _, name := range names {
			hdr := &zip.FileHeader{Name: root + "/" + name, Method: zip.Store}
			hdr.SetMode(0o644)
			w, err := zw.CreateHeader(hdr)
			noErr(t, err)
			_, _ = w.Write(files[name])
		}
		_ = zw.Close()
	} else {
		gw := gzip.NewWriter(arcBuf)
		tw := tar.NewWriter(gw)
		for _, name := range names {
			noErr(t, tw.WriteHeader(&tar.Header{Name: root + "/" + name, Mode: 0o644, Size: int64(len(files[name]))}))
			_, _ = tw.Write(files[name])
		}
		_ = cmp.Or(tw.Close(), gw.Close())
	}
	wt.Each(names, func(name string) { digests[name] = wt.SHA256Hex(files[name]) })
	pkg := M{"platform": platform, "root": root, "archive": archiveName, "archiveSHA256": wt.SHA256Hex(arcBuf.Bytes()), "binarySHA256": wt.SHA256Hex(bin), "identity": ident, "buildManifestSHA256": wt.SHA256Hex(provBytes), "files": digests}
	_ = os.WriteFile(filepath.Join(folder, asset), bin, 0o644)
	_ = os.WriteFile(filepath.Join(folder, archiveName), arcBuf.Bytes(), 0o644)
	_ = os.WriteFile(filepath.Join(folder, "release-"+suffix+".json"), []byte(toJSONIndent(M{"schemaVersion": 1, "product": "argo-cd", "platform": platform, "version": version, "sourceCommit": commit, "binaryAsset": asset, "archiveAsset": archiveName, "package": pkg})), 0o644)
}
func TestSchemaQueryContracts(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", M{"fixtures": []string{"tests/fixtures/contracts/schema-query/cases.json", "tests/schema-query-repair-cases.json", "tests/schema-query-boundary-cases.json"}})
	commits := map[string]string{"3.0.0": "e98f483bfd5781df2592fef1aeed1148f150d9c9", "3.5.6": "c2b1e3017e2cec86b122172e861dcd026453ae44"}
	for _, fx := range []struct {
		name, rel string
		contract  bool
	}{{"core-contract", "tests/fixtures/contracts/schema-query/cases.json", true}, {"repair-cases", "tests/schema-query-repair-cases.json", false}, {"boundary-cases", "tests/schema-query-boundary-cases.json", false}} {
		t.Run(fx.name, func(t *testing.T) {
			casesPath := jpath(repoRoot, fx.rel)
			type schemaCase struct {
				ID, Text, Marker, Method, Apply, Expected                     string
				Labels, Forbidden, CandidateLabels, DiagnosticCodes, Contains []string
				ExactLabels                                                   *[]string
				Empty                                                         bool
				RangeText                                                     *string
				ExpectedDiagnostics                                           []M
			}
			cases := mustReadJSON[[]schemaCase](t, casesPath)
			need(t, len(cases) > 0, "%s has zero cases", fx.rel)
			if fx.contract {
				contract := mustReadJSON[struct {
					SchemaVersion int
					CaseIDs       []string
				}](t, filepath.Join(filepath.Dir(casesPath), "contract.json"))
				need(t, contract.SchemaVersion == 1, "contract schemaVersion=%d", contract.SchemaVersion)
				eq(t, wt.Map(cases, func(c schemaCase) string { return c.ID }), contract.CaseIDs, "contract caseIds")
			}
			for _, ver := range wt.Pick(testing.Short(), []string{"3.5.6"}, []string{"3.0.0", "3.5.6"}) {
				for _, snippets := range []bool{false, true} {
					t.Run(ver+"-"+wt.Pick(snippets, "snippets", "plain"), func(t *testing.T) {
						t.Parallel()
						ws := setupWS(t, map[string]string{".argocd-ls.yaml": "schemaVersion: 1\ntargetVersion: \"" + ver + "\"\n"})
						inputPath, client, rev := filepath.Join(ws, "input.yaml"), startLSP(t, []string{ws}, false, lspClientOpts{Snippets: boolPtr(snippets)}), 0
						for _, c := range cases {
							marker := cmp.Or(c.Marker, "|")
							idx, plain, method := strings.Index(c.Text, marker), strings.Replace(c.Text, marker, "", 1), cmp.Or(c.Method, "completion")
							need(t, idx >= 0, "%s: marker %q missing", c.ID, marker)
							rev++
							diags := wt.Pick(rev == 1, func() []M { return client.open(inputPath, plain, rev, true) }, func() []M { return client.edit(inputPath, rev, M{"text": plain}, true) })()
							resp := client.Request("textDocument/"+method, tdPos(inputPath, positionUTF16(plain, idx)))
							need(t, resp["error"] == nil, "%s/%s: error=%v", ver, c.ID, resp["error"])
							if len(c.ExpectedDiagnostics) > 0 {
								eq(t, wt.Map(diags, func(d M) M {
									return M{"uri": wt.Pick(d["uri"] == fileURI(inputPath), any("$INPUT"), d["uri"]), "range": d["range"], "code": d["code"], "source": d["source"], "severity": d["severity"]}
								}), c.ExpectedDiagnostics, ver+"/"+c.ID+" exactDiagnostics")
								ec, rep, _ := checkCLI(t, "check", "--root", setupWS(t, map[string]string{".argocd-ls.yaml": "schemaVersion: 1\ntargetVersion: \"" + ver + "\"\n", "input.yaml": plain}), "--format", "json")
								wantExit := wt.Pick(slices.ContainsFunc(c.ExpectedDiagnostics, func(d M) bool { return intFromAny(d["severity"]) == 1 }), 1, 0)
								need(t, rep["analysisComplete"] == true && intFromAny(rep["resourcesAnalyzed"]) == 1 && ec == wantExit, "%s/%s CLI parity", ver, c.ID)
							}
							if method == "hover" {
								if c.Empty {
									need(t, resp["result"] == nil, "%s/%s expected nil hover", ver, c.ID)
									continue
								}
								val, _ := resp["result"].(M)["contents"].(M)["value"].(string)
								need(t, !strings.Contains(val, "<nil>"), "%s/%s <nil> in hover", ver, c.ID)
								wt.Each(c.Contains, func(sub string) {
									need(t, strings.Contains(val, strings.ReplaceAll(strings.ReplaceAll(sub, "$TARGET", ver), "$COMMIT", commits[ver])), "%s/%s hover missing %q", ver, c.ID, sub)
								})
								continue
							}
							items, labelSet := mapSlice(resp["result"]), map[string]bool{}
							labels := make([]string, len(items))
							for i, item := range items {
								labels[i], labelSet[item["label"].(string)] = item["label"].(string), true
								te, _ := item["textEdit"].(M)
								newText, _ := te["newText"].(string)
								need(t, wt.Pick(item["insertTextFormat"] != nil, intFromAny(item["insertTextFormat"]), 1) == 1 && !strings.Contains(newText, "${"), "%s/%s non-plain completion", ver, c.ID)
							}
							need(t, !c.Empty || len(items) == 0, "%s/%s expected empty completions", ver, c.ID)
							wt.Each(c.Labels, func(w string) { need(t, labelSet[w], "%s/%s missing %q", ver, c.ID, w) })
							wt.Each(c.Forbidden, func(f string) { need(t, !labelSet[f], "%s/%s forbidden %q", ver, c.ID, f) })
							wt.DoIf(c.ExactLabels != nil, func() { eq(t, sortedCopy(labels), sortedCopy(*c.ExactLabels), ver+"/"+c.ID+" exactLabels") })
							wt.Each(c.DiagnosticCodes, func(dc string) { need(t, hasDiagCode(diags, dc), "%s/%s missing diag %s", ver, c.ID, dc) })
							if c.Apply != "" {
								chosen := findItem(items, "label", c.Apply)
								need(t, chosen != nil && chosen["textEdit"] != nil, "%s/%s missing textEdit", ver, c.ID)
								te := chosen["textEdit"].(M)
								r := te["range"].(M)
								a, b := offsetUTF16(plain, r["start"].(M)), offsetUTF16(plain, r["end"].(M))
								actual := plain[:a] + te["newText"].(string) + plain[b:]
								need(t, (c.RangeText == nil || plain[a:b] == *c.RangeText) && actual == c.Expected, "%s/%s applied mismatch", ver, c.ID)
								rev++
								need(t, !hasDiagCode(client.edit(inputPath, rev, M{"text": actual}, true), "YAML_PROJECTION_INCOMPLETE"), "%s/%s broke projection", ver, c.ID)
							}
						}
					})
				}
			}
		})
	}
}
func TestAliasProjectionAndDepthRecovery(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", M{"fixture": "tests/alias-projection-cases.json"})
	cfg356 := strings.Replace(fixtureConfig, "3.0.0", "3.5.6", 1)
	t.Run("alias-projection-cli", func(t *testing.T) {
		doc := mustReadJSON[struct {
			Cases []struct {
				ID, Text               string
				ScalarBytes, Resources int
				ExpectedCodes          []string
				ProjectionComplete     bool
			}
		}](t, jpath(repoRoot, "tests/alias-projection-cases.json"))
		for _, tc := range doc.Cases {
			text := wt.Pick(tc.ScalarBytes > 0, strings.ReplaceAll(tc.Text, "SCALAR_BOUNDARY_VALUE", strings.Repeat("x", tc.ScalarBytes)), tc.Text)
			ec, rep, _ := checkCLI(t, "check", "--root", setupWS(t, map[string]string{".argocd-ls.yaml": cfg356, "project.yaml": fixtureProj, "input.yaml": text}), "--format", "json")
			hasErr := slices.ContainsFunc(tc.ExpectedCodes, func(c string) bool { return c != "SCHEMA_UNKNOWN_FIELD" })
			need(t, ec == wt.Pick(!tc.ProjectionComplete, 2, wt.Pick(hasErr, 1, 0)) && rep["analysisComplete"] == tc.ProjectionComplete && len(mapSlice(rep["configurationErrors"])) == 0 && intFromAny(rep["resourcesAnalyzed"]) == tc.Resources+1 && intFromAny(rep["filesAnalyzed"]) == wt.Pick(tc.ProjectionComplete, 3, 2), "%s: exit=%d rep=%v", tc.ID, ec, rep)
			eq(t, extractStrings(mapSlice(rep["diagnostics"]), "code", true), sortedCopy(tc.ExpectedCodes), tc.ID+" codes")
		}
	})
	t.Run("alias-provenance-lsp-and-depth-recovery", func(t *testing.T) {
		aliasText := "# \u4e2d\u6587 \U0001f600\r\napiVersion: argoproj.io/v1alpha1\r\nkind: Application\r\nmetadata:\r\n  name: &p team\r\nspec:\r\n  project: *p\r\n  destin: {server: https://kubernetes.default.svc, namespace: default}\r\n  source: {repoURL: https://example.org/repo}\r\n"
		ws := setupWS(t, map[string]string{".argocd-ls.yaml": cfg356, "project.yaml": fixtureProj, "app.yaml": aliasText})
		appPath, client, off := filepath.Join(ws, "app.yaml"), startLSP(t, []string{ws}, false, lspClientOpts{}), strings.Index(aliasText, "destin:")
		need(t, hasDiagCode(client.open(appPath, aliasText, 1, true), "SCHEMA_UNKNOWN_FIELD"), "missing SCHEMA_UNKNOWN_FIELD")
		fix := findFix(client.CodeActions(appPath, positionUTF16(aliasText, off), positionUTF16(aliasText, off+6)), "FIX_FIELD_NAME", "")
		need(t, fix != nil, "missing FIX_FIELD_NAME")
		eq(t, applyTextEdits(aliasText, mapSlice(client.ResolveDocChange(fix)["edits"])), strings.Replace(aliasText, "destin:", "destination:", 1), "CRLF/UTF-16 edit")
		deep := strings.Builder{}
		deep.WriteString("apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: deep}\nspec:\n")
		for i := range 300 {
			deep.WriteString(strings.Repeat("  ", i+1) + "x:\n")
		}
		need(t, len(client.edit(appPath, 2, M{"text": deep.String()}, true)) > 0 && len(client.edit(appPath, 3, M{"text": fixtureApp}, true)) == 0, "depth recovery failed")
	})
}
func TestSubprocessLSPLifecycle25Cases(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-lsp", M{"cases": 25})
	const valid = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: sample\nspec:\n  project: default\n"
	invalid := strings.Replace(valid, "project: default", "project: 42", 1)
	ws := setupWS(t, map[string]string{".argocd-ls.yaml": "schemaVersion: 1\ntargetVersion: \"3.0.0\"\n", "project.yaml": "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: default\n  namespace: argocd\nspec:\n  sourceRepos: [\"*\"]\n  destinations: [{server: \"*\", namespace: \"*\"}]\n", "app.yaml": valid})
	cfgPath, projPath, appPath, client := filepath.Join(ws, ".argocd-ls.yaml"), filepath.Join(ws, "project.yaml"), filepath.Join(ws, "app.yaml"), startLSP(t, []string{ws}, true, lspClientOpts{})
	client.mu.Lock()
	caps := client.allMsgs[0]["result"].(M)["capabilities"].(M)
	client.mu.Unlock()
	need(t, caps["renameProvider"].(M)["prepareProvider"] == true && intFromAny(caps["textDocumentSync"].(M)["change"]) == 2, "capabilities: %v", caps)
	need(t, hasDiagCode(client.open(appPath, invalid, 1, true), "SCHEMA_TYPE") && !hasDiagCode(client.edit(appPath, 2, M{"range": rng(5, 11, 5, 13), "text": "default"}, true), "SCHEMA_TYPE") && hasDiagCode(client.edit(appPath, 3, M{"text": invalid}, true), "SCHEMA_TYPE"), "open/change")
	client.edit(appPath, 2, M{"text": valid}, false)
	need(t, hasDiagCode(client.edit(appPath, 4, M{"range": rng(5, 11, 5, 13), "text": "43"}, true), "SCHEMA_TYPE") && hasDiagCode(client.open(cfgPath, "schemaVersion: 1\ntargetVersion: \"99.0.0\"\n", 1, true), "TARGET_UNKNOWN") && !hasDiagCode(client.WaitDiagnostics(appPath, 4, ""), "SCHEMA_TYPE"), "stale/invalid config")
	client.edit(cfgPath, 2, M{"text": "schemaVersion: 1\ntargetVersion: \"3.5.6\"\ncontrolPlaneNamespace: argocd\n"}, false)
	need(t, hasDiagCode(client.WaitDiagnostics(appPath, 4, ""), "SCHEMA_TYPE") && len(client.edit(appPath, 5, M{"text": "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nspec:\n  project: 42\n"}, true)) == 0, "config recovery / gvk change")
	client.edit(appPath, 6, M{"text": valid}, true)
	defs, refs := client.ReqList("textDocument/definition", tdPos(appPath, pos(5, 12))), client.ReqList("textDocument/references", M{"textDocument": M{"uri": fileURI(projPath)}, "position": pos(3, 9), "context": M{"includeDeclaration": false}})
	syms, hoverVal := client.ReqList("textDocument/documentSymbol", M{"textDocument": M{"uri": fileURI(appPath)}}), client.RequestSettled("textDocument/hover", tdPos(appPath, pos(5, 5)))["result"].(M)["contents"].(M)["value"].(string)
	need(t, len(defs) == 1 && defs[0]["uri"] == fileURI(projPath) && intFromAny(defs[0]["range"].(M)["start"].(M)["line"]) == 3 && len(refs) == 1 && refs[0]["uri"] == fileURI(appPath) && findItem(syms, "name", "sample") != nil && strings.Contains(hoverVal, "string") && strings.Contains(hoverVal, "3.5.6"), "nav/hover")
	typo := strings.Replace(valid, "project: default", "proj: default", 1)
	client.edit(appPath, 7, M{"text": typo}, true)
	need(t, findItem(client.ReqList("textDocument/completion", tdPos(appPath, pos(5, 6))), "label", "project") != nil, "completion missing project")
	fixAction := findFix(client.CodeActions(appPath, pos(5, 2), pos(5, 6)), "FIX_FIELD_NAME", "")
	need(t, fixAction != nil, "missing FIX_FIELD_NAME")
	docChange := client.ResolveDocChange(fixAction)
	td, edit := docChange["textDocument"].(M), mapSlice(docChange["edits"])[0]
	need(t, td["uri"] == fileURI(appPath) && intFromAny(td["version"]) == 7 && edit["newText"] == "project" && !hasDiagCode(client.edit(appPath, 8, M{"range": edit["range"].(M), "text": edit["newText"].(string)}, true), "SCHEMA_UNKNOWN_FIELD"), "field-fix")
	sr := client.Request("codeAction/resolve", fixAction)
	need(t, sr["error"] != nil && intFromAny(sr["error"].(M)["code"]) == -32801 && hasDiagCode(client.edit(appPath, 9, M{"text": typo}, true), "SCHEMA_UNKNOWN_FIELD"), "stale fix / undo")
	client.edit(appPath, 10, M{"text": strings.Replace(valid, "project: default", "proj: 42", 1)}, true)
	need(t, findFix(client.CodeActions(appPath, pos(5, 2), pos(5, 6)), "FIX_FIELD_NAME", "") == nil, "offered unsafe fix")
	client.Notify("workspace/didChangeWorkspaceFolders", M{"event": M{"removed": []M{{"uri": fileURI(ws), "name": "workspace"}}, "added": []any{}}})
	_, err := client.Wait(func(m M) bool {
		p, _ := m["params"].(M)
		return m["method"] == "textDocument/publishDiagnostics" && p["uri"] == fileURI(appPath) && len(mapSlice(p["diagnostics"])) == 0
	}, 10*time.Second)
	noErr(t, err)
	client.Notify("workspace/didChangeWorkspaceFolders", M{"event": M{"removed": []any{}, "added": []M{{"uri": fileURI(ws), "name": "workspace"}}}})
	need(t, hasDiagCode(client.WaitDiagnostics(appPath, 10, ""), "SCHEMA_UNKNOWN_FIELD") && hasDiagCode(client.edit(appPath, 11, M{"text": strings.Replace(valid, "project: default", "project: missing", 1)}, true), "CD_PROJECT_UNRESOLVED"), "added-root/v11")
	candFix := findFix(client.CodeActions(appPath, pos(5, 11), pos(5, 18)), "FIX_REFERENCE_CANDIDATE", "")
	need(t, candFix != nil, "missing FIX_REFERENCE_CANDIDATE")
	candEdit := mapSlice(client.ResolveDocChange(candFix)["edits"])[0]
	need(t, !hasDiagCode(client.edit(appPath, 12, M{"range": candEdit["range"].(M), "text": candEdit["newText"].(string)}, true), "CD_PROJECT_UNRESOLVED"), "candidate fix")
	enumPath := filepath.Join(ws, "enum.yaml")
	need(t, hasDiagCode(client.open(enumPath, "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata:\n  name: set\nspec:\n  generators: []\n  syncPolicy:\n    applicationsSync: wrong\n  template:\n    metadata:\n      name: child\n    spec:\n      project: default\n      destination: {server: x, namespace: default}\n", 1, true), "SCHEMA_CONSTRAINT"), "enum-fix")
	enumFix := findFix(client.CodeActions(enumPath, pos(7, 22), pos(7, 27)), "FIX_ENUM_VALUE", "\"sync\"")
	need(t, enumFix != nil, "missing FIX_ENUM_VALUE")
	enumEdit := mapSlice(client.ResolveDocChange(enumFix)["edits"])[0]
	need(t, !hasDiagCode(client.edit(enumPath, 2, M{"range": enumEdit["range"].(M), "text": enumEdit["newText"].(string)}, true), "SCHEMA_CONSTRAINT"), "enum-fix apply")
	client.edit(appPath, 13, M{"text": valid + "---\n" + strings.Replace(strings.Replace(valid, "name: sample", "name: other", 1), "project: default", "project: missing", 1)}, true)
	need(t, findFix(client.CodeActions(appPath, pos(5, 11), pos(5, 18)), "FIX_REFERENCE_CANDIDATE", "") == nil, "borrowed other doc error")
	client.edit(appPath, 14, M{"text": "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: sources\nspec:\n  project: default\n  sources:\n    - repoURL: https://example.org/values\n      ref: values\n    - repoURL: https://example.org/chart\n      helm:\n        valueFiles:\n          - $values/values.yaml\n  destination: {server: x, namespace: default}\n"}, true)
	sDefs, sRefs := client.ReqList("textDocument/definition", tdPos(appPath, pos(12, 16))), client.ReqList("textDocument/references", M{"textDocument": M{"uri": fileURI(appPath)}, "position": pos(8, 13), "context": M{"includeDeclaration": false}})
	need(t, len(sDefs) == 1 && intFromAny(sDefs[0]["range"].(M)["start"].(M)["line"]) == 8 && len(sRefs) == 1 && intFromAny(sRefs[0]["range"].(M)["start"].(M)["line"]) == 12, "source-ref nav")
}
func TestWorkspaceOwnershipDeliveryAndObservability(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", nil)
	t.Run("nested-roots-and-watcher-invalidation", func(t *testing.T) {
		parent := setupWS(t, map[string]string{".argocd-ls.yaml": fixtureConfig, "project.yaml": fixtureProj, "current.yaml": fixtureApp, "nested/.argocd-ls.yaml": strings.Replace(fixtureConfig, "3.0.0", "3.6.1", 1), "nested/project.yaml": fixtureProj, "nested/current.yaml": fixtureApp})
		child := filepath.Join(parent, "nested")
		projParent, appParent, projChild, appChild, teamPos := filepath.Join(parent, "project.yaml"), filepath.Join(parent, "current.yaml"), filepath.Join(child, "project.yaml"), filepath.Join(child, "current.yaml"), posAt(fixtureApp, "team", 0)
		client := startLSP(t, []string{parent, child}, false, lspClientOpts{DynamicWatch: true, ServerRequest: func(M) (any, error) { return nil, nil }})
		client.open(appParent, fixtureApp, 1, true)
		client.open(appChild, fixtureApp, 1, true)
		defP, defC := client.ReqList("textDocument/definition", tdPos(appParent, teamPos)), client.ReqList("textDocument/definition", tdPos(appChild, teamPos))
		client.mu.Lock()
		hasReg := findItem(client.hostReqs, "method", "client/registerCapability") != nil
		client.mu.Unlock()
		need(t, hasReg && len(defP) == 1 && defP[0]["uri"] == fileURI(projParent) && len(defC) == 1 && defC[0]["uri"] == fileURI(projChild), "nested roots")
		writeFile(t, parent, "project.yaml", strings.Replace(fixtureProj, "name: team", "name: renamed", 1))
		client.Notify("workspace/didChangeWatchedFiles", M{"changes": []M{{"uri": fileURI(projParent), "type": 2}}})
		for dl := time.Now().Add(8 * time.Second); len(client.ReqList("textDocument/definition", tdPos(appParent, teamPos))) > 0; time.Sleep(30 * time.Millisecond) {
			need(t, time.Now().Before(dl), "parent invalidation timed out")
		}
		stillC := client.ReqList("textDocument/definition", tdPos(appChild, teamPos))
		need(t, len(stillC) == 1 && stillC[0]["uri"] == fileURI(projChild), "child root affected")
	})
	t.Run("work-observability-and-cancel-release", func(t *testing.T) {
		ws := setupWS(t, map[string]string{".argocd-ls.yaml": fixtureConfig + "exclude: [\"heavy.yaml\"]\n", "project.yaml": strings.ReplaceAll(fixtureProj, "\n", "\r\n"), "current.yaml": fixtureApp})
		for i := range 120 {
			writeFile(t, ws, fmt.Sprintf("foreign/%04d.yaml", i), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: ordinary}\n")
		}
		heavyParts := make([]string, 600)
		for i := range heavyParts {
			heavyParts[i] = strings.Replace(fixtureApp, "name: app", fmt.Sprintf("name: heavy%d", i), 1)
		}
		heavyText := strings.Join(heavyParts, "---\n")
		projPath, appPath, heavyPath := filepath.Join(ws, "project.yaml"), filepath.Join(ws, "current.yaml"), writeFile(t, ws, "heavy.yaml", heavyText)
		cOff := startLSP(t, []string{ws}, false, lspClientOpts{Trace: false})
		cOff.open(appPath, fixtureApp, 1, true)
		cOff.Close()
		need(t, len(cOff.WorkRecords()) == 0, "Trace=false emitted records")
		cOn := startLSP(t, []string{ws}, false, lspClientOpts{Trace: true, ColdSchemas: true})
		cOn.open(appPath, fixtureApp, 1, true)
		for range 4 {
			need(t, cOn.RequestSettled("textDocument/hover", tdPos(appPath, posAt(fixtureApp, "repoURL", 0)))["error"] == nil, "warm hover")
		}
		_ = cOn.RequestSettled("textDocument/documentSymbol", M{"textDocument": M{"uri": fileURI(projPath)}})
		cOn.open(heavyPath, heavyText, 1, false)
		cOn.sendRaw("textDocument/codeAction", M{"textDocument": M{"uri": fileURI(heavyPath)}, "range": rng(5, 2, 5, 15), "context": M{"diagnostics": []any{}}}, 700)
		waitEv := func(d time.Duration, events ...string) bool {
			for dl := time.Now().Add(d); time.Now().Before(dl); time.Sleep(10 * time.Millisecond) {
				if slices.ContainsFunc(cOn.WorkRecords(), func(r M) bool {
					return jsonIDEquals(r["requestId"], 700) && slices.Contains(events, fmt.Sprint(r["event"]))
				}) {
					return true
				}
			}
			return false
		}
		started700 := waitEv(time.Second, "started")
		cOn.Notify("$/cancelRequest", M{"id": 700})
		cancelResp, err := cOn.Wait(func(m M) bool { return jsonIDEquals(m["id"], 700) }, 5*time.Second)
		noErr(t, err)
		errObj, hasErr := cancelResp["error"].(M)
		need(t, (!hasErr || intFromAny(errObj["code"]) == -32800) && (!started700 || waitEv(5*time.Second, "completed", "worker-released")) && cOn.RequestSettled("argocd/compatibility", M{"textDocument": M{"uri": fileURI(appPath)}})["error"] == nil, "cancel/follow-up")
		need(t, cOn.Close() == 0, "close cOn")
		schemaCompiles, factsRestored := 0, 0
		for _, r := range cOn.WorkRecords() {
			if r["event"] == "completed" || r["event"] == "worker-released" {
				w, _ := r["work"].(M)
				schemaCompiles, factsRestored = schemaCompiles+intFromAny(w["schemaCompiles"]), factsRestored+intFromAny(w["factsRestored"])
			}
		}
		need(t, schemaCompiles > 0 && factsRestored > 0, "worktrace counts %d %d", schemaCompiles, factsRestored)
	})
}
func TestLocalSourceRenameSymbolsAndBackpressure(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", nil)
	const sourceYAML = "# \u5f53\u524d \U0001f600\napiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: source-app\nspec:\n  project: team\n  sources:\n    - repoURL: https://example.org/values\n      ref: values\n    - repoURL: https://example.org/chart\n      path: chart\n      ref: charts\n      helm:\n        valueFiles: [\"$values/values.yaml\", '$values/\u8def\u5f84\U0001f600.yaml']\n        fileParameters:\n          - name: config\n            path: \"$values/config.json\"\n  destination: {server: x, namespace: default}\n"
	t.Run("versioned-local-rename-and-symbols", func(t *testing.T) {
		neighbor := strings.ReplaceAll(strings.Replace(sourceYAML, "source-app", "neighbor-app", 1), "values", "neighbor")
		text := strings.ReplaceAll(sourceYAML+"---\n"+neighbor, "\n", "\r\n")
		ws := setupWS(t, map[string]string{".argocd-ls.yaml": fixtureConfig, "project.yaml": fixtureProj, "app.yaml": text})
		appPath, client := filepath.Join(ws, "app.yaml"), startLSP(t, []string{ws}, false, lspClientOpts{})
		client.open(appPath, text, 1, true)
		need(t, client.RequestSettled("textDocument/prepareRename", tdPos(appPath, posAt(text, "ref: values", 5)))["result"].(M)["placeholder"] == "values" && client.RequestSettled("textDocument/prepareRename", tdPos(appPath, posAt(text, "config.json", 0)))["result"] == nil, "prepareRename")
		for _, bad := range []string{"charts", "bad name"} {
			p := tdPos(appPath, posAt(text, "ref: values", 5))
			p["newName"] = bad
			need(t, client.RequestSettled("textDocument/rename", p)["error"] != nil, "rename %q", bad)
		}
		p := tdPos(appPath, posAt(text, "ref: values", 5))
		p["newName"] = "settings"
		docChanges := mapSlice(client.RequestSettled("textDocument/rename", p)["result"].(M)["documentChanges"])
		edits := mapSlice(docChanges[0]["edits"])
		updated := applyTextEdits(text, edits)
		parts := strings.Split(updated, "---\r\n")
		need(t, len(docChanges) == 1 && intFromAny(docChanges[0]["textDocument"].(M)["version"]) == 1 && len(edits) == 4 && len(parts) == 2 && !strings.Contains(parts[0], "$values/") && strings.Count(parts[0], "$settings/") == 3 && parts[1] == strings.ReplaceAll(neighbor, "\n", "\r\n") && !slices.ContainsFunc(client.edit(appPath, 2, M{"text": updated}, true), func(d M) bool { return intFromAny(d["severity"]) == 1 }), "rename result")
		eq(t, extractStrings(client.ReqList("workspace/symbol", M{"query": ""}), "name", true), []string{"neighbor-app", "source-app", "team"}, "workspace/symbol")
		for i, badText := range []string{strings.Replace(sourceYAML, "ref: charts", "ref: values", 1), strings.Replace(strings.Replace(sourceYAML, "name: source-app", "name: source-app\n  annotations: {copy: &shared values}", 1), "ref: values", "ref: *shared", 1)} {
			client.edit(appPath, 3+i, M{"text": badText}, true)
			rp := tdPos(appPath, posAt(badText, "$values/", 1))
			rp["newName"] = "settings"
			denied := client.RequestSettled("textDocument/rename", rp)
			need(t, denied["error"] != nil && denied["result"] == nil, "refusal v%d", 3+i)
		}
	})
	t.Run("bounded-inflight-and-recovery", func(t *testing.T) {
		sb := strings.Builder{}
		sb.WriteString(fixtureApp + "  info:\n")
		for i := range 1800 {
			fmt.Fprintf(&sb, "    - {name: item-%d, value: value-%d}\n", i, i)
		}
		heavyText := sb.String()
		ws := setupWS(t, map[string]string{".argocd-ls.yaml": fixtureConfig, "project.yaml": fixtureProj, "a.yaml": fixtureApp, "app.yaml": heavyText})
		firstPath, heavyPath, client := filepath.Join(ws, "a.yaml"), filepath.Join(ws, "app.yaml"), startLSP(t, []string{ws}, false, lspClientOpts{})
		client.open(firstPath, fixtureApp, 1, true)
		client.open(heavyPath, heavyText, 1, true)
		params, burst, received, busy, useful := tdPos(heavyPath, posAt(heavyText, "project: team", 0)), 128, map[int]M{}, 0, 0
		for id := 10000; id < 10000+burst; id++ {
			client.sendRaw("textDocument/hover", params, id)
		}
		for len(received) < burst {
			m, err := client.Wait(func(msg M) bool { id := intFromAny(msg["id"]); return id >= 10000 && id < 10000+burst }, 25*time.Second)
			noErr(t, err)
			received[intFromAny(m["id"])] = m
		}
		for _, r := range received {
			errObj, ok := r["error"].(M)
			isBusy := ok && intFromAny(errObj["code"]) == -32803
			busy, useful = busy+wt.B2i(isBusy), useful+wt.B2i(!isBusy && r["result"] != nil)
		}
		need(t, useful > 0 && busy+useful == burst && client.RequestSettled("textDocument/hover", params)["result"] != nil, "burst %d/%d", busy, useful)
	})
}
func TestProjectRenameAllScenarios(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", M{"scenarios": 15})
	const cfg356, setYAML = "schemaVersion: 1\ntargetVersion: \"3.5.6\"\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n", "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata: {name: set}\nspec:\n  generators: []\n  template:\n    metadata: {name: child}\n    spec:\n      project: team\n      source: {repoURL: https://example.org/repo}\n      destination: {server: https://kubernetes.default.svc, namespace: default}\n"
	genYAML := strings.Replace(strings.Replace(setYAML, "  generators: []\n", "  generators:\n    - list:\n        elements: [{name: child}]\n        template:\n          spec:\n            project: team\n", 1), "\n    spec:\n      project: team\n", "\n    spec:\n      project: ignored-base\n", 1)
	aliasApp := strings.Replace(strings.Replace(fixtureApp, "  name: app\n", "  name: app\n  annotations: {project: &binding team}\n", 1), "project: team\n", "project: *binding\n", 1)
	for _, tc := range []struct {
		name, relSel, needle, token, newName, cfg, addFile, addBody string
		neg                                                         bool
	}{
		{name: "three-file-dirty"}, {name: "from-application", relSel: "app.yaml", needle: "project: team"}, {name: "appset-generator", relSel: "set.yaml", needle: "project: team"},
		{name: "duplicate", addFile: "duplicate.yaml", addBody: fixtureProj, neg: true}, {name: "alias", neg: true}, {name: "dynamic", neg: true},
		{name: "new-name-declared", addFile: "existing.yaml", addBody: strings.Replace(fixtureProj, "name: team", "name: platform", 1), neg: true},
		{name: "new-name-unresolved-reference", addFile: "orphan.yaml", addBody: strings.Replace(strings.Replace(fixtureApp, "name: app", "name: orphan", 1), "project: team", "project: platform", 1), neg: true},
		{name: "namespace-boundary", addFile: "other-namespace.yaml", addBody: strings.Replace(fixtureProj, "namespace: argocd", "namespace: unrelated", 1)},
		{name: "scope-boundary"}, {name: "closed-reference", neg: true}, {name: "invalid-name", newName: "bad name", neg: true},
		{name: "open-policy", cfg: strings.Replace(cfg356, "referencePolicy: closed", "referencePolicy: open", 1), neg: true},
		{name: "default-project", needle: "name: default", token: "default", neg: true}, {name: "new-default-name", newName: "default", neg: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prefix := wt.Pick(tc.name == "scope-boundary", "left/", "")
			files := map[string]string{prefix + "project.yaml": fixtureProj, prefix + "app.yaml": fixtureApp, prefix + "set.yaml": setYAML}
			buffers, cfg, selected, needle, token, newName := maps.Clone(files), cmp.Or(tc.cfg, cfg356), prefix+cmp.Or(tc.relSel, "project.yaml"), cmp.Or(tc.needle, "name: team"), cmp.Or(tc.token, "team"), cmp.Or(tc.newName, "platform")
			wt.SetIf(tc.addFile != "", files, tc.addFile, tc.addBody)
			wt.SetIf(tc.name == "duplicate", buffers, tc.addFile, tc.addBody)
			switch tc.name {
			case "three-file-dirty":
				files[prefix+"app.yaml"], buffers[prefix+"app.yaml"] = strings.Replace(fixtureApp, "project: team", "project: disk-only", 1), fixtureApp+"# unsaved editor content\n"
			case "appset-generator":
				files[prefix+"set.yaml"], buffers[prefix+"set.yaml"] = genYAML, genYAML
			case "alias":
				files[prefix+"app.yaml"], buffers[prefix+"app.yaml"] = aliasApp, aliasApp
			case "dynamic":
				u := strings.Replace(setYAML, "project: team", "project: \"{{project}}\"", 1)
				files[prefix+"set.yaml"], buffers[prefix+"set.yaml"] = u, u
			case "scope-boundary":
				cfg, files["right/project.yaml"], files["right/app.yaml"] = cfg+"scopes:\n  - name: left\n    include: [\"left/*.yaml\"]\n  - name: right\n    include: [\"right/*.yaml\"]\n", fixtureProj, fixtureApp
			case "default-project":
				for k := range buffers {
					u := strings.ReplaceAll(strings.ReplaceAll(files[k], "name: team", "name: default"), "project: team", "project: default")
					files[k], buffers[k] = u, u
				}
			}
			ws := setupWS(t, files)
			writeFile(t, ws, ".argocd-ls.yaml", cfg)
			client, versions := startLSP(t, []string{ws}, false, lspClientOpts{}), map[string]int{}
			for i, rel := range slices.Sorted(maps.Keys(buffers)) {
				if tc.name != "closed-reference" || !strings.HasSuffix(rel, "set.yaml") {
					versions[rel] = 7 + i*2
					client.open(jpath(ws, rel), buffers[rel], versions[rel], true)
				}
			}
			params := tdPos(jpath(ws, selected), posAt(buffers[selected], needle, len(needle)-len(token)))
			prep, ren := client.RequestSettled("textDocument/prepareRename", params), client.RequestSettled("textDocument/rename", M{"textDocument": params["textDocument"], "position": params["position"], "newName": newName})
			if tc.neg {
				need(t, ren["error"] != nil && ren["result"] == nil, "%s expected refusal", tc.name)
			} else {
				changes := mapSlice(ren["result"].(M)["documentChanges"])
				need(t, prep["result"].(M)["placeholder"] == token && len(changes) == 3, "%s prepare/changes=%d", tc.name, len(changes))
				applied, lastRel := map[string]string{}, ""
				for _, ch := range changes {
					td, matchedRel := ch["textDocument"].(M), ""
					for rel := range buffers {
						wt.Set(&matchedRel, fileURI(jpath(ws, rel)) == td["uri"], rel)
					}
					need(t, matchedRel != "" && intFromAny(td["version"]) == versions[matchedRel], "%s target", tc.name)
					after := applyTextEdits(buffers[matchedRel], mapSlice(ch["edits"]))
					eq(t, after, wt.Pick(strings.HasSuffix(matchedRel, "project.yaml"), strings.Replace(buffers[matchedRel], "name: team", "name: \"platform\"", 1), strings.Replace(buffers[matchedRel], "project: team", "project: \"platform\"", 1)), tc.name+" "+matchedRel)
					applied[matchedRel], versions[matchedRel], lastRel = after, versions[matchedRel]+1, matchedRel
					client.edit(jpath(ws, matchedRel), versions[matchedRel], M{"text": after}, false)
				}
				diags, def := client.WaitDiagnostics(jpath(ws, lastRel), versions[lastRel], ""), client.ReqList("textDocument/definition", tdPos(jpath(ws, prefix+"app.yaml"), posAt(applied[prefix+"app.yaml"], "project: \"platform\"", len("project: \""))))
				need(t, !slices.ContainsFunc(diags, func(d M) bool {
					return intFromAny(d["severity"]) == 1 && (d["code"] == "CD_PROJECT_UNRESOLVED" || d["code"] == "CD_APPSET_STATIC_FIELD")
				}) && len(def) == 1 && def[0]["uri"] == fileURI(jpath(ws, prefix+"project.yaml")), "%s post-rename", tc.name)
			}
			for rel, body := range files {
				eq(t, mustRead(t, jpath(ws, rel)), body, tc.name+" disk "+rel)
			}
		})
	}
}
func TestAnalysisStatusAndCompatibility(t *testing.T) {
	t.Parallel()
	recordTest(t, "hybrid-cli-lsp", M{"fixture": "tests/fixtures/compatibility-check-before.json"})
	const cfg356, openCfg, compatLabel = "schemaVersion: 1\ntargetVersion: \"3.5.6\"\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n", "schemaVersion: 1\nreferencePolicy: open\n", "candidates under modeled static constraints"
	t.Run("analysis-status-guards", func(t *testing.T) {
		extras := map[string][2]string{"broken": {"broken.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata: [\n"}, "duplicate": {"duplicate.yaml", fixtureProj}, "dynamic": {"dynamic.yaml", strings.Replace(strings.Replace(fixtureApp, "name: app", "name: dynamic", 1), "project: team", "project: \"{{project}}\"", 1)}}
		for _, sc := range []struct{ name, config, extra, want string }{
			{"closed-file", cfg356, "", "AFFECTED_FILE_NOT_OPEN"}, {"incomplete", cfg356, "broken", "INDEX_INCOMPLETE"}, {"ambiguous", cfg356, "duplicate", "AMBIGUOUS_BINDING"},
			{"dynamic", cfg356, "dynamic", "DYNAMIC_REFERENCE"}, {"namespace", strings.Replace(cfg356, "controlPlaneNamespace: argocd\n", "", 1), "", "TARGET_UNKNOWN"},
			{"open-policy", strings.Replace(cfg356, "referencePolicy: closed", "referencePolicy: open", 1), "", "REFERENCE_SCOPE_OPEN"}, {"isolated", cfg356 + "exclude: [\"excluded/**\"]\n", "", "ISOLATED_DOCUMENT"},
		} {
			relApp := wt.Pick(sc.name == "isolated", "excluded/app.yaml", "app.yaml")
			ws := setupWS(t, map[string]string{".argocd-ls.yaml": sc.config, "project.yaml": fixtureProj, relApp: fixtureApp})
			projPath, appPath := filepath.Join(ws, "project.yaml"), jpath(ws, relApp)
			ef, ok := extras[sc.extra]
			wt.DoIf(ok, func() { writeFile(t, ws, ef[0], ef[1]) })
			client, bufText := startLSP(t, []string{ws}, false, lspClientOpts{CodeActionLiterals: boolPtr(true)}), fixtureApp+"# current unsaved buffer\n"
			client.open(appPath, bufText, 7, true)
			q := tdPos(appPath, posAt(bufText, "team", 0))
			op, refusal := findItem(mapSlice(client.RequestSettled("argocd/analysisStatus", q)["result"].(M)["operations"]), "operation", "rename"), client.RequestSettled("textDocument/rename", M{"textDocument": q["textDocument"], "position": q["position"], "newName": "platform"})["error"].(M)["data"].(M)
			need(t, op != nil && op["allowed"] == false && op["reasonCode"] == sc.want && refusal["reasonCode"] == sc.want && refusal["nextStep"] != "", "%s: %v %v", sc.name, op, refusal)
			if sc.name == "closed-file" {
				client.open(projPath, fixtureProj, 3, true)
				op = findItem(mapSlice(client.RequestSettled("argocd/analysisStatus", q)["result"].(M)["operations"]), "operation", "rename")
				unusedText := strings.Replace(fixtureProj, "name: team", "name: unused", 1)
				unusedPath := writeFile(t, ws, "unused.yaml", unusedText)
				client.open(unusedPath, unusedText, 1, true)
				refOp := findItem(mapSlice(client.RequestSettled("argocd/analysisStatus", tdPos(unusedPath, posAt(unusedText, "unused", 0)))["result"].(M)["operations"]), "operation", "references")
				need(t, op != nil && op["allowed"] == true && refOp != nil && refOp["allowed"] == true && intFromAny(refOp["resultCount"]) == 0, "recovery/zero-refs")
			}
		}
	})
	t.Run("compatibility-explanation-and-frozen-oracle", func(t *testing.T) {
		const appBase = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: app}\nspec:\n  project: default\n  source: {repoURL: https://example.org/repo}\n  destination: {server: https://kubernetes.default.svc, namespace: default}\n"
		conflict, selfRef, schemaConflict := strings.Replace(appBase, "  source: {repoURL: https://example.org/repo}", "  sources:\n  - {repoURL: https://example.org/repo, ref: bad.ref, tagPrefix: component/}", 1), strings.Replace(appBase, "  source: {repoURL: https://example.org/repo}", "  sources:\n  - repoURL: https://example.org/repo\n    ref: values\n    helm: {valueFiles: ['$values/values.yaml']}", 1), strings.Replace(appBase, "  source: {repoURL: https://example.org/repo}", "  source: {repoURL: https://example.org/repo, ksonnet: {environment: dev}}\n  syncPolicy: {automated: {enabled: true}}", 1)
		ws := setupWS(t, map[string]string{".argocd-ls.yaml": openCfg, "input.yaml": conflict})
		ec, rep, _ := checkSub(t, "", nil, "explain-compatibility", "--root", ws, "--file", filepath.Join(ws, "input.yaml"), "--target-version", "auto")
		res := mapSlice(rep["resources"])[0]
		need(t, ec == 0 && rep["label"] == compatLabel && len(mapSlice(res["schemaExclusions"])) > 0 && len(res["schemaCandidates"].([]any)) > 0 && len(res["candidates"].([]any)) == 0, "compat: %v", res)
		frozen := mustReadJSON[struct {
			Cases map[string]struct {
				Exit   int
				Report M
			}
		}](t, jpath(repoRoot, "tests/fixtures/compatibility-check-before.json"))
		for bName, bText := range map[string]string{"valid": appBase, "intersection": conflict, "self-ref": selfRef, "schema-conflict": schemaConflict} {
			for _, ver := range []string{"auto", "3.4.13", "3.5.0", "3.6.1"} {
				bWS := setupWS(t, map[string]string{".argocd-ls.yaml": openCfg, "input.yaml": bText})
				cExit, got, _ := checkCLI(t, "check", "--root", bWS, "--file", filepath.Join(bWS, "input.yaml"), "--target-version", ver, "--format", "json")
				delete(got, "elapsedMilliseconds")
				delete(got, "toolVersion")
				normStr, wantCase := strings.ReplaceAll(strings.ReplaceAll(toJSON(got), fileURI(bWS), "file://$ROOT"), strings.Trim(toJSON(bWS), `"`), "$ROOT"), frozen.Cases[bName+"/"+ver]
				need(t, cExit == wantCase.Exit, "oracle %s/%s exit=%d", bName, ver, cExit)
				eq(t, mustUnmarshal[M](t, []byte(normStr)), wantCase.Report, "oracle "+bName+"/"+ver)
			}
		}
		out, err := exec.Command(devtoolBin, "compat-metadata", "--check", "--root", repoRoot).CombinedOutput()
		need(t, err == nil, "compat-metadata --check: %v\n%s", err, string(out))
		mutDir := realTempDir(t)
		wt.Each([]string{"internal/assets/catalog.json", "compat/rule-evolution.json", "compat/local-rules-sources.json"}, func(rel string) { writeFile(t, mutDir, rel, mustRead(t, jpath(repoRoot, rel))) })
		mutCat := mustReadJSON[M](t, jpath(mutDir, "internal/assets/catalog.json"))
		mutCat["versions"].([]any)[0].(M)["upstreamCommit"] = strings.Repeat("0", 40)
		writeFile(t, mutDir, "internal/assets/catalog.json", toJSON(mutCat))
		mutOut, mutErr := exec.Command(devtoolBin, "compat-metadata", "--root", mutDir).CombinedOutput()
		need(t, mutErr != nil && bytes.Contains(mutOut, []byte("semantic model inventory pins changed")), "mutated pin: %v %s", mutErr, string(mutOut))
		lspWS := setupWS(t, map[string]string{".argocd-ls.yaml": openCfg, "app.yaml": appBase})
		lspApp, client := filepath.Join(lspWS, "app.yaml"), startLSP(t, []string{lspWS}, false, lspClientOpts{CodeActionLiterals: boolPtr(true)})
		client.open(lspApp, conflict, 7, true)
		acts := client.CodeActions(lspApp, pos(0, 0), pos(0, 0), "source.argocd.explainCompatibility")
		need(t, len(acts) == 1 && client.RequestSettled("workspace/executeCommand", acts[0]["command"])["result"].(M)["label"] == compatLabel, "explainCompatibility")
		client.edit(lspApp, 8, M{"text": appBase}, true)
		stale := client.Request("workspace/executeCommand", acts[0]["command"])
		need(t, stale["error"] != nil && stale["error"].(M)["data"].(M)["reasonCode"] == "STALE_INPUT", "stale compat")
	})
}
func TestReferenceCandidatesAndVersionPins(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", nil)
	t.Run("reference-candidates-and-showDocument", func(t *testing.T) {
		const unboundCfg, candKind, candCmd = "schemaVersion: 1\ntargetVersion: \"3.0.0\"\nreferencePolicy: closed\n", "source.openReferenceCandidate", "argocd.openReferenceCandidate"
		projDoc := func(ns, name string) string {
			return "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata: {annotations: {description: \"\U0001f600\"}, name: " + name + ", namespace: " + ns + "}\nspec:\n  sourceRepos: [\"*\"]\n  destinations: [{server: \"*\", namespace: \"*\"}]\n"
		}
		ws := setupWS(t, map[string]string{".argocd-ls.yaml": unboundCfg, "project-0.yaml": projDoc("one", "team"), "project-1.yaml": projDoc("two", "team"), "app.yaml": fixtureApp})
		p0, p1, appPath, shown := filepath.Join(ws, "project-0.yaml"), filepath.Join(ws, "project-1.yaml"), filepath.Join(ws, "app.yaml"), []M{}
		client := startLSP(t, []string{ws}, false, lspClientOpts{DocumentChanges: boolPtr(false), ShowDocument: boolPtr(true), CodeActionLiterals: boolPtr(true), ServerRequest: func(msg M) (any, error) {
			if msg["method"] == "window/showDocument" {
				shown = append(shown, msg["params"].(M))
				return M{"success": true}, nil
			}
			return nil, fmt.Errorf("unexpected %s", msg["method"])
		}})
		client.open(appPath, fixtureApp, 1, true)
		p := posAt(fixtureApp, "project: team", len("project: ")+1)
		acts := client.CodeActions(appPath, p, p, candKind)
		need(t, len(acts) == 2, "candidate actions=%d", len(acts))
		wt.Each(acts, func(a M) {
			need(t, a["command"].(M)["command"] == candCmd && a["edit"] == nil && client.Request("codeAction/resolve", a)["error"] == nil, "resolve")
		})
		need(t, len(shown) == 0, "resolve invoked showDocument")
		wt.Each(acts, func(a M) {
			need(t, client.Request("workspace/executeCommand", a["command"])["error"] == nil, "execute")
		})
		_ = client.RequestSettled("textDocument/documentSymbol", M{"textDocument": M{"uri": fileURI(appPath)}})
		eq(t, extractStrings(shown, "uri", true), sortedCopy([]string{fileURI(p0), fileURI(p1)}), "showDocument URIs")
		client.edit(appPath, 2, M{"text": fixtureApp + "# edited\n"}, true)
		stale := client.Request("workspace/executeCommand", acts[0]["command"])
		need(t, stale["error"] != nil && stale["error"].(M)["data"].(M)["reasonCode"] == "STALE_INPUT", "stale candidate")
		cNoShow := startLSP(t, []string{ws}, false, lspClientOpts{DocumentChanges: boolPtr(false), ShowDocument: boolPtr(false), CodeActionLiterals: boolPtr(true)})
		cNoShow.open(appPath, fixtureApp, 1, true)
		noShowActs := cNoShow.CodeActions(appPath, p, p, candKind)
		resObj := cNoShow.Request("workspace/executeCommand", noShowActs[0]["command"])["result"].(M)
		need(t, len(noShowActs) > 0 && resObj["location"] != nil && strings.Contains(fmt.Sprint(resObj["message"]), "Candidate binding is unproven"), "fallback: %v", resObj)
	})
	t.Run("configuration-version-pins-v1-and-v2", func(t *testing.T) {
		ws := setupWS(t, map[string]string{"app.yaml": fixtureApp, ".argocd-ls.yaml": fixtureConfig})
		appPath, cfgPath, client := filepath.Join(ws, "app.yaml"), filepath.Join(ws, ".argocd-ls.yaml"), startLSP(t, []string{ws}, false, lspClientOpts{})
		client.open(appPath, fixtureApp, 1, true)
		v2Text := "schemaVersion: 2\ntargetVersion: \"3.5.6\" # retain target comment\nrenderProfiles:\n  dev:\n    chart: charts/demo\n    values: [env/common.yaml, env/dev.yaml, env/common.yaml] # exact order\n    releaseName: sample\n    apiVersions: [example.org/v1/Widget]\n"
		client.Notify("workspace/didChangeConfiguration", M{"settings": M{"targetVersion": "3.0.0"}})
		client.open(cfgPath, v2Text, 7, true)
		var pinAction M
		for dl := time.Now().Add(8 * time.Second); time.Now().Before(dl) && pinAction == nil; time.Sleep(30 * time.Millisecond) {
			pinAction = findFix(client.CodeActions(cfgPath, pos(1, 0), pos(2, 0)), "FIX_PIN_VERSION", "")
		}
		need(t, pinAction != nil, "missing FIX_PIN_VERSION")
		forged := deepCloneMap(pinAction)
		forged["data"].(M)["newText"] = "targetVersion: \"99.0.0\"\n"
		r, dc := client.Request("codeAction/resolve", forged), client.ResolveDocChange(pinAction)
		need(t, r["error"] != nil && intFromAny(r["error"].(M)["code"]) == -32801 && intFromAny(dc["textDocument"].(M)["version"]) == 7, "forged/pin")
		eq(t, applyTextEdits(v2Text, mapSlice(dc["edits"])), strings.Replace(v2Text, "\"3.5.6\"", "\"3.0.0\"", 1), "v2 pin edit")
		client.Notify("textDocument/didClose", M{"textDocument": M{"uri": fileURI(cfgPath)}})
		r = client.Request("codeAction/resolve", pinAction)
		need(t, r["error"] != nil && intFromAny(r["error"].(M)["code"]) == -32801, "closed config pin")
	})
}
