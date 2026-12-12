package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
)

type auditHookContext struct {
	context.Context
	once sync.Once
	hook func()
}

func (h *auditHookContext) Err() error {
	if h.hook != nil {
		h.once.Do(h.hook)
	}
	return h.Context.Err()
}

// TestAudit1MultiChangeRefuseRevisionMonotonicity reproduces Defect 1:
// a multi-change didChange that hits budget refusal on a later ContentChange
// used to advance s.buffers[uri].revision ahead of Documents.serial, causing
// revision regression after didClose + didOpen and ErrStaleTicket in index.Begin.
func TestAudit1MultiChangeRefuseRevisionMonotonicity(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	srv := NewServer(bytes.NewReader(nil), &out, &errOut, Options{})
	defer srv.Close()
	srv.initialized = true
	srv.roots = []string{realRoot}

	filePath := filepath.Join(realRoot, "app.yaml")
	uri := workspace.FileURI(filePath)
	validText := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: web\n"
	openP, _ := json.Marshal(map[string]any{
		"textDocument": map[string]any{"uri": uri, "version": 1, "text": validText},
	})
	srv.handleDidOpen(message{Method: "textDocument/didOpen", Params: openP})
	rev1 := srv.buffers[uri].revision

	oversize := strings.Repeat("a", workspace.MaxFileText+10)
	multiChangeP, _ := json.Marshal(map[string]any{
		"textDocument": map[string]any{"uri": uri, "version": 2},
		"contentChanges": []map[string]any{
			{"text": validText + "# edit 1\n"},
			{"text": validText + "# edit 2\n"},
			{"text": validText + "# edit 3\n"},
			{"text": oversize},
		},
	})
	srv.handleDidChange(message{Method: "textDocument/didChange", Params: multiChangeP})
	rev2 := srv.buffers[uri].revision
	if rev2 <= rev1 {
		t.Fatalf("expected refused revision > rev1: rev1=%d rev2=%d", rev1, rev2)
	}

	// Simulate facts index having observed rev2 before didClose + didOpen.
	canon := canonURI(filePath)
	if _, err := srv.ws.facts.Begin(canon, indexScope(realRoot, "root"), rev2); err != nil {
		t.Fatalf("seed facts.Begin at rev2=%d: %v", rev2, err)
	}

	closeP, _ := json.Marshal(map[string]any{
		"textDocument": map[string]any{"uri": uri},
	})
	srv.handleDidClose(message{Method: "textDocument/didClose", Params: closeP})

	reopenP, _ := json.Marshal(map[string]any{
		"textDocument": map[string]any{"uri": uri, "version": 1, "text": validText},
	})
	srv.handleDidOpen(message{Method: "textDocument/didOpen", Params: reopenP})
	rev3 := srv.buffers[uri].revision
	if rev3 <= rev2 {
		t.Fatalf("Defect 1 regression: revision regressed after multi-change refuse -> close -> reopen: rev1=%d rev2=%d rev3=%d", rev1, rev2, rev3)
	}
	if _, err := srv.ws.facts.Begin(canon, indexScope(realRoot, "root"), rev3); err != nil {
		t.Fatalf("Defect 1 regression: index.Begin at reopened rev3=%d failed (prior rev2=%d): %v", rev3, rev2, err)
	}
}

// TestAudit2Phase3OverflowAndStaleCopy reproduces Defect 2:
// (a) Phase 3 diagnostic budget overflow failed to increment root.projectGeneration
//     and set root.finalDomain = true when clearing an AppProject summary.
// (b) Phase 3 copied *file before acquiring the write lock, clobbering concurrent
//     non-event updates (workRead / seen) on cur.
func TestAudit2Phase3OverflowAndStaleCopy(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	cfgText := "schemaVersion: 2\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
	projText := "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: team\n  namespace: argocd\nspec:\n  sourceRepos:\n    - '*'\n"
	appText := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: web\n  namespace: argocd\nspec:\n  project: team\n  source:\n    repoURL: https://example.com/repo.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n"
	if err := os.WriteFile(filepath.Join(realRoot, ".argocd-ls.yaml"), []byte(cfgText), 0644); err != nil {
		t.Fatal(err)
	}
	projPath := filepath.Join(realRoot, "proj.yaml")
	appPath := filepath.Join(realRoot, "app.yaml")
	if err := os.WriteFile(projPath, []byte(projText), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(appPath, []byte(appText), 0644); err != nil {
		t.Fatal(err)
	}

	ws := newWorkspaceIndex()
	defer ws.close()
	events := workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
	for i := 0; i < 10; i++ {
		res := ws.advance(ctx, 1, []string{realRoot}, map[string]buffer{}, "", events)
		events = workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
		if !res.more {
			break
		}
	}

	projURI := canonURI(projPath)
	appURI := canonURI(appPath)

	// Subtest 2a: Phase 3 budget overflow must bump projectGeneration and set finalDomain=true.
	t.Run("OverflowUpdatesProjectGenAndFinalDomain", func(t *testing.T) {
		var r *indexedRoot
		var scope string
		var genBefore uint64
		var proof *readProof
		ws.withLock(func() {
			r = ws.roots[realRoot]
			f := ws.files[projURI]
			if r == nil || f == nil || !hasProject(f.summary) {
				t.Fatalf("expected indexed AppProject file, got root=%v file=%v", r, f)
			}
			scope = f.target.Scope
			r.finalDomain = false
			genBefore = r.projectGeneration[scope]
			proof = &readProof{
				engine:            ws,
				root:              realRoot,
				catalog:           r.catalog,
				scopeName:         scope,
				allProjects:       true,
				projectGeneration: genBefore,
				reconcileEvent:    r.reconcileEvent,
				files:             map[string]bool{},
				knownFiles:        map[string]bool{},
				buffers:           map[string]buffer{},
			}
			// Force Phase 3 summaryBytes budget overflow on projURI.
			ws.summaryBytes = indexSummaryBytes + f.bytes + 1
		})
		if !ws.proofValid(proof) {
			t.Fatalf("expected allProjects readProof to be valid before overflow")
		}

		var res completed
		ws.process(ctx, projURI, false, scope, func() {}, newAnalyzer(ws.schemas), &res)

		var genAfter uint64
		var finalDomainAfter bool
		var errAfter error
		ws.withRLock(func() {
			genAfter = r.projectGeneration[scope]
			finalDomainAfter = r.finalDomain
			errAfter = ws.files[projURI].err
		})
		if errAfter == nil {
			t.Fatalf("expected Phase 3 overflow to mark file err != nil")
		}
		if genAfter <= genBefore {
			t.Fatalf("Defect 2a regression: Phase 3 overflow did not increment projectGeneration[%q]: before=%d after=%d", scope, genBefore, genAfter)
		}
		if ws.proofValid(proof) {
			t.Fatalf("Defect 2a regression: concurrent readProof{allProjects:true} still validated after Phase 3 overflow cleared AppProject")
		}
		if !finalDomainAfter {
			t.Fatalf("Defect 2a regression: Phase 3 overflow did not set root.finalDomain=true")
		}
	})

	// Subtest 2b: Phase 3 must merge onto latest cur under lock instead of clobbering workRead/seen.
	t.Run("PreservesConcurrentCurFields", func(t *testing.T) {
		var r *indexedRoot
		var scope string
		ws.withLock(func() {
			r = ws.roots[realRoot]
			f := ws.files[appURI]
			if f == nil {
				t.Fatalf("expected indexed app file")
			}
			// Restore summaryBytes below budget so Phase 3 takes the normal commit path.
			ws.summaryBytes = f.bytes
			scope = f.target.Scope
			r.membership.Start()
		})

		hCtx := &auditHookContext{
			Context: ctx,
			hook: func() {
				ws.withLock(func() {
					ws.enqueue(appURI, true, shared.Current)
				})
			},
		}
		var res completed
		ws.process(hCtx, appURI, false, scope, func() {}, newAnalyzer(ws.schemas), &res)

		ws.withRLock(func() {
			cur := ws.files[appURI]
			if !cur.workRead {
				t.Fatalf("Defect 2b regression: Phase 3 stale copy overwrote cur.workRead=true back to false")
			}
			if !r.membership.Seen(cur.seen) {
				t.Fatalf("Defect 2b regression: Phase 3 stale copy overwrote cur.seen back to an older generation")
			}
		})
	})
}

var _ = source.Revision(0)

// TestAudit5HeaderLineBetween4097And8192Bytes reproduces Defect 5:
// default 4096-byte bufio.Reader + ReadSlice('\n') failed prematurely with
// bufio.ErrBufferFull for legal 4097..8192-byte single LSP header lines.
func TestAudit5HeaderLineBetween4097And8192Bytes(t *testing.T) {
	body := `{"jsonrpc":"2.0","method":"initialized","params":{}}`
	cl := "Content-Length: " + strconvItoa(len(body)) + "\r\n"

	// 5000-byte single header line (strictly > 4096 and total headers <= 8192).
	padHeader := "X-Pad: " + strings.Repeat("a", 5000) + "\r\n"
	wire := cl + padHeader + "\r\n" + body
	msg, err := readMessage(bufio.NewReader(strings.NewReader(wire)))
	if err != nil {
		t.Fatalf("Defect 5 regression: 5009-byte header line failed on default bufio.Reader: %v", err)
	}
	if msg.Method != "initialized" {
		t.Fatalf("unexpected method %q", msg.Method)
	}

	// Exact 8192-byte total header budget must succeed.
	exactPadLen := 8192 - len(cl) - len("X-Pad: \r\n") - len("\r\n")
	exactWire := cl + "X-Pad: " + strings.Repeat("b", exactPadLen) + "\r\n\r\n" + body
	if _, err := readMessage(bufio.NewReader(strings.NewReader(exactWire))); err != nil {
		t.Fatalf("Defect 5 regression: exact 8192-byte header budget failed: %v", err)
	}

	// 8193-byte total header must fail with "LSP headers too large", not bufio.ErrBufferFull.
	overWire := cl + "X-Pad: " + strings.Repeat("c", exactPadLen+1) + "\r\n\r\n" + body
	_, err = readMessage(bufio.NewReader(strings.NewReader(overWire)))
	if err == nil || !strings.Contains(err.Error(), "LSP headers too large") {
		t.Fatalf("expected 'LSP headers too large' for 8193-byte headers, got %v", err)
	}
}

func strconvItoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

type blockingRevalidateCtx struct {
	context.Context
	enteredOnce sync.Once
	entered     chan struct{}
	release     chan struct{}
}

func (c *blockingRevalidateCtx) Err() error {
	var pcs [8]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		if strings.Contains(fr.Function, ".Revalidate") || strings.Contains(fr.Function, ".ResolveRenderRequest") {
			c.enteredOnce.Do(func() { close(c.entered) })
			<-c.release
			break
		}
		if !more {
			break
		}
	}
	return c.Context.Err()
}

// TestAudit7RenderRevalidateDoesNotBlockEventLoop reproduces Defect 7:
// handleRenderResponse previously called proof.request.Revalidate(r.ctx)
// synchronously on the single-threaded LSP event loop, blocking all LSP traffic.
func TestAudit7RenderRevalidateDoesNotBlockEventLoop(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	chartDir := filepath.Join(realRoot, "charts", "demo")
	tplDir := filepath.Join(chartDir, "templates")
	if err := os.MkdirAll(tplDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("apiVersion: v2\nname: demo\nversion: 0.1.0\n"), 0644); err != nil {
		t.Fatal(err)
	}
	valsFile := filepath.Join(chartDir, "values.yaml")
	if err := os.WriteFile(valsFile, []byte("project: team\n"), 0644); err != nil {
		t.Fatal(err)
	}
	tplFile := filepath.Join(tplDir, "app.yaml")
	tplText := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Release.Name }}\n"
	if err := os.WriteFile(tplFile, []byte(tplText), 0644); err != nil {
		t.Fatal(err)
	}
	tplURI := workspace.FileURI(tplFile)

	t.Run("HandleRenderResponseNonBlocking", func(t *testing.T) {
		var out, errOut bytes.Buffer
		srv := NewServer(bytes.NewReader(nil), &out, &errOut, Options{})
		defer srv.Close()
		srv.initialized = true
		srv.roots = []string{realRoot}
		srv.diskGen[realRoot] = 1

		snap, err := srv.acceptBuffer(tplURI, tplText, 0)
		if err != nil {
			t.Fatal(err)
		}
		srv.buffers[tplURI] = buffer{uri: tplURI, path: tplFile, snapshot: snap, version: 1, revision: snap.Revision()}
		req, err := resolveRender(ctx, tplURI, "", srv.buffers, srv.roots, srv.override)
		if err != nil {
			t.Fatalf("resolveRender: %v", err)
		}
		rEvents := srv.ws.renderEvents(srv.roots)
		rProof := &renderProof{
			argument:       renderArgument{URI: tplURI, Version: 1, Revision: uint64(snap.Revision()), RootEvent: rEvents[realRoot], Fingerprint: req.Fingerprint},
			request:        req,
			override:       srv.override,
			opened:         map[string]uint64{tplURI: uint64(snap.Revision())},
			diskGeneration: srv.diskGen[realRoot],
		}

		bCtx := &blockingRevalidateCtx{
			Context: context.Background(),
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		id := json.RawMessage(`1`)
		srv.requests[string(id)] = pendingQuery{ctx: bCtx, stop: func() {}}
		srv.renderBusy = true

		returned := make(chan struct{})
		go func() {
			srv.handleRenderResponse(renderResponse{
				ctx:    bCtx,
				id:     id,
				result: RenderResult{Output: tplFile, Message: "rendered ok"},
				proof:  rProof,
			})
			close(returned)
		}()

		select {
		case <-returned:
			// Main event loop returned without blocking on Revalidate!
		case <-time.After(300 * time.Millisecond):
			close(bCtx.release)
			<-returned
			t.Fatalf("Defect 7 regression: handleRenderResponse blocked main LSP event loop while Revalidate was in flight")
		}

		// Wait for off-loop revalidation to enter, then release it and verify completion.
		select {
		case <-bCtx.entered:
		case <-time.After(2 * time.Second):
			close(bCtx.release)
			t.Fatalf("expected off-loop Revalidate to execute")
		}
		close(bCtx.release)
		select {
		case next := <-srv.rendered:
			srv.handleRenderResponse(next)
		case <-time.After(2 * time.Second):
			t.Fatalf("expected off-loop revalidated renderResponse on srv.rendered")
		}
		if srv.renderBusy {
			t.Fatalf("expected renderBusy=false after completion")
		}
		if !strings.Contains(out.String(), `"rendered ok"`) {
			t.Fatalf("expected render reply in server output, got %q", out.String())
		}
	})

	t.Run("StalenessPreservedOffLoop", func(t *testing.T) {
		// 1) Silent disk mutation to closed values.yaml during renderer must still reject.
		var out, errOut bytes.Buffer
		srv := NewServer(bytes.NewReader(nil), &out, &errOut, Options{
			Renderer: func(ctx context.Context, req workspace.RenderRequest) (RenderResult, error) {
				if err := os.WriteFile(valsFile, []byte("project: mutated-silently\n"), 0644); err != nil {
					return RenderResult{}, err
				}
				return RenderResult{Output: tplFile, Message: "should-not-deliver"}, nil
			},
		})
		defer srv.Close()
		srv.initialized = true
		srv.roots = []string{realRoot}
		srv.diskGen[realRoot] = 1
		snap, err := srv.acceptBuffer(tplURI, tplText, 0)
		if err != nil {
			t.Fatal(err)
		}
		srv.buffers[tplURI] = buffer{uri: tplURI, path: tplFile, snapshot: snap, version: 1, revision: snap.Revision()}
		req, err := resolveRender(ctx, tplURI, "", srv.buffers, srv.roots, srv.override)
		if err != nil {
			t.Fatal(err)
		}
		arg := renderArgument{
			URI:         tplURI,
			Version:     1,
			Revision:    uint64(snap.Revision()),
			RootEvent:   srv.ws.renderEvents(srv.roots)[realRoot],
			Fingerprint: req.Fingerprint,
		}
		cmdParams, _ := json.Marshal(map[string]any{"command": renderCmd, "arguments": []any{arg}})
		if rpcE := srv.handleRenderCommand(message{ID: json.RawMessage(`2`), Method: "workspace/executeCommand", Params: cmdParams}); rpcE != nil {
			t.Fatalf("handleRenderCommand: %v", rpcE)
		}
		resp := <-srv.rendered
		srv.handleRenderResponse(resp)
		if srv.renderBusy {
			resp2 := <-srv.rendered
			srv.handleRenderResponse(resp2)
		}
		if !strings.Contains(out.String(), "-32803") || strings.Contains(out.String(), "should-not-deliver") {
			t.Fatalf("expected silent disk mutation rejection (-32803), got %q", out.String())
		}

		// 2) Newly opened and modified values.yaml during renderer must trigger off-loop revalidation and reject.
		if err := os.WriteFile(valsFile, []byte("project: team\n"), 0644); err != nil {
			t.Fatal(err)
		}
		rendererEntered := make(chan struct{})
		releaseRenderer := make(chan struct{})
		var out2, errOut2 bytes.Buffer
		srv2 := NewServer(bytes.NewReader(nil), &out2, &errOut2, Options{
			Renderer: func(ctx context.Context, req workspace.RenderRequest) (RenderResult, error) {
				close(rendererEntered)
				<-releaseRenderer
				return RenderResult{Output: tplFile, Message: "should-not-deliver-2"}, nil
			},
		})
		defer srv2.Close()
		srv2.initialized = true
		srv2.roots = []string{realRoot}
		srv2.diskGen[realRoot] = 1
		snap2, err := srv2.acceptBuffer(tplURI, tplText, 0)
		if err != nil {
			t.Fatal(err)
		}
		srv2.buffers[tplURI] = buffer{uri: tplURI, path: tplFile, snapshot: snap2, version: 1, revision: snap2.Revision()}
		req2, err := resolveRender(ctx, tplURI, "", srv2.buffers, srv2.roots, srv2.override)
		if err != nil {
			t.Fatal(err)
		}
		arg2 := renderArgument{
			URI:         tplURI,
			Version:     1,
			Revision:    uint64(snap2.Revision()),
			RootEvent:   srv2.ws.renderEvents(srv2.roots)[realRoot],
			Fingerprint: req2.Fingerprint,
		}
		cmdParams2, _ := json.Marshal(map[string]any{"command": renderCmd, "arguments": []any{arg2}})
		if rpcE := srv2.handleRenderCommand(message{ID: json.RawMessage(`3`), Method: "workspace/executeCommand", Params: cmdParams2}); rpcE != nil {
			t.Fatalf("handleRenderCommand 2: %v", rpcE)
		}
		<-rendererEntered
		// Open values.yaml with unsaved modified content while renderer is in flight.
		valsURI := workspace.FileURI(valsFile)
		openValsP, _ := json.Marshal(map[string]any{
			"textDocument": map[string]any{"uri": valsURI, "version": 1, "text": "project: unsaved-edit\n"},
		})
		srv2.handleDidOpen(message{Method: "textDocument/didOpen", Params: openValsP})
		close(releaseRenderer)
		respA := <-srv2.rendered
		srv2.handleRenderResponse(respA)
		if srv2.renderBusy {
			respB := <-srv2.rendered
			srv2.handleRenderResponse(respB)
		}
		if !strings.Contains(out2.String(), "-32803") || strings.Contains(out2.String(), "should-not-deliver-2") {
			t.Fatalf("expected newly-opened unsaved values.yaml rejection (-32803), got %q", out2.String())
		}
	})
}

func TestAuditBonusNoGhostDiagnosticAfterRootRemoval(t *testing.T) {
	rootDir := t.TempDir()
	p := filepath.Join(rootDir, "app.yaml")
	if err := os.WriteFile(p, []byte("apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: demo\n  namespace: argocd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	uri := workspace.FileURI(p)
	var out, errOut bytes.Buffer
	s := NewServer(bytes.NewReader(nil), &out, &errOut, Options{})
	defer s.Close()

	s.handleMessage(incoming{message: makeRPCMessage(t, 1, "initialize", map[string]any{"rootUri": workspace.FileURI(rootDir)})})
	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "initialized", map[string]any{})})
	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": uri, "version": 1, "text": "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: demo\n  namespace: argocd\n"},
	})})

	// Remove the workspace root while the buffer remains open, then deliver workspace clear publication.
	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "workspace/didChangeWorkspaceFolders", map[string]any{
		"event": map[string]any{"removed": []map[string]any{{"uri": workspace.FileURI(rootDir)}}},
	})})
	s.handleAnalysisResult(completed{
		epoch: s.epoch,
		publications: []publication{
			{phase: "workspace", uri: uri, diagnostics: []analysis.Diagnostic{}},
		},
	})
	if _, exists := s.published[uri]; exists {
		t.Fatalf("ghost diagnostic retained in s.published for unowned open buffer %s after root removal", uri)
	}
}

// TestRound2Defect1Phase3OverflowPreservedAndTerminates reproduces Round 2 Defect 1:
// (a) Phase 3 budget overflow cleared cp.schema = nil, so the follow-up read=false
//     domain pass triggered by enqueueReadyDomainLocked() wiped the overflow error
//     diagnostic back to [] via s.domain() returning file.schema.
// (b) Unconditional root.finalDomain = true on Phase 3 overflow caused advance() to
//     livelock when summaryBytes remained above indexSummaryBytes.
func TestRound2Defect1Phase3OverflowPreservedAndTerminates(t *testing.T) {
	ctx := context.Background()

	t.Run("OverflowDiagnosticPreservedThroughAdvance", func(t *testing.T) {
		root := t.TempDir()
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			t.Fatal(err)
		}
		cfgText := "schemaVersion: 2\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
		projPath := filepath.Join(realRoot, "proj.yaml")
		appPath := filepath.Join(realRoot, "app.yaml")
		if err := os.WriteFile(filepath.Join(realRoot, ".argocd-ls.yaml"), []byte(cfgText), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(projPath, []byte(buildProjHeavyYAML()), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(appPath, []byte(traceAppRefP1YAML), 0644); err != nil {
			t.Fatal(err)
		}

		ws := newWorkspaceIndex()
		defer ws.close()

		projURI := canonURI(projPath)
		projSpelling := workspace.FileURI(projPath)
		events := workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
		var lastPub *publication
		converged := false
		for i := 0; i < 20; i++ {
			res := ws.advance(ctx, 1, []string{realRoot}, map[string]buffer{}, "", events)
			events = workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
			for _, p := range res.publications {
				if p.uri == projSpelling {
					cp := p
					lastPub = &cp
				}
			}
			if !res.more {
				converged = true
				break
			}
		}
		if !converged {
			t.Fatalf("Round 2 Defect 1 regression: ws.advance() livelocked after Phase 3 overflow")
		}
		if lastPub == nil || len(lastPub.diagnostics) == 0 {
			t.Fatalf("Round 2 Defect 1 regression: final published diagnostics for overflowed file were wiped to empty: %+v", lastPub)
		}
		if !strings.Contains(lastPub.diagnostics[0].Message, "workspace diagnostics exceed retained budget") {
			t.Fatalf("expected retained-budget overflow diagnostic, got %+v", lastPub.diagnostics)
		}
		ws.withRLock(func() {
			f := ws.files[projURI]
			if f == nil || f.err == nil || !f.incomplete {
				t.Fatalf("expected overflowed file error/incomplete state, got %+v", f)
			}
			if len(f.schema) == 0 || len(f.diagnostics) == 0 {
				t.Fatalf("Round 2 Defect 1 regression: retained schema/diagnostics wiped: schema=%d diagnostics=%d", len(f.schema), len(f.diagnostics))
			}
		})
	})

	t.Run("PersistentSummaryBudgetOverflowDoesNotLivelockAdvance", func(t *testing.T) {
		root := t.TempDir()
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			t.Fatal(err)
		}
		cfgText := "schemaVersion: 2\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
		projPath := filepath.Join(realRoot, "proj.yaml")
		appPath := filepath.Join(realRoot, "app.yaml")
		if err := os.WriteFile(filepath.Join(realRoot, ".argocd-ls.yaml"), []byte(cfgText), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(projPath, []byte(traceProjYAML), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(appPath, []byte(traceAppRefP1YAML), 0644); err != nil {
			t.Fatal(err)
		}

		ws := newWorkspaceIndex()
		defer ws.close()

		events := workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
		for i := 0; i < 10; i++ {
			res := ws.advance(ctx, 1, []string{realRoot}, map[string]buffer{}, "", events)
			events = workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
			if !res.more {
				break
			}
		}

		projURI := canonURI(projPath)
		projSpelling := workspace.FileURI(projPath)
		ws.withLock(func() {
			// Force persistent retained-budget overflow across both files.
			ws.summaryBytes = indexSummaryBytes + 1024*1024
			ws.enqueue(projURI, false, shared.Related)
		})

		var lastPub *publication
		converged := false
		for i := 0; i < 20; i++ {
			res := ws.advance(ctx, 1, []string{realRoot}, map[string]buffer{}, "", workspaceEvents{
				files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{},
			})
			for _, p := range res.publications {
				if p.uri == projSpelling {
					cp := p
					lastPub = &cp
				}
			}
			if !res.more {
				converged = true
				break
			}
		}
		if !converged {
			t.Fatalf("Round 2 Defect 1 regression: ws.advance() livelocked under persistent summaryBytes overflow")
		}
		if lastPub == nil || len(lastPub.diagnostics) == 0 {
			t.Fatalf("Round 2 Defect 1 regression: overflow diagnostic lost under persistent budget pressure: %+v", lastPub)
		}
		ws.withRLock(func() {
			if ws.roots[realRoot].finalDomain {
				t.Fatalf("expected root.finalDomain == false after convergence")
			}
			f := ws.files[projURI]
			if f == nil || len(f.schema) == 0 || len(f.diagnostics) == 0 {
				t.Fatalf("expected retained overflow schema/diagnostics on %s, got %+v", projURI, f)
			}
		})
	})
}

// TestRound2Defect3UnrelatedIndexWavesDoNotKillValidRender reproduces Round 2 Defect 3:
// handleAnalysisResult incremented s.editGeneration on every workspace wave with !res.unchIn,
// even when indexed files were completely unrelated to the render chart. Multiple background
// waves during render execution exhausted the revalidations >= 2 cap and falsely rejected
// a valid render.
func TestRound2Defect3UnrelatedIndexWavesDoNotKillValidRender(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	chartDir := filepath.Join(realRoot, "charts", "demo")
	tplDir := filepath.Join(chartDir, "templates")
	if err := os.MkdirAll(tplDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("apiVersion: v2\nname: demo\nversion: 0.1.0\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chartDir, "values.yaml"), []byte("project: team\n"), 0644); err != nil {
		t.Fatal(err)
	}
	tplFile := filepath.Join(tplDir, "app.yaml")
	tplText := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Release.Name }}\n"
	if err := os.WriteFile(tplFile, []byte(tplText), 0644); err != nil {
		t.Fatal(err)
	}
	tplURI := workspace.FileURI(tplFile)

	rendererEntered := make(chan struct{})
	releaseRenderer := make(chan struct{})
	var out, errOut bytes.Buffer
	srv := NewServer(bytes.NewReader(nil), &out, &errOut, Options{
		Renderer: func(ctx context.Context, req workspace.RenderRequest) (RenderResult, error) {
			close(rendererEntered)
			<-releaseRenderer
			return RenderResult{Output: tplFile, Message: "valid-render-ok"}, nil
		},
	})
	defer srv.Close()
	srv.initialized = true
	srv.roots = []string{realRoot}
	srv.diskGen[realRoot] = 1

	snap, err := srv.acceptBuffer(tplURI, tplText, 0)
	if err != nil {
		t.Fatal(err)
	}
	srv.buffers[tplURI] = buffer{uri: tplURI, path: tplFile, snapshot: snap, version: 1, revision: snap.Revision()}
	req, err := resolveRender(ctx, tplURI, "", srv.buffers, srv.roots, srv.override)
	if err != nil {
		t.Fatal(err)
	}
	arg := renderArgument{
		URI:         tplURI,
		Version:     1,
		Revision:    uint64(snap.Revision()),
		RootEvent:   srv.ws.renderEvents(srv.roots)[realRoot],
		Fingerprint: req.Fingerprint,
	}
	cmdParams, _ := json.Marshal(map[string]any{"command": renderCmd, "arguments": []any{arg}})
	if rpcE := srv.handleRenderCommand(message{ID: json.RawMessage(`99`), Method: "workspace/executeCommand", Params: cmdParams}); rpcE != nil {
		t.Fatalf("handleRenderCommand: %v", rpcE)
	}
	<-rendererEntered

	// Wave 1 of unrelated workspace indexing completes while renderer is running.
	srv.handleAnalysisResult(completed{epoch: srv.epoch, unchIn: false})
	close(releaseRenderer)

	// Each time a render response arrives, deliver it and then simulate another unrelated
	// workspace indexing wave completing while any off-loop revalidation is in flight.
	waves := 1
	revalidationRounds := 0
	for srv.renderBusy {
		select {
		case resp := <-srv.rendered:
			if resp.revalidations > revalidationRounds {
				revalidationRounds = resp.revalidations
			}
			srv.handleRenderResponse(resp)
			if srv.renderBusy && waves < 4 {
				waves++
				srv.handleAnalysisResult(completed{epoch: srv.epoch, unchIn: false})
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for render response")
		}
	}

	if strings.Contains(out.String(), "-32803") || !strings.Contains(out.String(), `"valid-render-ok"`) {
		t.Fatalf("Round 2 Defect 3 regression: unrelated workspace indexing waves killed valid render: %q", out.String())
	}
	if revalidationRounds != 0 {
		t.Fatalf("Round 2 Defect 3 regression: unrelated workspace indexing waves triggered %d unnecessary render revalidations", revalidationRounds)
	}
}
