package lsp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
)

func documentsInternalSerial(docs *shared.Documents) int {
	return int(reflect.ValueOf(docs).Elem().FieldByName("serial").Uint())
}

func writeTraceNDJSON(t *testing.T, path string, records []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for i, rec := range records {
		if err := enc.Encode(rec); err != nil {
			t.Fatalf("encode step %d: %v", i, err)
		}
	}
}

func cloneTraceRecords(src []map[string]any) []map[string]any {
	out := make([]map[string]any, len(src))
	for i, rec := range src {
		b, err := json.Marshal(rec)
		if err != nil {
			panic(err)
		}
		var cp map[string]any
		if err := json.Unmarshal(b, &cp); err != nil {
			panic(err)
		}
		out[i] = cp
	}
	return out
}

func makeRPCMessage(t *testing.T, id any, method string, params any) message {
	t.Helper()
	var idRaw json.RawMessage
	if id != nil {
		b, err := json.Marshal(id)
		if err != nil {
			t.Fatalf("marshal id: %v", err)
		}
		idRaw = b
	}
	var pRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		pRaw = b
	}
	return message{ID: idRaw, Method: method, Params: pRaw}
}

func classifyPublishedDiags(params publishDiagnosticsParams, bufOpen bool) string {
	hasBudget := false
	hasDom := false
	hasSchema := false
	for _, d := range params.Diagnostics {
		switch d.Code {
		case "INPUT_BUDGET_EXCEEDED", "INPUT_UNAVAILABLE":
			hasBudget = true
		case "CD_PROJECT_UNRESOLVED", "CD_PROJECT_NAMESPACE_UNBOUND", "CD_PROJECT_AMBIGUOUS":
			hasDom = true
		default:
			hasSchema = true
		}
	}
	switch {
	case hasBudget:
		return "budget"
	case hasSchema && hasDom:
		return "syntax+domErr"
	case hasDom:
		return "domErr"
	case hasSchema:
		return "syntax"
	case len(params.Diagnostics) == 0 && params.AnalysisScope == "document" && params.Version == nil:
		return "empty"
	default:
		return "ok"
	}
}

func observeServerState(t *testing.T, s *Server, logicalToReal map[string]string, op string, extra map[string]any) map[string]any {
	t.Helper()
	bufs := map[string]any{}
	docsOpen := map[string]any{}
	pubs := map[string]any{}
	for logical, realURI := range logicalToReal {
		b, opened := s.buffers[realURI]
		bufs[logical] = map[string]any{
			"open":        opened,
			"version":     b.version,
			"rev":         int(b.revision),
			"unavailable": b.unavailable != "",
		}
		snap, dOpen := s.ws.documents.Snapshot(source.URI(realURI))
		dRev := 0
		if dOpen {
			dRev = int(snap.Revision())
		}
		docsOpen[logical] = map[string]any{
			"present": dOpen,
			"rev":     dRev,
		}
		pub, pOK := s.published[realURI]
		if !pOK || len(pub.payload) == 0 {
			pubs[logical] = map[string]any{
				"present":  false,
				"scope":    "none",
				"hasInput": false,
				"rev":      0,
				"diags":    "none",
			}
		} else {
			var params publishDiagnosticsParams
			if err := json.Unmarshal(pub.payload, &params); err != nil {
				t.Fatalf("unmarshal published payload for %s: %v", logical, err)
			}
			pubs[logical] = map[string]any{
				"present":  true,
				"scope":    params.AnalysisScope,
				"hasInput": pub.hasInput,
				"rev":      int(pub.revision),
				"diags":    classifyPublishedDiags(params, opened),
			}
		}
	}
	rec := map[string]any{
		"op":            op,
		"epoch":         int(s.epoch),
		"docsSerial":    documentsInternalSerial(s.ws.documents),
		"maxRev":        int(s.maxRev),
		"rootOwned":     len(s.roots) > 0,
		"active":        s.active,
		"pending":       s.pending,
		"docAct":        s.docAct,
		"docPd":         s.docPd,
		"debounceArmed": s.ready != nil,
		"readSlotsUsed": len(s.readSlots),
		"editSlotsUsed": len(s.editSlots),
		"buffers":       bufs,
		"docsOpen":      docsOpen,
		"published":     pubs,
	}
	for k, v := range extra {
		rec[k] = v
	}
	return rec
}

const (
	traceAppClean = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: clean-proj
  namespace: argocd
spec:
  description: clean
`
	traceAppDomErr = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: demo
  namespace: argocd
spec:
  project: missing-proj
  source:
    repoURL: https://example.com/repo.git
    path: manifests
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`
	traceAppPartial = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: demo
  namespace: argocd
spec:
  project: missing-proj
  bogusField: 123
  source:
    repoURL: https://example.com/repo.git
    path: manifests
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`
)

func TestEmitLSPServerTLATrace(t *testing.T) {
	outDir := os.Getenv("ARGOCD_TLA_TRACE_DIR")
	if outDir == "" {
		outDir = t.TempDir()
	}

	rootDir := t.TempDir()
	p1 := filepath.Join(rootDir, "a.yaml")
	p2 := filepath.Join(rootDir, "b.yaml")
	if err := os.WriteFile(p1, []byte(traceAppDomErr), 0o600); err != nil {
		t.Fatalf("write a.yaml: %v", err)
	}
	if err := os.WriteFile(p2, []byte(traceAppDomErr), 0o600); err != nil {
		t.Fatalf("write b.yaml: %v", err)
	}
	u1 := workspace.FileURI(p1)
	u2 := workspace.FileURI(p2)
	uriMap := map[string]string{"u1": u1, "u2": u2}

	// Pre-warm SchemaCache for both AppProject and Application so single-wave advance() finishes within 40ms (res.more == false).
	warmSchemas := analysis.NewSchemaCache(analysis.DefaultSchemaCacheEntries)
	warmAnalyzer := newAnalyzer(warmSchemas)
	for i, sample := range []string{traceAppClean, traceAppDomErr} {
		warmSnap, err := source.New(source.URI(u1), source.Revision(i+1), sample)
		if err != nil {
			t.Fatalf("warm source.New %d: %v", i, err)
		}
		if _, err := warmAnalyzer.Analyze(context.Background(), warmSnap, assets.DefaultVersion()); err != nil {
			t.Fatalf("warm Analyze %d: %v", i, err)
		}
	}

	var outBuf, errBuf bytes.Buffer
	s := NewServer(bytes.NewReader(nil), &outBuf, &errBuf, Options{SchemaCache: warmSchemas})
	defer s.Close()

	// Initialize server into exact LSPServer.Init state.
	initMsg := makeRPCMessage(t, 1, "initialize", map[string]any{
		"rootUri": workspace.FileURI(rootDir),
	})
	s.handleMessage(incoming{message: initMsg})
	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "initialized", map[string]any{})})

	records := []map[string]any{
		{
			"op":           "init",
			"uris":         []string{"u1", "u2"},
			"maxClientOps": 20,
			"maxReadSlots": cap(s.readSlots),
			"maxEditSlots": cap(s.editSlots),
		},
	}

	deliverBoth := func(wsFirst bool) {
		t.Helper()
		s.ws.mu.Lock()
		s.ready = nil
		s.startAnalysis()
		records = append(records, observeServerState(t, s, uriMap, "debounceFire", nil))
		s.ws.mu.Unlock()

		var docRes, wsRes completed
		var gotDoc, gotWS bool
		for !gotDoc || !gotWS {
			select {
			case r := <-s.results:
				if r.documentOnly {
					docRes, gotDoc = r, true
				} else {
					wsRes, gotWS = r, true
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for background analysis (gotDoc=%v gotWS=%v)", gotDoc, gotWS)
			}
		}
		if wsFirst {
			s.handleAnalysisResult(wsRes)
			records = append(records, observeServerState(t, s, uriMap, "wsWorkerDeliver", nil))
			s.handleAnalysisResult(docRes)
			records = append(records, observeServerState(t, s, uriMap, "docWorkerDeliver", nil))
		} else {
			s.handleAnalysisResult(docRes)
			records = append(records, observeServerState(t, s, uriMap, "docWorkerDeliver", nil))
			s.handleAnalysisResult(wsRes)
			records = append(records, observeServerState(t, s, uriMap, "wsWorkerDeliver", nil))
		}
	}

	// Step 1: Open u1 ("clean") and u2 ("partial").
	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": u1, "version": 1, "text": traceAppClean},
	})})
	records = append(records, observeServerState(t, s, uriMap, "clientOpenOrChange", map[string]any{"uri": "u1", "content": "clean"}))

	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": u2, "version": 1, "text": traceAppPartial},
	})})
	records = append(records, observeServerState(t, s, uriMap, "clientOpenOrChange", map[string]any{"uri": "u2", "content": "partial"}))

	// Step 2: Deliver workspace FIRST, then document SECOND (verifies NoDocumentDowngradesWorkspace on u2).
	deliverBoth(true)

	// Step 3: Change u1 -> "domErr", deliver document FIRST, then workspace SECOND.
	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": u1, "version": 2},
		"contentChanges": []map[string]any{{"text": traceAppDomErr}},
	})})
	records = append(records, observeServerState(t, s, uriMap, "clientOpenOrChange", map[string]any{"uri": "u1", "content": "domErr"}))
	deliverBoth(false)

	// Step 4: Multi-change didChange exceeding 5 MiB budget -> refuseBuffer (Defect 1 fix!).
	oversize := strings.Repeat("a", workspace.MaxFileText+16)
	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "textDocument/didChange", map[string]any{
		"textDocument": map[string]any{"uri": u1, "version": 3},
		"contentChanges": []map[string]any{
			{"text": traceAppClean},
			{"text": traceAppDomErr},
			{"text": oversize},
		},
	})})
	records = append(records, observeServerState(t, s, uriMap, "clientOpenOrChange", map[string]any{"uri": "u1", "content": "oversize"}))

	// Step 5: Close u1 and reopen u1 -> verifies strictly monotonic revision across refuse -> close -> reopen!
	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "textDocument/didClose", map[string]any{
		"textDocument": map[string]any{"uri": u1},
	})})
	records = append(records, observeServerState(t, s, uriMap, "clientClose", map[string]any{"uri": "u1"}))

	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": u1, "version": 1, "text": traceAppClean},
	})})
	records = append(records, observeServerState(t, s, uriMap, "clientOpenOrChange", map[string]any{"uri": "u1", "content": "clean"}))
	deliverBoth(true)

	// Step 6: Foreground read request -> cancel -> worker releases slot -> main loop finishes req.
	// Holding s.ws.mu keeps the worker blocked at s.ws.lookupPath so cancelReq deterministically
	// observes the slot still held (matching server.go:1044-1055), and receiving from s.queries
	// provides happens-before synchronization after defer <-slots (server.go:1092) before finishReq.
	s.ws.mu.Lock()
	hoverMsg := makeRPCMessage(t, "r1", "textDocument/hover", map[string]any{
		"textDocument": map[string]any{"uri": u1},
		"position":     map[string]any{"line": 0, "character": 0},
	})
	s.handleMessage(incoming{message: hoverMsg})
	records = append(records, observeServerState(t, s, uriMap, "dispatchReq", map[string]any{"req": "r1", "lane": "read"}))

	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "$/cancelRequest", map[string]any{"id": "r1"})})
	records = append(records, observeServerState(t, s, uriMap, "cancelReq", map[string]any{"req": "r1"}))
	s.ws.mu.Unlock()

	var cancelledQ queryResult
	select {
	case cancelledQ = <-s.queries:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for cancelled read query")
	}
	records = append(records, observeServerState(t, s, uriMap, "workerReleaseSlot", map[string]any{"req": "r1"}))
	s.handleQueryResult(cancelledQ)
	records = append(records, observeServerState(t, s, uriMap, "finishReq", map[string]any{"req": "r1"}))

	// Step 7: Foreground edit request -> worker releases slot -> main loop finishes req.
	s.ws.mu.Lock()
	refMsg := makeRPCMessage(t, "r2", "textDocument/references", map[string]any{
		"textDocument": map[string]any{"uri": u1},
		"position":     map[string]any{"line": 6, "character": 12},
		"context":      map[string]any{"includeDeclaration": true},
	})
	s.handleMessage(incoming{message: refMsg})
	records = append(records, observeServerState(t, s, uriMap, "dispatchReq", map[string]any{"req": "r2", "lane": "edit"}))
	s.ws.mu.Unlock()

	var editQ queryResult
	select {
	case editQ = <-s.queries:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for edit query")
	}
	records = append(records, observeServerState(t, s, uriMap, "workerReleaseSlot", map[string]any{"req": "r2"}))
	s.handleQueryResult(editQ)
	records = append(records, observeServerState(t, s, uriMap, "finishReq", map[string]any{"req": "r2"}))

	// Step 8: Remove workspace folder -> verifies NoGhostDiagnosticWhenUnowned.
	s.handleMessage(incoming{message: makeRPCMessage(t, nil, "workspace/didChangeWorkspaceFolders", map[string]any{
		"event": map[string]any{
			"removed": []map[string]any{{"uri": workspace.FileURI(rootDir)}},
			"added":   []map[string]any{},
		},
	})})
	records = append(records, observeServerState(t, s, uriMap, "clientToggleRoot", nil))
	deliverBoth(false)

	writeTraceNDJSON(t, filepath.Join(outDir, "lspserver.ndjson"), records)

	// Negative control 1: Simulate pre-fix Defect 1 revision regression on reopen -> MUST violate TraceConformsInv.
	badRev := cloneTraceRecords(records)
	reopenSeen := false
	closedSeen := false
	for i := range badRev {
		if badRev[i]["op"] == "clientClose" {
			closedSeen = true
		} else if closedSeen && badRev[i]["op"] == "clientOpenOrChange" && badRev[i]["uri"] == "u1" {
			bufs := badRev[i]["buffers"].(map[string]any)
			u1Buf := bufs["u1"].(map[string]any)
			u1Buf["rev"] = 2 // regressed revision!
			reopenSeen = true
			break
		}
	}
	if !reopenSeen {
		t.Fatal("failed to locate reopen step for negative control")
	}
	writeTraceNDJSON(t, filepath.Join(outDir, "lspserver_bad_rev.ndjson"), badRev)

	// Negative control 2: Simulate docWorkerDeliver downgrading u2 workspace diagnostics -> MUST violate TraceConformsInv.
	badDown := cloneTraceRecords(records)
	downgraded := false
	for i := range badDown {
		if badDown[i]["op"] == "docWorkerDeliver" {
			pubs := badDown[i]["published"].(map[string]any)
			u2Pub := pubs["u2"].(map[string]any)
			u2Pub["scope"] = "document"
			u2Pub["diags"] = "syntax"
			downgraded = true
			break
		}
	}
	if !downgraded {
		t.Fatal("failed to locate docWorkerDeliver step for negative control")
	}
	writeTraceNDJSON(t, filepath.Join(outDir, "lspserver_bad_downgrade.ndjson"), badDown)

	// Negative control 3: Illegal transition order (finishReq before workerReleaseSlot -> TLC must deadlock).
	badOrder := cloneTraceRecords(records)
	swappedReq := false
	for i := range badOrder {
		if badOrder[i]["op"] == "workerReleaseSlot" && i+1 < len(badOrder) && badOrder[i+1]["op"] == "finishReq" {
			badOrder[i], badOrder[i+1] = badOrder[i+1], badOrder[i]
			swappedReq = true
			break
		}
	}
	if !swappedReq {
		t.Fatal("failed to locate workerReleaseSlot/finishReq pair for negative control")
	}
	writeTraceNDJSON(t, filepath.Join(outDir, "lspserver_bad_illegal_order.ndjson"), badOrder)
}

const (
	traceProjYAML = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: p1
  namespace: argocd
spec:
  description: primary
  sourceRepos:
    - '*'
  destinations:
    - server: '*'
      namespace: '*'
`
	traceAppRefP1YAML = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: demo
  namespace: argocd
spec:
  project: p1
  source:
    repoURL: https://example.com/repo.git
    path: manifests
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`
)

func buildProjHeavyYAML() string {
	var b strings.Builder
	b.WriteString("apiVersion: argoproj.io/v1alpha1\n")
	b.WriteString("kind: AppProject\n")
	b.WriteString("metadata:\n")
	b.WriteString("  name: p1\n")
	b.WriteString("  namespace: argocd\n")
	b.WriteString("spec:\n")
	for i := range 256 {
		fmt.Fprintf(&b, "  bogusField%03d: 1\n", i)
	}
	b.WriteString("---\n")
	b.WriteString(traceAppDomErr)
	return b.String()
}

func observeIndexCoordStateLocked(t *testing.T, ws *workspaceIndex, rootPath string, logicalToCanon map[string]source.URI, op string, extra map[string]any) map[string]any {
	t.Helper()
	root := ws.roots[rootPath]
	if root == nil {
		t.Fatalf("missing indexedRoot for %s", rootPath)
	}
	files := map[string]any{}
	for logical, cu := range logicalToCanon {
		f := ws.files[cu]
		_, factsPresent, _ := ws.facts.GetFile(cu)
		if f == nil {
			files[logical] = map[string]any{
				"present":         false,
				"rev":             0,
				"hasProj":         false,
				"err":             false,
				"incomplete":      false,
				"invalidated":     false,
				"workRead":        false,
				"waiting":         ws.queue.Waiting(cu),
				"hasFacts":        factsPresent,
				"schemaDiagCount": 0,
				"diagCount":       0,
			}
		} else {
			schemaCnt := 0
			if len(f.schema) > 0 {
				schemaCnt = 1
			}
			diagCnt := 0
			if len(f.diagnostics) > 0 {
				diagCnt = 1
			}
			files[logical] = map[string]any{
				"present":         true,
				"rev":             int(f.revision),
				"hasProj":         hasProject(f.summary),
				"err":             f.err != nil,
				"incomplete":      f.incomplete,
				"invalidated":     f.invalidated,
				"workRead":        f.workRead,
				"waiting":         ws.queue.Waiting(cu),
				"hasFacts":        factsPresent,
				"schemaDiagCount": schemaCnt,
				"diagCount":       diagCnt,
			}
		}
	}
	rec := map[string]any{
		"op":                   op,
		"pending":              root.pending,
		"readPending":          root.readPending,
		"discovered":           root.discovered,
		"scanComplete":         root.scanComplete,
		"finalDomain":          root.finalDomain,
		"eventSeq":             int(ws.event),
		"docsSerial":           documentsInternalSerial(ws.documents),
		"summaryBytesPositive": ws.summaryBytes > 0,
		"scopeReads":           map[string]any{"s1": root.scopeReads["root"]},
		"scopeInvalid":         map[string]any{"s1": root.scopeInvalid["root"]},
		"issues":               map[string]any{"s1": root.issues["root"]},
		"projectGen":           map[string]any{"s1": int(root.projectGeneration["root"])},
		"scopeComplete":        map[string]any{"s1": ws.scopeComplete(root, "root")},
		"files":                files,
	}
	for k, v := range extra {
		rec[k] = v
	}
	return rec
}

func observeIndexCoordState(t *testing.T, ws *workspaceIndex, rootPath string, logicalToCanon map[string]source.URI, op string, extra map[string]any) map[string]any {
	t.Helper()
	var rec map[string]any
	ws.withRLock(func() {
		rec = observeIndexCoordStateLocked(t, ws, rootPath, logicalToCanon, op, extra)
	})
	return rec
}

func TestEmitIndexCoordTLATrace(t *testing.T) {
	outDir := os.Getenv("ARGOCD_TLA_TRACE_DIR")
	if outDir == "" {
		outDir = t.TempDir()
	}

	ctx := context.Background()
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, ".argocd-ls.yaml"), []byte("controlPlaneNamespace: argocd\n"), 0o600); err != nil {
		t.Fatalf("write .argocd-ls.yaml: %v", err)
	}
	p1 := filepath.Join(rootDir, "project.yaml")
	p2 := filepath.Join(rootDir, "app.yaml")
	if err := os.WriteFile(p1, []byte(traceProjYAML), 0o600); err != nil {
		t.Fatalf("write project.yaml: %v", err)
	}
	if err := os.WriteFile(p2, []byte(traceAppRefP1YAML), 0o600); err != nil {
		t.Fatalf("write app.yaml: %v", err)
	}
	u1Spelling := workspace.FileURI(p1)
	u1Canon := canonURI(p1)
	u2Canon := canonURI(p2)
	logicalToCanon := map[string]source.URI{"u1": u1Canon, "u2": u2Canon}
	canonToLogical := map[source.URI]string{u1Canon: "u1", u2Canon: "u2"}

	ws := newWorkspaceIndex()
	defer ws.close()

	// Initialize root via real ws.apply -> matches IndexCoord.Init.
	_, _ = ws.apply(ctx, []string{rootDir}, nil, "", workspaceEvents{})

	records := []map[string]any{
		{
			"op":              "init",
			"uris":            []string{"u1", "u2"},
			"scopes":          []string{"s1"},
			"keys":            []string{"p1"},
			"workers":         []string{"w1", "w2"},
			"maxSummaryBytes": 10,
			"maxEventSeq":     20,
			"maxRev":          20,
		},
	}

	var recMu sync.Mutex
	workerForURI := map[source.URI]string{}
	nextPopWorker := ""
	ws.tracePhase = func(step string, uri source.URI) {
		recMu.Lock()
		defer recMu.Unlock()
		wName := workerForURI[uri]
		records = append(records, observeIndexCoordState(t, ws, rootDir, logicalToCanon, step, map[string]any{"worker": wName}))
	}
	ws.tracePhaseLocked = func(step string, uri source.URI) {
		recMu.Lock()
		defer recMu.Unlock()
		switch step {
		case "workerPop":
			wName := nextPopWorker
			if wName == "" {
				wName = "w1"
			}
			workerForURI[uri] = wName
			records = append(records, observeIndexCoordStateLocked(t, ws, rootDir, logicalToCanon, step, map[string]any{
				"worker": wName,
				"uri":    canonToLogical[uri],
			}))
		case "applySyncOpen", "enqueueReadyDomain":
			records = append(records, observeIndexCoordStateLocked(t, ws, rootDir, logicalToCanon, step, nil))
		}
	}

	// Step 1: Real scanner discovery of u1 and u2, then ScannerFinish.
	var root *indexedRoot
	ws.withRLock(func() { root = ws.roots[rootDir] })
	batch, err := root.scanner.Next(ctx, indexScanWork)
	if err != nil || !batch.Done || !batch.Complete {
		t.Fatalf("scanner.Next: batch=%+v err=%v", batch, err)
	}
	slices.Sort(batch.Files)
	for _, fp := range batch.Files {
		cu := canonURI(fp)
		lName, ok := canonToLogical[cu]
		if !ok {
			continue
		}
		ws.withLock(func() {
			ws.enqueue(cu, true, shared.Background)
		})
		records = append(records, observeIndexCoordState(t, ws, rootDir, logicalToCanon, "scannerDiscover", map[string]any{"uri": lName}))
	}
	ws.withLock(func() {
		root.discovered, root.scanComplete = true, batch.Complete
		_ = root.scanner.Close()
		root.scanner = nil
		_ = root.membership.Finish(root.scanPass, batch.Complete)
	})
	records = append(records, observeIndexCoordState(t, ws, rootDir, logicalToCanon, "scannerFinish", nil))

	popOne := func(workerName string) poppedWork {
		t.Helper()
		var popped []poppedWork
		nextPopWorker = workerName
		ws.withLock(func() { popped = ws.popBatchLocked(ctx, 1) })
		nextPopWorker = ""
		if len(popped) != 1 {
			t.Fatalf("expected 1 popped job for %s, got %d", workerName, len(popped))
		}
		return popped[0]
	}

	// Step 2: Concurrent 2-worker batch pop (w1 and w2 both hold reads -> scopeReads=2!).
	job1 := popOne("w1")
	job2 := popOne("w2")

	// Run w1 while w2 STILL holds its read (forces real deferredDomain on w1!).
	var res1, res2 completed
	ws.runPopped(ctx, job1, newAnalyzer(ws.schemas), &res1)
	ws.runPopped(ctx, job2, newAnalyzer(ws.schemas), &res2)

	// Step 3: EnqueueReadyDomain drains deferredDomain + finalDomain, re-processing u1 and u2.
	ws.withLock(func() { ws.enqueueReadyDomainLocked() })
	for {
		var pending int
		ws.withRLock(func() { pending = root.pending })
		if pending == 0 {
			break
		}
		j := popOne("w1")
		var r completed
		ws.runPopped(ctx, j, newAnalyzer(ws.schemas), &r)
	}

	// Verify baseline: scopeComplete=true, projectGen=1, u1 defines p1 and u2 references p1.
	ws.withRLock(func() {
		if !ws.scopeComplete(root, "root") {
			t.Fatal("expected scopeComplete=true after initial wave")
		}
		if root.projectGeneration["root"] != 1 {
			t.Fatalf("expected projectGeneration=1, got %d", root.projectGeneration["root"])
		}
	})

	// Step 4: Open u1 with projHeavy (256 schema diags + 1 domain diag = 257 > 256 -> REAL Phase 3 overflow!)
	// and drive REAL ws.advance() to full convergence, including enqueueReadyDomainLocked() and follow-up
	// read=false passes! This ensures Round 2 Defect 1 (overflow diagnostic wiped to [] / livelock) cannot escape.
	ws.traceMaxWave = 1
	projHeavy := buildProjHeavyYAML()
	snap, err := ws.documents.Open(source.URI(u1Spelling), projHeavy)
	if err != nil {
		t.Fatalf("documents.Open projHeavy: %v", err)
	}
	ws.documents.Invalidate(source.URI(u1Spelling))
	ws.withdraw(u1Spelling)
	records = append(records, observeIndexCoordState(t, ws, rootDir, logicalToCanon, "openOrChangeBuffer", map[string]any{
		"uri":     "u1",
		"content": "projHeavy",
	}))

	openBufs := map[string]buffer{
		u1Spelling: {
			uri:      u1Spelling,
			path:     p1,
			hash:     sha256.Sum256([]byte(projHeavy)),
			hasHash:  true,
			snapshot: snap,
			version:  1,
			revision: snap.Revision(),
		},
	}
	convergedOverflow := false
	for i := 0; i < 10; i++ {
		res := ws.advance(ctx, 2, []string{rootDir}, openBufs, "", workspaceEvents{
			files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{},
		})
		if !res.more {
			convergedOverflow = true
			break
		}
	}
	if !convergedOverflow {
		t.Fatal("ws.advance() did not converge after Phase 3 overflow")
	}

	ws.withRLock(func() {
		f1 := ws.files[u1Canon]
		if f1 == nil || f1.err == nil || !f1.incomplete {
			t.Fatalf("expected real Phase 3 overflow error on u1 after advance(), got %+v", f1)
		}
		if len(f1.schema) == 0 || len(f1.diagnostics) == 0 {
			t.Fatalf("Round 2 Defect 1 regression in trace: u1 overflow diagnostics wiped after advance(): schema=%d diag=%d", len(f1.schema), len(f1.diagnostics))
		}
		if root.projectGeneration["root"] != 3 {
			t.Fatalf("expected projectGeneration=3 after Phase 3 overflow, got %d", root.projectGeneration["root"])
		}
		if root.finalDomain {
			t.Fatal("expected finalDomain=false after advance() drained enqueueReadyDomainLocked()")
		}
	})

	// Step 5: Close u1 and drive REAL ws.advance() to full recovery (scopeComplete=true).
	ws.documents.Close(source.URI(u1Spelling))
	ws.documents.Invalidate(source.URI(u1Spelling))
	ws.withdraw(u1Spelling)
	records = append(records, observeIndexCoordState(t, ws, rootDir, logicalToCanon, "closeBuffer", map[string]any{"uri": "u1"}))

	convergedRecovery := false
	for i := 0; i < 10; i++ {
		res := ws.advance(ctx, 3, []string{rootDir}, nil, "", workspaceEvents{
			files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{},
		})
		if !res.more {
			convergedRecovery = true
			break
		}
	}
	if !convergedRecovery {
		t.Fatal("ws.advance() did not converge after closing u1")
	}
	ws.withRLock(func() {
		if !ws.scopeComplete(root, "root") {
			t.Fatal("expected scopeComplete=true after close recovery")
		}
	})

	writeTraceNDJSON(t, filepath.Join(outDir, "indexcoord.ndjson"), records)

	// Negative control 1: Simulate pre-fix Defect 2a (missing projectGen increment & finalDomain on Phase 3 overflow).
	badPG := cloneTraceRecords(records)
	corrupted := false
	for i := range badPG {
		if badPG[i]["op"] == "workerCommitDiag" {
			iss := badPG[i]["issues"].(map[string]any)
			if int(iss["s1"].(float64)) == 1 {
				pg := badPG[i]["projectGen"].(map[string]any)
				pg["s1"] = 2 // stale projectGen (did not increment from 2 -> 3)!
				badPG[i]["finalDomain"] = false
				corrupted = true
				break
			}
		}
	}
	if !corrupted {
		t.Fatal("failed to locate Phase 3 overflow step for negative control")
	}
	writeTraceNDJSON(t, filepath.Join(outDir, "indexcoord_bad_projgen.ndjson"), badPG)

	// Negative control 2: Simulate pre-fix Round 2 Defect 1 (overflow schema/diagnostics wiped to 0 after enqueueReadyDomain).
	badWipe := cloneTraceRecords(records)
	sawOverflowEnq := false
	wiped := false
	for i := range badWipe {
		if badWipe[i]["op"] == "enqueueReadyDomain" {
			iss := badWipe[i]["issues"].(map[string]any)
			if int(iss["s1"].(float64)) == 1 {
				sawOverflowEnq = true
			}
		} else if sawOverflowEnq && badWipe[i]["op"] == "workerCommitDiag" {
			files := badWipe[i]["files"].(map[string]any)
			u1f := files["u1"].(map[string]any)
			if u1f["err"].(bool) {
				u1f["schemaDiagCount"] = 0
				u1f["diagCount"] = 0
				wiped = true
				break
			}
		}
	}
	if !wiped {
		t.Fatal("failed to locate post-overflow enqueueReadyDomain workerCommitDiag step for negative control")
	}
	writeTraceNDJSON(t, filepath.Join(outDir, "indexcoord_bad_overflow_wipe.ndjson"), badWipe)

	// Negative control 3: Illegal phase ordering (workerCommitDiag before workerDomainRead -> TLC must deadlock).
	badPhase := cloneTraceRecords(records)
	swapped := false
	for i := range badPhase {
		if badPhase[i]["op"] == "workerDomainRead" && i+1 < len(badPhase) && badPhase[i+1]["op"] == "workerCommitDiag" {
			badPhase[i], badPhase[i+1] = badPhase[i+1], badPhase[i]
			swapped = true
			break
		}
	}
	if !swapped {
		t.Fatal("failed to locate workerDomainRead/workerCommitDiag pair for negative control")
	}
	writeTraceNDJSON(t, filepath.Join(outDir, "indexcoord_bad_illegal_phase.ndjson"), badPhase)

	// Negative control 4: Illegal transition (enqueueReadyDomain when quiescent with finalDomain=false -> TLC must deadlock).
	badEnq := cloneTraceRecords(records)
	last := cloneTraceRecords(records[len(records)-1:])[0]
	last["op"] = "enqueueReadyDomain"
	badEnq = append(badEnq, last)
	writeTraceNDJSON(t, filepath.Join(outDir, "indexcoord_bad_illegal_enqueue.ndjson"), badEnq)
}
