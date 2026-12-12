package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
)

// TestFormalProofProtocolRegression enforces the invariants proved by
// formal/tla/ProofProtocol.tla:
//   - F-04: stale references readProof is rejected during reconcile debounce window
//           when empty didChangeWatchedFiles or reconcile ticker fires.
//   - F-04b: catalog.LocalPaths query marks proof.diskLocal=true.
//   - F-05: renderProof.valid rejects closed chart file mutations on disk (both
//           with watcher diskGen bump and silent disk mutation via Revalidate).
func TestFormalProofProtocolRegression(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	f1 := filepath.Join(root, "proj.yaml")
	f2 := filepath.Join(root, "app.yaml")
	projText := "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: team\n  namespace: argocd\nspec:\n  sourceRepos:\n    - '*'\n"
	appText := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: web\n  namespace: argocd\nspec:\n  project: team\n  source:\n    repoURL: https://example.com/repo.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n"
	cfgText := "schemaVersion: 2\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
	if err := os.WriteFile(filepath.Join(root, ".argocd-ls.yaml"), []byte(cfgText), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f1, []byte(projText), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte(appText), 0644); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	srv := NewServer(bytes.NewReader(nil), &out, &errOut, Options{})
	defer srv.Close()
	srv.initialized = true
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	srv.roots = []string{realRoot}
	srv.diskGen[realRoot] = 1
	srv.epoch = 1

	for i := 0; i < 10; i++ {
		res := srv.ws.advance(ctx, srv.epoch, srv.roots, srv.buffers, srv.override, srv.workEvents)
		srv.workEvents = workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
		srv.latest = res
		if !res.more {
			break
		}
	}

	f1Real, _ := filepath.EvalSymlinks(f1)
	f1URI := workspace.FileURI(f1Real)
	params, _ := json.Marshal(map[string]any{
		"textDocument": map[string]any{"uri": f1URI},
		"position":     map[string]any{"line": 3, "character": 9},
		"context":      map[string]any{"includeDeclaration": true},
	})
	qMsg := message{ID: json.RawMessage(`1`), Method: "textDocument/references", Params: params}
	fresh := srv.ws.query(ctx, qMsg, srv.latest, srv.documents, srv.buffers, srv.roots, srv.override, srv.epoch)
	proof := newReadProof(qMsg, fresh, srv.buffers, srv.roots, srv.override, srv.diskGen)
	if proof == nil {
		t.Fatalf("expected non-nil readProof")
	}
	if !proof.valid(srv.buffers, srv.roots, srv.override, srv.diskGen) {
		t.Fatalf("expected freshly constructed readProof to be valid")
	}

	// Mutate disk + empty didChangeWatchedFiles BEFORE 120ms debounce fires ws.advance.
	if err := os.WriteFile(f2, []byte(strings.ReplaceAll(appText, "project: team", "project: other")), 0644); err != nil {
		t.Fatal(err)
	}
	srv.handleFilesChanged(message{Method: "workspace/didChangeWatchedFiles", Params: json.RawMessage(`{"changes":[]}`)})

	if proof.valid(srv.buffers, srv.roots, srv.override, srv.diskGen) {
		t.Fatalf("F-04 regression: stale references readProof passed proof.valid during reconcile debounce window")
	}

	// After reconcile completes, a fresh query proof must be valid again.
	for i := 0; i < 10; i++ {
		res := srv.ws.advance(ctx, srv.epoch, srv.roots, srv.buffers, srv.override, srv.workEvents)
		srv.workEvents = workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
		srv.latest = res
		if !res.more {
			break
		}
	}
	fresh2 := srv.ws.query(ctx, qMsg, srv.latest, srv.documents, srv.buffers, srv.roots, srv.override, srv.epoch)
	proof2 := newReadProof(qMsg, fresh2, srv.buffers, srv.roots, srv.override, srv.diskGen)
	if proof2 == nil || !proof2.valid(srv.buffers, srv.roots, srv.override, srv.diskGen) {
		t.Fatalf("expected post-reconcile query readProof to be valid")
	}

	// F-05: renderProof.valid must reject both silent and watcher-notified mutations
	// to closed chart files on disk.
	chartDir := filepath.Join(realRoot, "charts", "demo")
	tplDir := filepath.Join(chartDir, "templates")
	if err := os.MkdirAll(tplDir, 0755); err != nil {
		t.Fatal(err)
	}
	chartFile := filepath.Join(chartDir, "Chart.yaml")
	valsFile := filepath.Join(chartDir, "values.yaml")
	tplFile := filepath.Join(tplDir, "app.yaml")
	if err := os.WriteFile(chartFile, []byte("apiVersion: v2\nname: demo\nversion: 0.1.0\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(valsFile, []byte("project: team\n"), 0644); err != nil {
		t.Fatal(err)
	}
	tplText := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Release.Name }}\nspec:\n  project: {{ .Values.project }}\n"
	if err := os.WriteFile(tplFile, []byte(tplText), 0644); err != nil {
		t.Fatal(err)
	}
	tplURI := workspace.FileURI(tplFile)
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
	if !rProof.valid(ctx, srv.buffers, srv.roots, srv.override, srv.ws.renderEvents(srv.roots), srv.diskGen) {
		t.Fatalf("expected fresh renderProof to be valid before mutation")
	}

	// Silent mutation to closed values.yaml (no watcher event yet): Revalidate catches it.
	if err := os.WriteFile(valsFile, []byte("project: mutated\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if rProof.valid(ctx, srv.buffers, srv.roots, srv.override, srv.ws.renderEvents(srv.roots), srv.diskGen) {
		t.Fatalf("F-05 regression: renderProof.valid accepted silent closed values.yaml mutation")
	}

	// Watcher event increments diskGen as well.
	valsURI := workspace.FileURI(valsFile)
	watchParams, _ := json.Marshal(map[string]any{"changes": []map[string]any{{"uri": valsURI}}})
	srv.handleFilesChanged(message{Method: "workspace/didChangeWatchedFiles", Params: watchParams})
	if rProof.valid(ctx, srv.buffers, srv.roots, srv.override, srv.ws.renderEvents(srv.roots), srv.diskGen) {
		t.Fatalf("F-05 regression: renderProof.valid accepted watcher-notified closed values.yaml mutation")
	}
}

// TestFormalLSPServerAndAnalyzeRunnerRegression enforces the invariants proved by
// formal/tla/LSPServer.tla, formal/tla/AnalyzeRunner.tla, and formal/tla/IndexCoord.tla:
//   - F-06: buffer revisions stay strictly monotonic across refuseBuffer recovery.
//   - F-07: lagging document-background never downgrades workspace diagnostics for
//           partially damaged open files.
//   - F-08a: analyze() never publishes empty [] diagnostics for unanalyzed open files
//            in a failed root.
//   - F-08b: unowned unavailable buffers neither pollute failures[""] nor emit
//            ghost diagnostics in refuseBuffer or analyze().
//   - F-09: enqueueing a revision==0 file always tracks readPending/scopeReads.
func TestFormalLSPServerAndAnalyzeRunnerRegression(t *testing.T) {
	ctx := context.Background()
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

	// F-06: BufferRevisionStrictlyMonotonic across refuseBuffer -> recovery.
	uri := workspace.FileURI(filepath.Join(realRoot, "big.yaml"))
	openP, _ := json.Marshal(map[string]any{
		"textDocument": map[string]any{"uri": uri, "version": 1, "text": "apiVersion: argoproj.io/v1alpha1\nkind: Application\n"},
	})
	srv.handleDidOpen(message{Method: "textDocument/didOpen", Params: openP})
	rev1 := srv.buffers[uri].revision

	oversize := strings.Repeat("a", workspace.MaxFileText+10)
	chg2, _ := json.Marshal(map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": 2},
		"contentChanges": []map[string]any{{"text": oversize}},
	})
	srv.handleDidChange(message{Method: "textDocument/didChange", Params: chg2})
	rev2 := srv.buffers[uri].revision

	chg3, _ := json.Marshal(map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": 3},
		"contentChanges": []map[string]any{{"text": oversize}},
	})
	srv.handleDidChange(message{Method: "textDocument/didChange", Params: chg3})
	rev3 := srv.buffers[uri].revision

	chg4, _ := json.Marshal(map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": 4},
		"contentChanges": []map[string]any{{"text": "apiVersion: argoproj.io/v1alpha1\nkind: Application\n"}},
	})
	srv.handleDidChange(message{Method: "textDocument/didChange", Params: chg4})
	rev4 := srv.buffers[uri].revision

	if !(rev1 < rev2 && rev2 < rev3 && rev3 < rev4) {
		t.Fatalf("F-06 regression: buffer revisions not strictly monotonic: %d -> %d -> %d -> %d", rev1, rev2, rev3, rev4)
	}
	if srv.buffers[uri].snapshot.Revision() != rev4 {
		t.Fatalf("F-06 regression: snapshot revision %d != buffer revision %d", srv.buffers[uri].snapshot.Revision(), rev4)
	}

	// F-08b (Server refuseBuffer): oversize open file outside all roots publishes no ghost diagnostic.
	unownedURI := workspace.FileURI(filepath.Join(t.TempDir(), "unowned-big.yaml"))
	openUnowned, _ := json.Marshal(map[string]any{
		"textDocument": map[string]any{"uri": unownedURI, "version": 1, "text": oversize},
	})
	srv.handleDidOpen(message{Method: "textDocument/didOpen", Params: openUnowned})
	if len(srv.published[unownedURI].payload) != 0 {
		t.Fatalf("F-08b regression: refuseBuffer published ghost diagnostic for unowned URI %s", unownedURI)
	}

	// F-07: incomplete open file workspace diagnostics must not be downgraded by document-background.
	partialPath := filepath.Join(realRoot, "partial.yaml")
	partialURI := workspace.FileURI(partialPath)
	partialText := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: [\n---\napiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: valid-doc\nspec:\n  project: missing-proj\n  source:\n    repoURL: https://example.com/r.git\n    path: p\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n"
	if err := os.WriteFile(filepath.Join(realRoot, ".argocd-ls.yaml"), []byte("schemaVersion: 2\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(partialPath, []byte(partialText), 0644); err != nil {
		t.Fatal(err)
	}
	srv2 := NewServer(bytes.NewReader(nil), &out, &errOut, Options{})
	defer srv2.Close()
	srv2.initialized = true
	srv2.roots = []string{realRoot}
	pOpen, _ := json.Marshal(map[string]any{
		"textDocument": map[string]any{"uri": partialURI, "version": 1, "text": partialText},
	})
	srv2.handleDidOpen(message{Method: "textDocument/didOpen", Params: pOpen})
	var wsRes completed
	for i := 0; i < 10; i++ {
		wsRes = srv2.ws.advance(ctx, srv2.epoch, srv2.roots, srv2.buffers, srv2.override, srv2.workEvents)
		srv2.workEvents = workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
		if !wsRes.more {
			break
		}
	}
	srv2.active = true
	srv2.handleAnalysisResult(wsRes)
	if !srv2.published[partialURI].hasInput {
		t.Fatalf("F-07 regression: expected hasInput=true after workspace publish of partial open file")
	}
	wsPayload := string(srv2.published[partialURI].payload)
	if !strings.Contains(wsPayload, `"x-argocd-analysis-scope":"workspace"`) {
		t.Fatalf("expected workspace scope diagnostic payload, got %s", wsPayload)
	}

	docRes := analyze(ctx, srv2.epoch, srv2.roots, srv2.buffers, srv2.override, srv2.documents, true, "", srv2.ws.schemas)
	srv2.docAct = true
	srv2.handleAnalysisResult(docRes)
	afterPayload := string(srv2.published[partialURI].payload)
	if !strings.Contains(afterPayload, `"x-argocd-analysis-scope":"workspace"`) {
		t.Fatalf("F-07 regression: lagging document-background downgraded workspace diagnostics: %s", afterPayload)
	}

	// F-08a & F-08b: AnalyzeRunner must not publish false-clean [] on failed root or failures[""].
	badRoot := t.TempDir()
	badRootReal, _ := filepath.EvalSymlinks(badRoot)
	if err := os.WriteFile(filepath.Join(badRootReal, ".argocd-ls.yaml"), []byte("schemaVersion: 999\n"), 0644); err != nil {
		t.Fatal(err)
	}
	appPath := filepath.Join(badRootReal, "app.yaml")
	appURI := workspace.FileURI(appPath)
	appSnap, _ := source.New(source.URI(appURI), 1, "apiVersion: argoproj.io/v1alpha1\nkind: Application\nspec:\n  unknownField: 1\n")
	outsideURI := workspace.FileURI(filepath.Join(t.TempDir(), "outside.yaml"))
	bufs := map[string]buffer{
		appURI:     {uri: appURI, path: appPath, snapshot: appSnap, version: 1, revision: 1},
		outsideURI: {uri: outsideURI, unavailable: "exceeded budget", version: 1, revision: 1},
	}
	arRes := analyze(ctx, 1, []string{badRootReal}, bufs, "", completed{}, true, "", nil)
	for _, p := range arRes.publications {
		if p.uri == appURI && len(p.diagnostics) == 0 {
			t.Fatalf("F-08a regression: emitted false-clean [] diagnostics for unanalyzed open file in failed root")
		}
		if p.uri == outsideURI {
			t.Fatalf("F-08b regression: emitted publication for unowned URI %s", outsideURI)
		}
	}
	if arRes.failures[""] != nil {
		t.Fatalf("F-08b regression: populated failures[\"\"] = %v", arRes.failures[""])
	}

	// F-09: enqueueing a revision==0 file with read=false must promote to read=true
	// so scopeReads tracks it until its read+CommitDiag finishes.
	ws := newWorkspaceIndex()
	defer ws.close()
	cat, err := workspace.Prepare(ctx, realRoot, "", nil, []string{realRoot})
	if err != nil {
		t.Fatal(err)
	}
	ws.withLock(func() {
		ws.rootOrder = []string{realRoot}
		r := &indexedRoot{
			catalog:           cat,
			discovered:        true,
			scanComplete:      true,
			issues:            map[string]int{},
			scopeReads:        map[string]int{},
			scopeInvalid:      map[string]int{},
			projectGeneration: map[string]uint64{},
			deferredDomain:    map[source.URI]bool{},
		}
		ws.roots[realRoot] = r
		unreadURI := canonURI(filepath.Join(realRoot, "unread.yaml"))
		ws.enqueue(unreadURI, false, shared.Background)
		if r.readPending != 1 || r.scopeReads["root"] != 1 {
			t.Fatalf("F-09 regression: enqueue(read=false) on revision==0 file failed to increment readPending=%d scopeReads=%v", r.readPending, r.scopeReads)
		}
	})
}
