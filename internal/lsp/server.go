// Package lsp implements a bounded stdio transport and a serial workspace owner.
package lsp

import (
	"bufio"
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
)

type M = map[string]any

const (
	indexFileLimit, indexSummaryBytes, indexBatchFiles, indexScanWork, indexQueueLimit = 100000, 96 << 20, 32, 256, 512
	workspaceSymbolWork                                                                = 2 * (indexFileLimit + 500000)
	analysisStatusM, compatibilityM, refCandM                                          = "argocd/analysisStatus", "argocd/compatibility", "argocd/internal/openReferenceCandidate"
	refCandKind, refCandCmd, refCandRespPrefix                                         = "source.openReferenceCandidate", "argocd.openReferenceCandidate", "argocd-reference-candidate:"
	explainCmd, compatCmd, renderCmd                                                   = "argocd.explainAnalysis", "argocd.explainCompatibility", "argocd.renderCheck"
	helmUnrenderedMsg                                                                  = "Helm template is not rendered; static Argo CD checks are incomplete. Run the explicit render-check task and inspect its generated YAML diagnostics."
)

type (
	rpcErr struct {
		code    int
		msg     string
		refusal *analysis.Refusal
	}
	Options struct {
		Renderer    Renderer
		SchemaCache *analysis.SchemaCache
		Trace       bool
	}
	RenderResult struct {
		Output  string `json:"output"`
		Message string `json:"message"`
		Report  string `json:"report"`
	}
	Renderer func(context.Context, workspace.RenderRequest) (RenderResult, error)
	message  struct {
		Error, ID, Params json.RawMessage
		Method            string
	}
	incoming struct {
		received time.Time
		message  message
		err      error
	}
	buffer struct {
		uri, unavailable string
		snapshot         source.Snapshot
		version          int
		revision         source.Revision
	}
	publication struct {
		phase, uri  string
		version     *int
		diagnostics []analysis.Diagnostic
	}
	publishedDiagnostic struct {
		payload  []byte
		revision source.Revision
		target   workspace.Target
		hasInput bool
	}
	scopeResult struct {
		checked     map[source.URI]analysis.Result
		root, scope string
		files       []workspace.File
		documents   []analysis.Document
		options     analysis.DomainOptions
	}
	pendingQuery struct {
		work *wt.Recorder
		ctx  context.Context
		stop context.CancelFunc
	}
	queryResult struct {
		refusal                              *analysis.Refusal
		candidateProof, proof                *readProof
		candidateLoc                         *analysis.Location
		symbolProof                          *symbolReadProof
		editGeneration                       *uint64
		explainMsg, candidateMsg, trace, why string
		ctx                                  context.Context
		id                                   json.RawMessage
		epoch                                uint64
		answer                               any
		code                                 int
	}
	runStats struct {
		Scope, Root, Phase, State                                                                                       string
		ElapsedMilliseconds                                                                                             int64
		AcquisitionRoots                                                                                                []string
		RepositoryDecodes, DiskReads, ParsedFiles, DomainDocuments, DiscoveryWork, KnownFiles, QueueDepth, SummaryBytes int
		FullScan, Complete                                                                                              bool
	}
	completed struct {
		work                                            *wt.Recorder
		refusal                                         *analysis.Refusal
		candidatesTruncated, more, documentOnly, unchIn bool
		incremental                                     *workspaceIndex
		queryProof                                      *readProof
		failures                                        map[string]error
		editGeneration, epoch                           uint64
		inputs                                          []workspace.Input
		scopes                                          []scopeResult
		failureURI                                      string
		publications                                    []publication
		err                                             error
		stats                                           runStats
	}
	uriDoc struct {
		URI, Text string
		Version   int
	}
	fixData struct {
		URI         string           `json:"uri"`
		Epoch       uint64           `json:"epoch"`
		Revision    uint64           `json:"revision"`
		Target      string           `json:"target"`
		InputTarget workspace.Target `json:"inputTarget"`
		FixCode     string           `json:"fixCode"`
		Start       int              `json:"start"`
		End         int              `json:"end"`
		NewText     string           `json:"newText"`
	}
	rpcParams struct {
		ID, Command, Arguments    json.RawMessage
		TextDocument              uriDoc
		Position                  analysis.Position
		Range                     analysis.Range
		NewName, Query, RootURI   string
		Data                      fixData
		Changes, WorkspaceFolders []uriDoc
		Argument                  referenceCandidateArgument
		Resolve                   bool
		Context                   struct {
			Only               []string
			IncludeDeclaration bool
		}
		ContentChanges []struct {
			Range *analysis.Range
			Text  string
		}
		Event                           struct{ Added, Removed []uriDoc }
		Settings, InitializationOptions struct{ TargetVersion string }
		Capabilities                    struct {
			Window       struct{ ShowDocument struct{ Support bool } }
			TextDocument struct {
				CodeAction struct{ CodeActionLiteralSupport json.RawMessage }
			}
			Workspace struct {
				DidChangeWatchedFiles struct{ DynamicRegistration bool }
				WorkspaceEdit         struct{ DocumentChanges bool }
			}
		}
	}
	explainArgument struct {
		URI      string            `json:"uri"`
		Version  int               `json:"version"`
		Revision uint64            `json:"revision"`
		Position analysis.Position `json:"position"`
	}
	renderArgument struct {
		URI         string `json:"uri"`
		Version     int    `json:"version"`
		Revision    uint64 `json:"revision"`
		RootEvent   uint64 `json:"rootEvent"`
		Profile     string `json:"profile"`
		Fingerprint string `json:"fingerprint"`
	}
	renderResponse struct {
		ctx    context.Context
		id     json.RawMessage
		result RenderResult
		proof  *renderProof
		err    error
	}
	renderProof struct {
		argument renderArgument
		request  workspace.RenderRequest
		override string
		opened   map[string]uint64
	}
	candidateFileIdentity struct {
		SHA256   string `json:"sha256"`
		Opened   bool   `json:"opened"`
		Version  int    `json:"version"`
		Revision uint64 `json:"revision"`
	}
	referenceCandidateArgument struct {
		Source      explainArgument           `json:"source"`
		SourceHash  string                    `json:"sourceHash"`
		Root        string                    `json:"root"`
		RootEvent   uint64                    `json:"rootEvent"`
		Override    string                    `json:"override"`
		InputTarget workspace.Target          `json:"inputTarget"`
		Candidate   analysis.ProjectCandidate `json:"candidate"`
		Target      candidateFileIdentity     `json:"target"`
	}
	readProof struct {
		engine                                             *workspaceIndex
		catalog                                            *workspace.Catalog
		scope                                              index.Scope
		scopeName, root, override                          string
		complete, allProjects, localOnly, allScope         bool
		projectGeneration, scopeGeneration, diskGeneration uint64
		hashes                                             map[source.URI][32]byte
		candidates                                         map[index.Key][]index.Definition
		uses                                               map[index.Key][]index.Use
		files, knownFiles                                  map[string]bool
		buffers                                            map[string]buffer
	}
	workspaceEvents struct{ files, reset, reconcile map[string]bool }
	indexedFile     struct {
		uri                               source.URI
		path, spelling, root              string
		target                            workspace.Target
		hash                              [32]byte
		revision                          source.Revision
		summary                           analysis.Summary
		schema, diagnostics               []analysis.Diagnostic
		incomplete, workRead, invalidated bool
		err                               error
		seen                              shared.Observation
		bytes                             int
		event                             uint64
	}
	indexedRoot struct {
		catalog                                                   *workspace.Catalog
		err                                                       error
		scanner                                                   *shared.Scanner
		membership                                                shared.Membership
		scanPass                                                  shared.ScanPass
		discovered, scanComplete, rescan, finalDomain, passActive bool
		readPending, pending                                      int
		issues, scopeReads, scopeInvalid                          map[string]int
		projectGeneration                                         map[string]uint64
		deferredDomain                                            map[source.URI]bool
		configEvent                                               uint64
	}
	workspaceIndex struct {
		queueStarted    map[source.URI]time.Time
		mu              sync.RWMutex
		documents       *shared.Documents
		facts           *index.Index
		queue           *shared.WorkQueue
		roots           map[string]*indexedRoot
		files           map[source.URI]*indexedFile
		open            map[source.URI]buffer
		override        string
		rootOrder       []string
		summaryBytes    int
		schemas         *analysis.SchemaCache
		analyzer        analysis.Analyzer
		closed, running bool
		event           uint64
		configEvents    map[string]uint64
	}
	workspaceSymbol struct {
		Name          string            `json:"name"`
		Kind          int               `json:"kind"`
		Location      analysis.Location `json:"location"`
		ContainerName string            `json:"containerName"`
	}
	symbolReadProof struct {
		catalogs map[string]*workspace.Catalog
		events   map[string]uint64
		files    map[source.URI]source.Revision
	}
	symbolEntry struct {
		symbol   workspaceSymbol
		uri      source.URI
		revision source.Revision
	}
	symbolCollection struct {
		retained symbolHeap
		work     int
		complete bool
	}
	symbolHeap []symbolEntry
)

var (
	errFileLimit           = fmt.Errorf("workspace exceeds 100,000 candidate files")
	errMetadataBudget      = fmt.Errorf("workspace file metadata exceeds %d MiB budget", indexSummaryBytes/(1024*1024))
	errSummaryBudget       = fmt.Errorf("workspace summary exceeds %d MiB budget", indexSummaryBytes/(1024*1024))
	errDiscoveryIncomplete = fmt.Errorf("workspace discovery incomplete")
)

func catchRPC(code *int, why *string, refusal **analysis.Refusal) {
	if r := recover(); r != nil {
		e, ok := r.(rpcErr)
		wt.DoIf(!ok, func() { panic(r) })
		*code, *why = e.code, e.msg
		wt.Set(refusal, refusal != nil && e.refusal != nil, e.refusal)
	}
}
func refuseIf(bad bool, code, msg string, locs ...analysis.Location) {
	wt.DoIf(bad, func() { wt.Bail(analysis.Refuse(code, msg, locs...)) })
}
func failRPC(bad bool, code int, msg string, ref ...*analysis.Refusal) {
	if bad {
		r := append(ref, nil)[0]
		wt.DoIf(msg == "" && r != nil, func() { msg = r.Message })
		panic(rpcErr{code, msg, r})
	}
}
func callIf(fn func()) { wt.DoIf(fn != nil, func() { fn() }) }
func sendOrDone[T any](ch chan<- T, v T, done <-chan struct{}) {
	select {
	case ch <- v:
	case <-done:
	}
}
func diag(uri, code string, sev int, msg string) analysis.Diagnostic {
	return analysis.Diagnostic{URI: uri, Code: code, Source: "argocd-ls", Severity: sev, Message: msg}
}
func (r runStats) toMap() M {
	m := M{"scope": r.Scope, "elapsedMilliseconds": r.ElapsedMilliseconds, "acquisitionRoots": r.AcquisitionRoots, "acquisitionFallbacks": 0, "repositoryDecodes": r.RepositoryDecodes, "diskReads": r.DiskReads, "parsedFiles": r.ParsedFiles, "domainDocuments": r.DomainDocuments, "fullScan": r.FullScan, "discoveryWork": r.DiscoveryWork, "knownFiles": r.KnownFiles, "queueDepth": r.QueueDepth, "summaryBytes": r.SummaryBytes, "complete": r.Complete}
	wt.SetIf(r.Root != "", m, "root", any(r.Root))
	wt.SetIf(r.Phase != "", m, "phase", any(r.Phase))
	wt.SetIf(r.State != "", m, "state", any(r.State))
	return m
}
func canonURI(path string) source.URI                 { return source.URI(workspace.FileURI(path)) }
func sha256Text(text string) string                   { return wt.SHA256Hex([]byte(text)) }
func configFile(root string) string                   { return filepath.Join(root, ".argocd-ls.yaml") }
func stripTarget(t workspace.Target) workspace.Target { t.Complete = false; return t }
func indexScope(root, scope string) index.Scope       { return index.Scope(root + "\x00" + scope) }
func isYAMLPath(p string) bool                        { return strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml") }
func fileOK(f *indexedFile) bool                      { return f != nil && f.err == nil && !f.incomplete && !f.invalidated }
func sortRootsDesc(roots []string) {
	slices.SortFunc(roots, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b)) })
}
func optVer(buffers map[string]buffer, uri string) *int {
	b, ok := buffers[uri]
	return wt.Pick(ok, &b.version, nil)
}
func newAnalyzer(schemas *analysis.SchemaCache, reuse ...[]analysis.Document) *analysis.Analyzer {
	a := &analysis.Analyzer{}
	a.SetSchemaCache(schemas)
	wt.Each(reuse, a.ReuseSchemas)
	return a
}
func findBufferPath(buffers map[string]buffer, target string) (uri string, b buffer, ok bool) {
	for u, cur := range buffers {
		if p, e := workspace.PathFromURI(u); e == nil && p == target {
			return u, cur, true
		}
	}
	return "", buffer{}, false
}
func spanFromRange(snap source.Snapshot, r analysis.Range) (source.Span, error) {
	a, e1 := snap.Offset(source.Position{Line: r.Start.Line, UTF16Column: r.Start.Character})
	b, e2 := snap.Offset(source.Position{Line: r.End.Line, UTF16Column: r.End.Character})
	return source.Span{Start: a, End: b}, cmp.Or(e1, e2)
}
func replacementEdit(snap source.Snapshot, span source.Span, text string) analysis.TextEdit {
	a, _ := snap.Position(span.Start)
	b, _ := snap.Position(span.End)
	return analysis.TextEdit{Range: analysis.Range{Start: analysis.Position{Line: a.Line, Character: a.UTF16Column}, End: analysis.Position{Line: b.Line, Character: b.UTF16Column}}, NewText: text}
}
func docChange(uri string, version int, edits ...analysis.TextEdit) M {
	return M{"textDocument": M{"uri": uri, "version": version}, "edits": edits}
}
func parseParams(raw json.RawMessage) (p rpcParams, ok bool) {
	return p, json.Unmarshal(raw, &p) == nil
}
func parseCmd[T any](raw json.RawMessage, names ...string) (cmd string, args []T, ok bool) {
	p, ok := parseParams(raw)
	return cmd, args, ok && json.Unmarshal(p.Command, &cmd) == nil && slices.Contains(names, cmd) && (len(p.Arguments) == 0 || json.Unmarshal(p.Arguments, &args) == nil)
}
func queryURI(m message) string {
	p, ok := parseParams(m.Params)
	return wt.Pick(!ok, "", wt.Pick(m.Method == "codeAction/resolve", p.Data.URI, p.TextDocument.URI))
}
func inputTarget(input completed, uri string) workspace.Target {
	for _, sc := range input.scopes {
		if i := slices.IndexFunc(sc.files, func(f workspace.File) bool { return string(f.Snapshot.URI()) == uri }); i >= 0 {
			return stripTarget(sc.files[i].Target)
		}
	}
	return workspace.Target{}
}
func Run(in io.Reader, out, errOut io.Writer, renderers ...Renderer) int {
	return RunWithOptions(in, out, errOut, Options{Renderer: append(renderers, nil)[0], Trace: os.Getenv("ARGOCD_LS_TRACE") == "1"})
}
func RunWithOptions(in io.Reader, out, errOut io.Writer, opts Options) int {
	traceEnabled, traceWriter, workSeq := opts.Trace || os.Getenv("ARGOCD_LS_TRACE") == "1", io.Writer(nil), uint64(0)
	if traceEnabled {
		w := &wt.Writer{Out: errOut}
		defer w.Close()
		errOut, traceWriter = w, w
	}
	newWork := func(ctx context.Context, origin, method string, id json.RawMessage, received time.Time) (context.Context, *wt.Recorder) {
		if traceWriter == nil {
			return ctx, nil
		}
		workSeq++
		return wt.New(ctx, traceWriter, workSeq, origin, method, id, received)
	}
	renderer, rendered, renderBusy, messages, done := opts.Renderer, make(chan renderResponse, 1), false, make(chan incoming), make(chan struct{})
	defer close(done)
	go func() {
		for reader, e := bufio.NewReader(in), error(nil); e == nil; {
			var m message
			m, e = readMessage(reader)
			sendOrDone(messages, incoming{wt.Pick(traceWriter != nil, time.Now(), time.Time{}), m, e}, done)
		}
	}()
	results, queries, requests, readSlots, editSlots := make(chan completed, 1), make(chan queryResult, 8), map[string]pendingQuery{}, make(chan struct{}, 4), make(chan struct{}, 1)
	buffers, ws, compat := map[string]buffer{}, newWorkspaceIndexWithOptions(opts.SchemaCache, traceEnabled), new(analysis.CompatibilityAnalyzer)
	compat.SetSchemaCache(ws.schemas)
	defer ws.close()
	workEvents, diskGen, roots, published, docPublished := workspaceEvents{map[string]bool{}, map[string]bool{}, map[string]bool{}}, map[string]uint64{}, []string{}, map[string]publishedDiagnostic{}, map[string]publication{}
	var (
		epoch, editGeneration                                                                                       uint64
		initialized, shutdown, canEdit, canWatch, canShowDocument, canExplainAction, active, pending, docAct, docPd bool
		cancel, cancelDocument                                                                                      context.CancelFunc
		latest, documents                                                                                           completed
		override                                                                                                    string
		ready                                                                                                       <-chan time.Time
	)
	defer func() {
		for _, req := range requests {
			req.stop()
		}
		callIf(cancel)
		callIf(cancelDocument)
	}()
	send := func(value any) error {
		b, e := json.Marshal(value)
		wt.DoIf(e == nil, func() { _, e = fmt.Fprintf(out, "Content-Length: %d\r\n\r\n%s", len(b), b) })
		return e
	}
	sendRPC := func(id any, method string, params any) error {
		m := M{"jsonrpc": "2.0", "method": method, "params": params}
		wt.SetIf(id != nil, m, "id", id)
		return send(m)
	}
	showMsg := func(typ int, text string) { _ = sendRPC(nil, "window/showMessage", M{"type": typ, "message": text}) }
	reply := func(id json.RawMessage, value any) { _ = send(M{"jsonrpc": "2.0", "id": id, "result": value}) }
	reject := func(id json.RawMessage, code int, why string, ref ...*analysis.Refusal) {
		if len(id) > 0 {
			f := M{"code": code, "message": why}
			r := append(ref, nil)[0]
			wt.SetIf(r != nil, f, "data", any(r))
			_ = send(M{"jsonrpc": "2.0", "id": id, "error": f})
		}
	}
	publish := func(params M) {
		defer wt.CatchStop()
		uri := params["uri"].(string)
		diags, ok := params["diagnostics"].([]analysis.Diagnostic)
		wt.SetIf(ok && diags == nil, params, "diagnostics", any([]analysis.Diagnostic{}))
		_, hasScope := params["x-argocd-analysis-scope"]
		wt.SetIf(!hasScope, params, "x-argocd-analysis-scope", any("workspace"))
		payload, err := json.Marshal(params)
		wt.StopIf(err != nil)
		next := publishedDiagnostic{payload: payload}
		if cur, opened := buffers[uri]; params["x-argocd-analysis-scope"] == "workspace" && opened && cur.unavailable == "" {
			if file, cat, _ := ws.lookup(uri); cat != nil && fileOK(file) && !ws.queue.Pending(file.uri) && file.revision == cur.revision {
				next.revision, next.target, next.hasInput = cur.revision, stripTarget(file.target), true
			}
		}
		wt.SetIf(bytes.Equal(published[uri].payload, payload) || sendRPC(nil, "textDocument/publishDiagnostics", json.RawMessage(payload)) == nil, published, uri, next)
	}
	debounce := time.NewTimer(time.Hour)
	debounce.Stop()
	defer debounce.Stop()
	arm := func(d time.Duration) { debounce.Reset(d); ready = debounce.C }
	launch := func(inputChanged bool) {
		wt.Set2(&editGeneration, &docPd, inputChanged, editGeneration+1, true)
		wt.DoIf(inputChanged, func() { callIf(cancelDocument) })
		epoch, pending = epoch+1, true
		arm(120 * time.Millisecond)
	}
	acceptBuffer := func(uri, text string) (source.Snapshot, error) {
		if old, open := ws.documents.Snapshot(source.URI(uri)); open {
			return ws.documents.Change(source.URI(uri), old.Revision(), []source.Change{{Range: source.Span{End: len(old.Text())}, Text: text}})
		}
		return ws.documents.Open(source.URI(uri), text)
	}
	recordFileEvent := func(uri string) {
		defer wt.CatchStop()
		path, err := workspace.PathFromURI(uri)
		root := workspace.Owner(roots, path)
		wt.StopIf(err != nil || root == "")
		ws.documents.Invalidate(source.URI(uri))
		ws.withdraw(uri)
		wt.SetIf(filepath.Base(path) == ".argocd-ls.yaml", workEvents.reset, root, true)
		fit := workEvents.files[uri] || len(workEvents.files) < indexQueueLimit
		wt.SetIf(fit, workEvents.files, uri, true)
		wt.SetIf(!fit, workEvents.reconcile, root, true)
	}
	fitsBuffer := func(uri string, size int) bool {
		old, _ := ws.documents.Snapshot(source.URI(uri))
		return size >= 0 && size <= workspace.MaxFileText && size <= workspace.MaxRetainedText-(ws.documents.OpenBytes()-len(old.Text()))
	}
	refuseBuffer := func(uri string, version int, rev source.Revision, reason string) {
		ws.documents.Close(source.URI(uri))
		buffers[uri] = buffer{uri: uri, version: version, revision: rev, unavailable: reason}
		recordFileEvent(uri)
		for _, req := range requests {
			req.stop()
		}
		launch(true)
		publish(M{"uri": uri, "version": version, "diagnostics": []analysis.Diagnostic{diag(uri, "INPUT_BUDGET_EXCEEDED", 1, reason)}})
	}
	traceJSON := func(tag string, v any) {
		if traceEnabled {
			b, _ := json.Marshal(v)
			fmt.Fprintln(errOut, tag, string(b))
		}
	}
	startAnalysis := func() {
		defer wt.CatchStop()
		wt.StopIf(shutdown)
		copyBufs, copyRoots, current, selected := maps.Clone(buffers), slices.Clone(roots), epoch, override
		spawn := func(ctx context.Context, stop context.CancelFunc, origin string, fn func(context.Context) completed) {
			ctx, work := newWork(ctx, origin, "", nil, time.Time{})
			go func() {
				defer stop()
				work.Start()
				res := fn(ctx)
				res.work = work
				work.Finish()
				work.Complete(wt.Pick(ctx.Err() != nil, "cancelled", "finished"))
				sendOrDone(results, res, done)
			}()
		}
		if docPd && !docAct {
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			prev := documents
			docPd, docAct, cancelDocument = false, true, stop
			spawn(ctx, stop, "document-background", func(ctx context.Context) completed {
				return analyze(ctx, current, copyRoots, copyBufs, selected, prev, true, "", ws.schemas)
			})
		}
		if !active && pending {
			ctx, stop := context.WithCancel(context.Background())
			events := workEvents
			pending, active, cancel, workEvents = false, true, stop, workspaceEvents{map[string]bool{}, map[string]bool{}, map[string]bool{}}
			spawn(ctx, stop, "workspace-background", func(ctx context.Context) completed {
				return ws.advance(ctx, current, copyRoots, copyBufs, selected, events)
			})
		}
	}
	handleMessage := func(event incoming) {
		m, code, why, ref := event.message, 0, "", (*analysis.Refusal)(nil)
		defer func() { wt.DoIf(code != 0, func() { reject(m.ID, code, why, ref) }) }()
		defer catchRPC(&code, &why, &ref)
		defer wt.CatchStop()
		if m.Method == "" {
			idStr := string(m.ID)
			wt.DoIf(idStr == `"argocd-watch-registration"` && len(m.Error) > 0 && string(m.Error) != "null", func() { fmt.Fprintln(errOut, "file watcher registration failed; using 30-second reconciliation") })
			wt.StopIf(strings.HasPrefix(idStr, `"`+refCandRespPrefix) || slices.Contains([]string{`"argocd-render-output"`, `"argocd-watch-unregister"`, `"argocd-watch-registration"`}, idStr))
		}
		if m.Method == "initialize" {
			failRPC(initialized, -32600, "already initialized")
			p, ok := parseParams(m.Params)
			failRPC(!ok, -32602, "invalid initialize params")
			roots = nil
			for _, u := range append(p.WorkspaceFolders, uriDoc{URI: wt.Pick(len(p.WorkspaceFolders) == 0, p.RootURI, "")}) {
				path, e := workspace.PathFromURI(u.URI)
				wt.AppendIf(&roots, u.URI != "" && e == nil, path)
			}
			failRPC(len(roots) == 0, -32602, "a local workspace root is required")
			override, initialized, canEdit, canWatch, canShowDocument = p.InitializationOptions.TargetVersion, true, p.Capabilities.Workspace.WorkspaceEdit.DocumentChanges, p.Capabilities.Workspace.DidChangeWatchedFiles.DynamicRegistration, p.Capabilities.Window.ShowDocument.Support
			canExplainAction = len(p.Capabilities.TextDocument.CodeAction.CodeActionLiteralSupport) > 0 && string(p.Capabilities.TextDocument.CodeAction.CodeActionLiteralSupport) != "null"
			commands := []string{explainCmd, compatCmd}
			wt.AppendIf(&commands, canExplainAction, refCandCmd)
			wt.AppendIf(&commands, canEdit && renderer != nil, renderCmd)
			caps := M{"textDocumentSync": M{"openClose": true, "change": 2, "save": true}, "hoverProvider": true, "definitionProvider": true, "referencesProvider": true, "documentSymbolProvider": true, "workspaceSymbolProvider": true, "completionProvider": M{}, "executeCommandProvider": M{"commands": commands}, "workspace": M{"workspaceFolders": M{"supported": true, "changeNotifications": true}}}
			wt.SetIf(canEdit || canExplainAction, caps, "codeActionProvider", any(M{"resolveProvider": true}))
			wt.SetIf(canEdit, caps, "renameProvider", any(M{"prepareProvider": true}))
			reply(m.ID, M{"capabilities": caps, "serverInfo": M{"name": "argocd-ls", "version": buildinfo.ServerVersion}})
			return
		}
		failRPC(!initialized, -32002, "server not initialized")
		failRPC(shutdown, -32600, "server is shut down")
		showExplanation, candidateRequest := false, false
		if converted, refusal, handled := referenceCandidateRequest(m, buffers); handled {
			failRPC(refusal != nil, -32801, "", refusal)
			m, candidateRequest = converted, true
		}
		failRPC(m.Method == refCandM && !candidateRequest, -32601, "candidate navigation requires an explicit candidate command")
		if m.Method == "workspace/executeCommand" {
			if converted, refusal, handled := explainRequest(m, buffers); handled {
				failRPC(refusal != nil, -32801, "", refusal)
				m, showExplanation = converted, true
			}
		}
		if p, ok := parseParams(m.Params); m.Method == "codeAction/resolve" && ok && len(p.Command) > 0 {
			if _, refusal, handled := explainRequest(message{Params: p.Command}, buffers); handled {
				failRPC(refusal != nil, -32801, "", refusal)
				reply(m.ID, json.RawMessage(m.Params))
				return
			}
		}
		b, opened := buffers[queryURI(m)]
		failRPC((m.Method == analysisStatusM || m.Method == compatibilityM) && (!opened || b.unavailable != ""), -32602, "", analysis.Refuse("INPUT_UNAVAILABLE", "editor analysis status requires an accepted open buffer"))
		var extraActions []any
		if p, ok := parseParams(m.Params); canExplainAction && ok && m.Method == "textDocument/codeAction" {
			extraActions = explainActions(p, buffers, roots)
			if len(extraActions) > 0 && len(p.Context.Only) > 0 && !slices.ContainsFunc(p.Context.Only, func(k string) bool {
				return k != "source.argocd.explainAnalysis" && k != "source.argocd.explainCompatibility"
			}) {
				reply(m.ID, extraActions)
				return
			}
		}
		switch m.Method {
		case "initialized":
			wt.DoIf(canWatch, func() {
				_ = sendRPC("argocd-watch-registration", "client/registerCapability", M{"registrations": []any{M{"id": "argocd-workspace-files", "method": "workspace/didChangeWatchedFiles", "registerOptions": M{"watchers": []any{M{"globPattern": "**/*", "kind": 7}}}}}})
			})
			launch(true)
		case "shutdown":
			wt.DoIf(canWatch, func() {
				_ = sendRPC("argocd-watch-unregister", "client/unregisterCapability", M{"unregisterations": []any{M{"id": "argocd-workspace-files", "method": "workspace/didChangeWatchedFiles"}}})
			})
			shutdown, epoch = true, epoch+1
			callIf(cancel)
			callIf(cancelDocument)
			for key, req := range requests {
				req.stop()
				reject(json.RawMessage(key), -32800, "server shutting down")
				delete(requests, key)
			}
			reply(m.ID, nil)
		case "textDocument/didOpen":
			p, ok := parseParams(m.Params)
			td := p.TextDocument
			old, existed := buffers[td.URI]
			_, e := workspace.PathFromURI(td.URI)
			wt.StopIf(!ok || e != nil || (existed && td.Version <= old.version))
			if len(td.URI) > 4096 || (!existed && len(buffers) >= 2048) {
				fmt.Fprintln(errOut, "open buffer URI or entry budget exhausted")
			} else if !fitsBuffer(td.URI, len(td.Text)) {
				refuseBuffer(td.URI, td.Version, wt.Pick(existed, old.revision+1, source.Revision(1)), "open buffer text exceeds the 5 MiB file or 128 MiB retained-text budget")
			} else if s, e := acceptBuffer(td.URI, td.Text); e != nil {
				fmt.Fprintln(errOut, e)
			} else {
				buffers[td.URI] = buffer{snapshot: s, version: td.Version, revision: s.Revision()}
				recordFileEvent(td.URI)
				launch(true)
			}
		case "textDocument/didChange":
			p, ok := parseParams(m.Params)
			uri, ver := p.TextDocument.URI, p.TextDocument.Version
			old, existed := buffers[uri]
			wt.StopIf(!ok || !existed || ver <= old.version)
			snap, valid, unavailable, budgetErr, nextRev := old.snapshot, true, old.unavailable != "", "", old.revision+1
			for _, ch := range p.ContentChanges {
				next, e := source.Snapshot{}, error(nil)
				if unavailable {
					if ch.Range != nil || !fitsBuffer(uri, len(ch.Text)) {
						budgetErr, valid = wt.Pick(ch.Range != nil, "buffer unavailable after budget refusal; send a full replacement or close/reopen", "replacement exceeds retained text budget"), false
					} else {
						next, e = source.New(source.URI(uri), nextRev, ch.Text)
						unavailable = false
					}
				} else {
					span := source.Span{End: len(snap.Text())}
					wt.DoIf(ch.Range != nil, func() { span, e = spanFromRange(snap, *ch.Range) })
					if e == nil && !fitsBuffer(uri, len(snap.Text())-(span.End-span.Start)+len(ch.Text)) {
						budgetErr, valid = "replacement exceeds the 5 MiB file or 128 MiB retained-text budget", false
					} else if e == nil {
						next, e = snap.Apply(nextRev, []source.Change{{Range: span, Text: ch.Text}})
					}
				}
				if !valid || e != nil {
					valid = false
					break
				}
				snap, nextRev = next, nextRev+1
			}
			wt.Set(&budgetErr, unavailable && budgetErr == "", "buffer unavailable after budget refusal; send a full replacement or close/reopen")
			if budgetErr != "" {
				refuseBuffer(uri, ver, nextRev, budgetErr)
			} else if !valid {
				fmt.Fprintln(errOut, "rejected invalid incremental edit")
			} else if accepted, err := acceptBuffer(uri, snap.Text()); err != nil {
				refuseBuffer(uri, ver, nextRev, err.Error())
			} else {
				recordFileEvent(uri)
				buffers[uri] = buffer{snapshot: accepted, version: ver, revision: accepted.Revision()}
				launch(true)
			}
		case "textDocument/didClose":
			p, ok := parseParams(m.Params)
			wt.StopIf(!ok)
			uri := p.TextDocument.URI
			_, existed := buffers[uri]
			ws.documents.Close(source.URI(uri))
			recordFileEvent(uri)
			delete(buffers, uri)
			delete(docPublished, uri)
			wt.Call1(existed, publish, M{"uri": uri, "diagnostics": []analysis.Diagnostic{}, "x-argocd-analysis-scope": "document"})
			launch(existed)
		case "textDocument/didSave", "workspace/didChangeWatchedFiles":
			p, _ := parseParams(m.Params)
			changedRoots := map[string]bool{}
			for _, u := range append(p.Changes, p.TextDocument) {
				if u.URI != "" {
					path, _ := workspace.PathFromURI(u.URI)
					changedRoots[workspace.Owner(roots, path)] = true
					recordFileEvent(u.URI)
				}
			}
			wt.Each(wt.Pick(len(changedRoots) == 0, roots, nil), func(r string) { changedRoots[r], workEvents.reconcile[r] = true, true })
			for r := range changedRoots {
				diskGen[r]++
			}
			launch(false)
		case "workspace/didChangeWorkspaceFolders":
			prevRoots := slices.Clone(roots)
			p, ok := parseParams(m.Params)
			wt.StopIf(!ok)
			for _, f := range p.Event.Removed {
				if path, e := workspace.PathFromURI(f.URI); e == nil {
					ws.invalidateRoot(path)
					roots = slices.DeleteFunc(roots, func(r string) bool { return r == path })
				}
			}
			for _, f := range p.Event.Added {
				if path, e := workspace.PathFromURI(f.URI); e == nil {
					ws.invalidateRoot(path)
					workEvents.reset[path] = true
					wt.AppendIf(&roots, !slices.Contains(roots, path), path)
				}
			}
			sortRootsDesc(roots)
			for uri := range published {
				if path, _ := workspace.PathFromURI(uri); workspace.Owner(roots, path) == "" {
					publish(M{"uri": uri, "diagnostics": []analysis.Diagnostic{}})
					delete(published, uri)
				}
			}
			launch(!slices.Equal(prevRoots, roots))
		case "workspace/didChangeConfiguration":
			p, ok := parseParams(m.Params)
			wt.StopIf(!ok)
			changed := override != p.Settings.TargetVersion
			override = p.Settings.TargetVersion
			wt.Each(roots, func(r string) { wt.SetIf(changed, workEvents.reset, r, true) })
			launch(changed)
		case "workspace/executeCommand":
			_, args, ok := parseCmd[renderArgument](m.Params, renderCmd)
			failRPC(renderer == nil || !ok || len(args) != 1, -32602, "unsupported render command")
			failRPC(renderBusy, -32803, "render-check is already running")
			_, dup := requests[string(m.ID)]
			failRPC(dup, -32600, "duplicate request id")
			ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
			requests[string(m.ID)], renderBusy = pendingQuery{ctx: ctx, stop: stop}, true
			copied, selRoots, target, rEvents := maps.Clone(buffers), slices.Clone(roots), override, ws.renderEvents(roots)
			go func() {
				res, proof, err := RenderResult{}, (*renderProof)(nil), error(nil)
				func() {
					defer wt.Catch(&err)
					req := wt.Must(renderCurrent(ctx, args[0], copied, selRoots, target, rEvents, true))
					proof = &renderProof{args[0], req, target, map[string]uint64{}}
					for uri, b := range copied {
						path, e := workspace.PathFromURI(uri)
						wt.SetIf(e == nil && renderInput(req, path), proof.opened, uri, uint64(b.revision))
					}
					req.Source = &workspace.RenderSourceIdentity{URI: args[0].URI, Version: args[0].Version, Revision: args[0].Revision, SHA256: sha256Text(copied[args[0].URI].snapshot.Text())}
					res = wt.Must(renderer(ctx, req))
				}()
				sendOrDone(rendered, renderResponse{ctx, m.ID, res, proof, err}, done)
			}()
		case analysisStatusM, compatibilityM, refCandM, "textDocument/codeAction", "codeAction/resolve", "textDocument/definition", "textDocument/references", "textDocument/documentSymbol", "textDocument/hover", "textDocument/completion", "workspace/symbol", "textDocument/prepareRename", "textDocument/rename":
			key := string(m.ID)
			_, dup := requests[key]
			failRPC(dup, -32600, "duplicate request id")
			slots := wt.Pick(slices.Contains([]string{analysisStatusM, compatibilityM, refCandM, "textDocument/codeAction", "codeAction/resolve", "textDocument/rename", "textDocument/prepareRename", "workspace/symbol", "textDocument/references"}, m.Method), editSlots, readSlots)
			select {
			case slots <- struct{}{}:
			default:
				failRPC(true, -32803, "request capacity is busy; retry the current request")
			}
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			ctx, work := newWork(ctx, "request", m.Method, m.ID, event.received)
			requests[key] = pendingQuery{work, ctx, stop}
			input, localIn, current, selected, qRoots, copied, qDisk, editable, canCands := latest, documents, epoch, override, slices.Clone(roots), maps.Clone(buffers), maps.Clone(diskGen), canEdit, canExplainAction
			go func() {
				res, terminal := queryResult{}, "finished"
				work.Start()
				defer func() {
					<-slots
					work.Release(terminal)
					wt.Call3(res.ctx != nil, sendOrDone[queryResult], queries, res, done)
				}()
				res = runQueryWorker(ctx, ws, compat, m, input, localIn, copied, qRoots, selected, qDisk, current, editable, canCands, traceEnabled, showExplanation, extraActions)
				wt.Set3(&res.code, &res.why, &terminal, ctx.Err() != nil, -32800, "request cancelled", "cancelled")
				wt.Set(&terminal, ctx.Err() == nil && res.code != 0, "refused")
				work.Finish()
			}()
		case "$/cancelRequest":
			p, ok := parseParams(m.Params)
			req, has := requests[string(p.ID)]
			wt.StopIf(!ok || !has)
			req.work.Cancel()
			req.stop()
			delete(requests, string(p.ID))
			reject(p.ID, -32800, "request cancelled")
			req.work.Reply("cancelled")
		case "$/setTrace":
		default:
			failRPC(true, -32601, "method is not implemented")
		}
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ready:
			ready = nil
			startAnalysis()
		case <-ticker.C:
			wt.Each(wt.Pick(initialized && !shutdown, roots, nil), func(r string) { diskGen[r]++; workEvents.reconcile[r] = true })
			wt.Call1(initialized && !shutdown, launch, false)
		case r := <-rendered:
			renderBusy = false
			if req, ok := requests[string(r.id)]; ok && req.ctx == r.ctx {
				preflightNotice := r.err != nil && r.proof == nil && r.ctx.Err() == nil
				wt.Set(&r.err, r.err == nil && !r.proof.valid(r.ctx, buffers, roots, override, ws.renderEvents(roots)), fmt.Errorf("render inputs changed while running; request a fresh render action"))
				req.stop()
				delete(requests, string(r.id))
				if r.err != nil {
					reject(r.id, -32803, r.err.Error())
					wt.Call2(preflightNotice, showMsg, 2, "Argo CD render-check: "+r.err.Error())
				} else {
					reply(r.id, r.result)
					showMsg(3, r.result.Message)
					wt.DoIf(canShowDocument, func() {
						_ = sendRPC("argocd-render-output", "window/showDocument", M{"uri": workspace.FileURI(r.result.Output), "takeFocus": true})
					})
				}
			}
		case q := <-queries:
			wt.Call2(q.trace != "", func(w io.Writer, s string) { fmt.Fprint(w, s) }, errOut, q.trace)
			key := string(q.id)
			req, ok := requests[key]
			if !ok || req.ctx != q.ctx {
				continue
			}
			req.stop()
			delete(requests, key)
			if shutdown || (q.epoch != epoch && (q.proof == nil || q.candidateProof != nil)) || (q.editGeneration != nil && *q.editGeneration != editGeneration) || (q.proof != nil && !q.proof.valid(buffers, roots, override, diskGen)) || (q.candidateProof != nil && !q.candidateProof.valid(buffers, roots, override, diskGen)) || (q.symbolProof != nil && !ws.symbolsValid(q.symbolProof)) {
				reject(q.id, -32801, "analysis changed", analysis.Refuse("STALE_INPUT", "analysis changed"))
				req.work.Reply("stale")
				continue
			}
			if q.code != 0 {
				reject(q.id, q.code, q.why, q.refusal)
				req.work.Reply("refused")
				continue
			}
			reply(q.id, q.answer)
			req.work.Reply("delivered")
			if q.candidateLoc != nil {
				err := wt.Pick(canShowDocument, func() error {
					return sendRPC(refCandRespPrefix+string(q.id), "window/showDocument", M{"uri": q.candidateLoc.URI, "selection": q.candidateLoc.Range, "takeFocus": true})
				}, func() error { return sendRPC(nil, "window/showMessage", M{"type": 3, "message": q.candidateMsg}) })()
				if err != nil {
					fmt.Fprintln(errOut, "candidate navigation delivery failed:", err)
					return 2
				}
			}
			wt.Call2(q.explainMsg != "", showMsg, 3, q.explainMsg)
		case res := <-results:
			wt.Set(&docAct, res.documentOnly, false)
			wt.Set2(&active, &editGeneration, !res.documentOnly, false, editGeneration+uint64(wt.B2i(!res.unchIn)))
			pending = pending || res.more
			wt.Call1((pending && !active) || (docPd && !docAct), arm, time.Millisecond)
			if res.epoch != epoch || shutdown {
				res.work.Publish("discarded")
				if !shutdown && !res.documentOnly && len(res.publications) > 0 {
					for _, clr := range ws.retryPublications(res.publications, buffers) {
						publish(M{"uri": clr.uri, "diagnostics": clr.diagnostics})
						delete(published, clr.uri)
					}
					pending = true
					arm(time.Millisecond)
				}
				traceJSON("argocd-analysis-discarded", res.stats.toMap())
				continue
			}
			res.work.Publish("accepted")
			if res.documentOnly {
				traceJSON("argocd-document-analysis", res.stats.toMap())
				nextPub, targets := map[string]publication{}, map[string]workspace.Target{}
				for _, sc := range res.scopes {
					wt.Each(sc.files, func(f workspace.File) { targets[string(f.Snapshot.URI())] = stripTarget(f.Target) })
				}
				for _, p := range res.publications {
					cur, opened := buffers[p.uri]
					stronger, prev := published[p.uri], docPublished[p.uri]
					_, ok := docPublished[p.uri]
					wt.Call1((!ok || !reflect.DeepEqual(prev, p)) && !(opened && stronger.hasInput && stronger.revision == cur.revision && stronger.target == targets[p.uri]), publish, M{"uri": p.uri, "version": p.version, "diagnostics": p.diagnostics, "x-argocd-analysis-scope": "document"})
					nextPub[p.uri] = p
				}
				docPublished, documents = nextPub, res
				continue
			}
			res.editGeneration = editGeneration
			latest = res
			traceJSON("argocd-analysis", res.stats.toMap())
			last := map[string]publication{}
			wt.Each(recoverDocumentPublications(res, documents, roots, buffers), func(p publication) { wt.SetIf(p.uri != "", last, p.uri, p) })
			for _, uri := range slices.Sorted(maps.Keys(last)) {
				pub := last[uri]
				pub.version = optVer(buffers, pub.uri)
				publish(M{"uri": pub.uri, "version": pub.version, "diagnostics": pub.diagnostics, "x-argocd-analysis-scope": cmp.Or(pub.phase, "workspace")})
				retained := false
				ws.withRLock(func() { retained = ws.files[source.URI(pub.uri)] != nil })
				wt.DelIf(pub.version == nil && len(pub.diagnostics) == 0 && !retained, published, pub.uri)
			}
		case event := <-messages:
			if event.err != nil {
				wt.Call2(event.err != io.EOF, func(w io.Writer, e error) { fmt.Fprintln(w, e) }, errOut, event.err)
				wt.Call2(!shutdown, func(w io.Writer, s string) { fmt.Fprintln(w, s) }, errOut, "LSP ended before shutdown")
				return wt.Pick(shutdown, 0, 2)
			}
			if event.message.Method == "exit" {
				return wt.Pick(shutdown, 0, 2)
			}
			handleMessage(event)
		}
	}
}
func runQueryWorker(ctx context.Context, ws *workspaceIndex, compat *analysis.CompatibilityAnalyzer, m message, input, localInput completed, copied map[string]buffer, queryRoots []string, selected string, queryDisk map[string]uint64, current uint64, editable, canCandidates, traceEnabled, showExplanation bool, extraActions []any) (res queryResult) {
	trace, localRename, localAnswer := bytes.Buffer{}, false, false
	res = queryResult{ctx: ctx, id: m.ID, epoch: current}
	switch m.Method {
	case compatibilityM:
		rep, msg, in, err := explainCompatibility(ctx, compat, m, localInput, copied, queryRoots, selected, wt.Pick[io.Writer](traceEnabled, &trace, nil))
		input = in
		if err != nil {
			res.code, res.why, input.refusal = -32803, err.Error(), analysis.ExplainRefusal(err)
		} else {
			res.answer, res.explainMsg, res.proof = rep, wt.Pick(showExplanation, msg, ""), newReadProof(m, input, copied, queryRoots, selected, queryDisk)
			res.proof.localize(queryURI(m))
		}
	case refCandM:
		res.answer, res.candidateLoc, res.candidateMsg, res.candidateProof, input.refusal = ws.resolveReferenceCandidate(ctx, m, copied, queryRoots, selected, queryDisk)
		wt.DoIf(input.refusal != nil, func() { res.code, res.why = -32801, input.refusal.Message })
	case analysisStatusM:
		input = ws.query(ctx, m, input, localInput, copied, queryRoots, selected, current)
		rep, repMsg, _, cProof, err := ws.referenceCandidates(ctx, m, copied, queryRoots, selected, queryDisk)
		status, msg := ws.explainAnalysis(ctx, m, &input, copied, queryRoots, editable, rep, repMsg)
		wt.Set3(&res.code, &res.why, &input.refusal, err != nil, -32801, fmt.Sprint(err), analysis.Refuse("STALE_INPUT", "Candidate inputs changed; retry the current selection."))
		wt.Set(&res.explainMsg, err == nil && showExplanation, msg)
		res.candidateProof, res.answer, res.proof = cProof, status, newReadProof(m, input, copied, queryRoots, selected, queryDisk)
	case "workspace/symbol":
		if p, ok := parseParams(m.Params); !ok {
			res.code, res.why = -32602, "invalid workspace symbol parameters"
		} else {
			ans, sp, complete, err := ws.workspaceSymbols(ctx, p.Query)
			res.answer, res.symbolProof = ans, sp
			wt.Set2(&res.code, &res.why, err != nil, wt.Pick(errors.Is(err, index.ErrQueryChanged), -32801, -32803), fmt.Sprint(err))
			wt.Call1(traceEnabled, func(c bool) { fmt.Fprintf(&trace, "argocd-workspace-symbols complete=%t\n", c) }, complete)
		}
	case "textDocument/prepareRename", "textDocument/rename":
		input = ws.query(ctx, m, input, localInput, copied, queryRoots, selected, current)
		if res.answer, res.code, res.why, localRename = ws.renameRequest(ctx, m, &input, copied, editable); res.code == 0 {
			res.proof = newReadProof(m, input, copied, queryRoots, selected, queryDisk)
			wt.Call1(localRename, res.proof.localize, queryURI(m))
		}
	case "textDocument/codeAction", "codeAction/resolve":
		p, ok := parseParams(m.Params)
		if m.Method == "textDocument/codeAction" && ok && len(p.Context.Only) > 0 && !slices.ContainsFunc(p.Context.Only, func(k string) bool { return k != refCandKind }) {
			res.answer = []any{}
		} else {
			input = ws.query(ctx, m, input, localInput, copied, queryRoots, selected, current)
			for i := range input.scopes {
				wt.Set(&input.scopes[i].options.Trace, traceEnabled, io.Writer(&trace))
			}
			if res.answer, res.code, res.why = fixRequest(ctx, m, input, copied, current, editable, queryRoots, selected, ws.renderEvents(queryRoots)); res.code == 0 {
				res.proof = newReadProof(m, input, copied, queryRoots, selected, queryDisk)
				isLocalFix := func(c string) bool { return c == "FIX_FIELD_NAME" || c == "FIX_ENUM_VALUE" }
				localFix := wt.Pick(m.Method == "codeAction/resolve", ok && isLocalFix(p.Data.FixCode), false)
				if actions, okA := res.answer.([]any); m.Method != "codeAction/resolve" && okA {
					localFix = !slices.ContainsFunc(actions, func(act any) bool {
						v, ok1 := act.(M)
						d, ok2 := v["data"].(fixData)
						return !ok1 || !ok2 || !isLocalFix(d.FixCode)
					})
				}
				wt.Call1(localFix, res.proof.localize, queryURI(m))
				fp, _ := workspace.PathFromURI(queryURI(m))
				gen := input.editGeneration
				wt.Set(&res.editGeneration, res.proof == nil && filepath.Base(fp) == ".argocd-ls.yaml", &gen)
			}
			if actions, ok := res.answer.([]any); len(extraActions) > 0 && res.code == 0 && ok {
				res.answer = append(actions, extraActions...)
			} else if len(extraActions) > 0 && res.code == -32801 {
				res.answer, res.code, res.why = extraActions, 0, ""
			}
			wt.Set(&input.refusal, res.code == -32801, analysis.Refuse("STALE_INPUT", res.why))
		}
	default:
		fresh := ws.query(ctx, m, input, localInput, copied, queryRoots, selected, current)
		if res.answer, res.code, res.why, localAnswer = readRequest(ctx, m, fresh, current, queryRoots); res.code == 0 {
			res.proof = newReadProof(m, fresh, copied, queryRoots, selected, queryDisk)
			_, opened := copied[queryURI(m)]
			wt.Call1(localAnswer && opened, res.proof.localize, queryURI(m))
		}
		if traceEnabled && res.proof != nil {
			b, _ := json.Marshal(M{"method": m.Method, "epoch": fresh.epoch, "root": res.proof.root, "dependencyFiles": len(res.proof.files), "knownFiles": len(res.proof.knownFiles), "diskGeneration": res.proof.diskGeneration})
			fmt.Fprintln(&trace, "argocd-read-proof", string(b))
		}
	}
	if p, ok := parseParams(m.Params); m.Method == "textDocument/codeAction" && canCandidates && ok && (len(p.Context.Only) == 0 || slices.ContainsFunc(p.Context.Only, func(k string) bool { return refCandKind == k || strings.HasPrefix(refCandKind, k+".") })) && res.code == 0 {
		if _, _, args, cProof, err := ws.referenceCandidates(ctx, m, copied, queryRoots, selected, queryDisk); err != nil {
			res.code, res.why, input.refusal = -32801, err.Error(), analysis.Refuse("STALE_INPUT", "Candidate inputs changed; request actions again.")
		} else if actions, ok := res.answer.([]any); ok {
			res.answer, res.candidateProof = append(actions, wt.Map(args, referenceCandidateAction)...), cProof
		}
	}
	res.refusal, res.trace = input.refusal, trace.String()
	return res
}
func recoverDocumentPublications(result, documents completed, roots []string, buffers map[string]buffer) []publication {
	if documents.err != nil {
		return result.publications
	}
	checked, pubs := map[string]source.Revision{}, slices.Clone(result.publications)
	wt.Each(documents.scopes, func(sc scopeResult) {
		wt.Each(sc.files, func(f workspace.File) { checked[string(f.Snapshot.URI())] = f.Snapshot.Revision() })
	})
	for i, failed := range pubs {
		if !slices.ContainsFunc(failed.diagnostics, func(d analysis.Diagnostic) bool {
			return d.Code == "ANALYSIS_INCOMPLETE" || d.Code == "INPUT_BUDGET_EXCEEDED"
		}) {
			continue
		}
		for _, local := range documents.publications {
			cur, open := buffers[local.uri]
			if path, err := workspace.PathFromURI(local.uri); local.uri == failed.uri && open && cur.unavailable == "" && checked[local.uri] == cur.snapshot.Revision() && err == nil && workspace.Owner(roots, path) != "" {
				merged := slices.Clone(local.diagnostics)
				wt.Each(failed.diagnostics, func(d analysis.Diagnostic) {
					wt.AppendIf(&merged, !slices.ContainsFunc(merged, func(ex analysis.Diagnostic) bool { return reflect.DeepEqual(ex, d) }), d)
				})
				pubs[i].diagnostics = merged
			}
		}
	}
	return pubs
}
func analyzeDocuments(ctx context.Context, epoch uint64, roots []string, buffers map[string]buffer, override string, previous completed, documentURI string) completed {
	return analyze(ctx, epoch, roots, buffers, override, previous, true, documentURI, nil)
}
func analyze(ctx context.Context, epoch uint64, roots []string, buffers map[string]buffer, override string, previous completed, documentOnly bool, documentURI string, schemas *analysis.SchemaCache) (result completed) {
	started := time.Now()
	defer func() { result.stats.ElapsedMilliseconds = time.Since(started).Milliseconds() }()
	defer wt.CatchStop()
	result = completed{epoch: epoch, failures: map[string]error{}, documentOnly: documentOnly, stats: runStats{FullScan: !documentOnly, Scope: wt.Pick(documentOnly, "document-pass", "diagnostic-pass")}}
	chkCtx := func(uri string) { wt.SetStop2(&result.err, &result.failureURI, ctx.Err() != nil, ctx.Err(), uri) }
	chkCtx("")
	oldPubs, seen, analyzer, cachedDoc := map[string]publication{}, map[string]bool{}, retainedAnalyzer(previous, nil, schemas), source.URI("")
	wt.Each(wt.Pick(previous.err == nil, previous.publications, nil), func(p publication) { oldPubs[p.uri] = p })
	remaining, openFiles, resolver, selectedFile, resolvedPaths, selectedRoots := workspace.MaxRetainedText, map[string]source.Snapshot{}, workspace.NewPathResolver(), "", make(map[string]string, len(buffers)), map[string]bool{}
	wt.DoIf(documentURI != "", func() { selectedFile, _ = resolver.PathFromURI(documentURI) })
	for uri, b := range buffers {
		remaining -= len(b.snapshot.Text())
		wt.SetStop2(&result.err, &result.failureURI, remaining < 0, error(&workspace.Error{Code: "INPUT_BUDGET_EXCEEDED", Message: "open buffer text exceeds 128 MiB"}), uri)
		if file, err := resolver.PathFromURI(uri); err == nil {
			resolvedPaths[uri] = file
			root := workspace.Owner(roots, file)
			wt.SetIf(documentOnly && (documentURI == "" || file == selectedFile) && root != "", selectedRoots, root, true)
		}
	}
	roots = slices.Clone(roots)
	wt.DoIf(documentOnly, func() { roots = slices.DeleteFunc(roots, func(r string) bool { return !selectedRoots[r] }) })
	selectedConfig := wt.Pick(documentURI != "", configFile(workspace.Owner(roots, selectedFile)), "")
	for uri, b := range buffers {
		if file, ok := resolvedPaths[uri]; documentURI == "" || file == selectedFile || file == selectedConfig {
			if b.unavailable != "" {
				result.failures[workspace.Owner(roots, file)] = &workspace.Error{Code: "INPUT_BUDGET_EXCEEDED", Message: b.unavailable}
				result.publications = append(result.publications, publication{"", uri, optVer(buffers, uri), []analysis.Diagnostic{diag(uri, "INPUT_BUDGET_EXCEEDED", 1, b.unavailable)}})
			} else {
				wt.SetIf(ok, openFiles, file, b.snapshot)
			}
		}
	}
	sortRootsDesc(roots)
rootLoop:
	for _, root := range roots {
		if result.failures[root] != nil {
			continue
		}
		cp, configURI, config := [3]int{len(result.inputs), len(result.scopes), len(result.publications)}, workspace.FileURI(configFile(root)), (*string)(nil)
		result.stats.Root, result.stats.Phase = root, "acquisition"
		if cfgPath, _ := workspace.PathFromURI(configURI); openFiles[cfgPath].URI() != "" {
			snap := openFiles[cfgPath]
			t := snap.Text()
			configURI, config = string(snap.URI()), &t
		}
		wt.AppendIf(&result.stats.AcquisitionRoots, !documentOnly, root)
		beforeRem := remaining
		input, err := wt.Pick(documentOnly, workspace.LoadOpenBuffers, workspace.LoadBuffers)(ctx, root, override, config, openFiles, roots, &remaining)
		result.stats.DiskReads, input.AcquisitionReads = result.stats.DiskReads+input.AcquisitionReads, 0
		if err != nil {
			remaining = beforeRem
			chkCtx(configURI)
			result.failRoot(cp, root, configURI, buffers, err)
			continue
		}
		result.stats.RepositoryDecodes, input.RepositoryDecodes = result.stats.RepositoryDecodes+input.RepositoryDecodes, 0
		result.inputs = append(result.inputs, input)
		for _, snap := range input.Skipped {
			uri := string(snap.URI())
			wt.AppendIf(&result.publications, buffers[uri].snapshot.URI() != "" && analysis.HelmSourceOwned(ctx, snap), publication{"", uri, optVer(buffers, uri), []analysis.Diagnostic{diag(uri, "HELM_UNRENDERED", 3, helmUnrenderedMsg)}})
		}
		scopeFiles, priorScopes := map[string][]workspace.File{}, map[string]*scopeResult{}
		wt.Each(input.Targets, func(t workspace.Target) { scopeFiles[t.Scope] = nil })
		for _, f := range input.Files {
			if uri := string(f.Snapshot.URI()); !seen[uri] {
				seen[uri], scopeFiles[f.Target.Scope] = true, append(scopeFiles[f.Target.Scope], f)
			}
		}
		for _, oldIn := range wt.Pick(previous.err == nil, previous.inputs, nil) {
			if oldIn.Root == input.Root && oldIn.Complete == input.Complete && reflect.DeepEqual(oldIn.Config, input.Config) && reflect.DeepEqual(oldIn.LocalPaths, input.LocalPaths) {
				for i := range previous.scopes {
					wt.SetIf(previous.scopes[i].root == root, priorScopes, previous.scopes[i].scope, &previous.scopes[i])
				}
				break
			}
		}
		for _, scope := range slices.Sorted(maps.Keys(scopeFiles)) {
			curFiles := scopeFiles[scope]
			if documentOnly && len(curFiles) == 0 {
				continue
			}
			result.stats.Phase = "schema"
			slices.SortFunc(curFiles, func(a, b workspace.File) int { return cmp.Compare(a.Snapshot.URI(), b.Snapshot.URI()) })
			chkCtx(configURI)
			docs, checks, priorScope, priorFiles, incomplete, firstPub := []analysis.Document{}, map[source.URI]analysis.Result{}, priorScopes[scope], map[source.URI]workspace.File{}, false, len(result.publications)
			wt.DoIf(priorScope != nil, func() { wt.Each(priorScope.files, func(f workspace.File) { priorFiles[f.Snapshot.URI()] = f }) })
			for _, f := range curFiles {
				uri := string(f.Snapshot.URI())
				chkCtx(uri)
				wt.DoIf(documentOnly, analyzer.BeginFile)
				checked, reused := analysis.Result{}, false
				if oldF, ok := priorFiles[f.Snapshot.URI()]; priorScope != nil && ok && oldF.Snapshot.URI() == f.Snapshot.URI() && oldF.Path == f.Path && oldF.Target == f.Target && oldF.Output == f.Output && oldF.Snapshot.Revision() == f.Snapshot.Revision() && oldF.Snapshot.Text() == f.Snapshot.Text() {
					if old, ok := priorScope.checked[f.Snapshot.URI()]; ok && analyzer.ReuseProjections(old.Documents) {
						wt.Add(ctx, "factsRestored", int64(len(old.Documents)))
						wt.Add(ctx, "resultCacheHits", 1)
						checked, reused = old, true
					} else if pub, ok := oldPubs[uri]; documentOnly && documentURI == "" && previous.documentOnly && ok {
						checked, reused = analysis.Result{Diagnostics: pub.diagnostics, Incomplete: true}, true
					}
				}
				if !reused {
					checked, err = analyzer.Analyze(ctx, f.Snapshot, f.Target.Version)
					result.stats.ParsedFiles++
				}
				if err != nil {
					chkCtx(uri)
					result.failRoot(cp, root, uri, buffers, err)
					remaining = beforeRem
					wt.Each(input.Files, func(rf workspace.File) { delete(seen, string(rf.Snapshot.URI())) })
					analyzer = retainedAnalyzer(previous, result.scopes, schemas)
					continue rootLoop
				}
				diags := checked.Diagnostics
				if documentOnly {
					limited := false
					diags, limited = boundedDiagnostics(checked.Diagnostics)
					incomplete = incomplete || limited
					wt.Set(&cachedDoc, cachedDoc == "" && len(checked.Documents) > 0, f.Snapshot.URI())
					wt.Set(&checked.Documents, cachedDoc != f.Snapshot.URI(), nil)
					wt.SetIf(cachedDoc == f.Snapshot.URI(), checks, f.Snapshot.URI(), checked)
				} else {
					checks[f.Snapshot.URI()] = checked
				}
				incomplete, docs = incomplete || checked.Incomplete, append(docs, checked.Documents...)
				result.publications = append(result.publications, publication{"", uri, optVer(buffers, uri), diags})
			}
			opts := analysis.DomainOptions{LocalPaths: input.LocalPaths, ControlPlaneNamespace: input.Config.ControlPlaneNamespace, ReferencePolicy: input.Config.ReferencePolicy, Complete: input.Complete && !incomplete && !strings.HasPrefix(scope, "isolated:")}
			result.scopes = append(result.scopes, scopeResult{checks, input.Root, scope, curFiles, docs, opts})
			if !documentOnly {
				result.stats.Phase, result.stats.DomainDocuments, opts.Context = "domain", result.stats.DomainDocuments+len(docs), ctx
				for _, d := range analysis.Domain(docs, opts) {
					if i := slices.IndexFunc(result.publications[firstPub:], func(p publication) bool { return p.uri == d.URI }); i >= 0 {
						result.publications[firstPub+i].diagnostics = append(result.publications[firstPub+i].diagnostics, d)
					}
				}
				chkCtx(configURI)
			}
		}
	}
	pubURIs := map[string]bool{}
	wt.Each(result.publications, func(p publication) { pubURIs[p.uri] = true })
	for uri := range buffers {
		path, ok := resolvedPaths[uri]
		wt.AppendIf(&result.publications, ok && !pubURIs[uri] && (documentURI == "" || path == selectedFile || path == selectedConfig) && workspace.Owner(roots, path) != "", publication{"", uri, optVer(buffers, uri), []analysis.Diagnostic{}})
	}
	result.err = ctx.Err()
	return
}
func (result *completed) failRoot(cp [3]int, root, uri string, buffers map[string]buffer, err error) {
	clear(result.inputs[cp[0]:])
	clear(result.scopes[cp[1]:])
	clear(result.publications[cp[2]:])
	result.inputs, result.scopes, result.publications, result.failures[root] = result.inputs[:cp[0]], result.scopes[:cp[1]], append(result.publications[:cp[2]], publication{"", uri, optVer(buffers, uri), []analysis.Diagnostic{inputDiagnostic(uri, err)}}), err
}
func retainedAnalyzer(previous completed, retained []scopeResult, schemas *analysis.SchemaCache) *analysis.Analyzer {
	a := newAnalyzer(schemas)
	wt.Each(wt.Pick(previous.err == nil, previous.scopes, nil), func(sc scopeResult) { a.ReuseSchemas(sc.documents) })
	wt.Each(retained, func(sc scopeResult) { a.ReuseSchemas(sc.documents); a.ReuseProjections(sc.documents) })
	return a
}
func readMessage(reader *bufio.Reader) (m message, err error) {
	defer wt.Catch(&err)
	length, headers := -1, 0
	for line := wt.Must(reader.ReadSlice('\n')); ; line = wt.Must(reader.ReadSlice('\n')) {
		headers += len(line)
		wt.Reqf(headers <= 8192, "LSP headers too large")
		text := strings.TrimSpace(string(line))
		if text == "" {
			break
		}
		k, v, ok := strings.Cut(text, ":")
		wt.Reqf(ok, "invalid LSP header")
		if strings.EqualFold(k, "Content-Length") {
			wt.Reqf(length < 0, "duplicate Content-Length")
			length = wt.Must(strconv.Atoi(strings.TrimSpace(v)))
		}
	}
	wt.Reqf(length >= 0 && length <= 10<<20, "invalid LSP message length")
	body := make([]byte, length)
	wt.Must(io.ReadFull(reader, body))
	return m, json.Unmarshal(body, &m)
}
func fixRequest(ctx context.Context, m message, latest completed, buffers map[string]buffer, epoch uint64, canEdit bool, roots []string, override string, events map[string]uint64) (answer any, code int, why string) {
	defer wt.CatchStop()
	defer catchRPC(&code, &why, nil)
	if p, ok := parseParams(m.Params); m.Method == "codeAction/resolve" && ok {
		if _, args, ok := parseCmd[renderArgument](p.Command, renderCmd); ok {
			failRPC(len(args) != 1, -32602, "invalid render action")
			req, err := renderCurrent(ctx, args[0], buffers, roots, override, events, false)
			failRPC(err != nil, -32801, fmt.Sprint(err))
			return renderAction(req, args[0]), 0, ""
		}
	}
	if res, st, msg, handled := pinRequest(ctx, m, latest, buffers, epoch, canEdit, roots, override); handled {
		return res, st, msg
	}
	if m.Method == "textDocument/codeAction" {
		wt.SetStop(&answer, !canEdit, any([]any{}))
		failRPC(latest.epoch != epoch || latest.err != nil, -32801, "analysis changed")
		p, ok := parseParams(m.Params)
		failRPC(!ok, -32602, "invalid codeAction params")
		b, ok := buffers[p.TextDocument.URI]
		wt.SetStop(&answer, !ok, any([]any{}))
		actions := append([]any{}, renderActions(ctx, p.TextDocument.URI, buffers, roots, override, events)...)
		for _, sc := range latest.scopes {
			for _, doc := range sc.documents {
				if span, err := spanFromRange(doc.Snapshot, p.Range); string(doc.Snapshot.URI()) == p.TextDocument.URI && err == nil {
					for _, fix := range analysis.FixCandidatesInRange(ctx, doc, sc.documents, sc.options, span) {
						r := fix.Plan.Replacements[0]
						wt.AppendIf(&actions, r.Span.Start <= span.End && r.Span.End >= span.Start, any(M{"title": fix.Title, "kind": "quickfix", "data": fixData{URI: p.TextDocument.URI, Revision: uint64(b.snapshot.Revision()), Target: doc.Target, InputTarget: inputTarget(latest, p.TextDocument.URI), FixCode: fix.Code, Start: r.Span.Start, End: r.Span.End, NewText: r.NewText}}))
					}
				}
			}
		}
		return actions, 0, ""
	}
	if m.Method == "codeAction/resolve" {
		action := M{}
		env, ok := parseParams(m.Params)
		failRPC(json.Unmarshal(m.Params, &action) != nil || !ok, -32602, "invalid action")
		data := env.Data
		b, ok := buffers[data.URI]
		failRPC(!canEdit || !ok || data.InputTarget != inputTarget(latest, data.URI) || latest.epoch != epoch || latest.err != nil || data.Revision != uint64(b.snapshot.Revision()), -32801, "code action is stale")
		for _, sc := range latest.scopes {
			for _, doc := range sc.documents {
				if string(doc.Snapshot.URI()) == data.URI && doc.Target == data.Target {
					for _, fix := range analysis.ResolveFix(ctx, doc, sc.documents, sc.options, source.Span{Start: data.Start, End: data.End}, data.FixCode, data.NewText) {
						if r := fix.Plan.Replacements[0]; fix.Code == data.FixCode && r.Span.Start == data.Start && r.Span.End == data.End && r.NewText == data.NewText {
							action["edit"] = M{"documentChanges": []any{docChange(data.URI, b.version, replacementEdit(doc.Snapshot, r.Span, r.NewText))}}
							return action, 0, ""
						}
					}
				}
			}
		}
		failRPC(true, -32801, "action is no longer safe")
	}
	return nil, 0, ""
}
func readRequest(ctx context.Context, m message, latest completed, epoch uint64, roots []string) (answer any, code int, why string, localAnswer bool) {
	defer catchRPC(&code, &why, nil)
	failRPC(latest.epoch != epoch || latest.err != nil, -32801, "analysis input changed; retry after current diagnostics")
	p, ok := parseParams(m.Params)
	failRPC(!ok, -32602, "invalid query params")
	uri := p.TextDocument.URI
	if file, err := workspace.PathFromURI(uri); err == nil {
		failure := latest.failures[workspace.Owner(roots, file)]
		failRPC(failure != nil, -32801, "analysis input unavailable: "+fmt.Sprint(failure))
	}
	wt.Set(&answer, m.Method != "textDocument/hover", any([]any{}))
	for _, sc := range latest.scopes {
		found := slices.ContainsFunc(sc.documents, func(d analysis.Document) bool { return string(d.Snapshot.URI()) == uri }) || (m.Method == "textDocument/completion" && slices.ContainsFunc(sc.files, func(f workspace.File) bool { return string(f.Snapshot.URI()) == uri }))
		if i := slices.IndexFunc(sc.files, func(f workspace.File) bool { return string(f.Snapshot.URI()) == uri }); m.Method == "textDocument/definition" && latest.incremental == nil && i >= 0 {
			if rec := analysis.RecoverProjectUse(ctx, sc.files[i].Snapshot, sc.files[i].Target.Version, p.Position); rec != nil {
				sc.documents, found = append(slices.Clone(sc.documents), *rec), true
			}
		}
		if !found {
			continue
		}
		switch m.Method {
		case "textDocument/definition":
			answer = analysis.Definition(sc.documents, sc.options, uri, p.Position)
		case "textDocument/references":
			failRPC(!sc.options.Complete, -32801, "workspace discovery is incomplete; target uniqueness is unproved")
			answer = analysis.References(sc.documents, sc.options, uri, p.Position, p.Context.IncludeDeclaration)
		case "textDocument/documentSymbol":
			answer = analysis.Symbols(sc.documents, uri)
		case "textDocument/hover":
			for _, doc := range sc.documents {
				if string(doc.Snapshot.URI()) == uri {
					if h := analysis.SchemaHover(ctx, doc, p.Position); h != nil {
						answer = h
						break
					}
				}
			}
		case "textDocument/completion":
			if i := slices.IndexFunc(sc.files, func(f workspace.File) bool { return string(f.Snapshot.URI()) == uri }); i >= 0 {
				f, items := sc.files[i], []analysis.Completion(nil)
				wt.DoIf(!latest.documentOnly, func() {
					items = analysis.ReferenceCandidates(ctx, f.Snapshot, f.Target.Version, sc.documents, sc.options, p.Position)
				})
				if len(items) > 0 {
					answer = items
				} else if items = analysis.FieldCompletions(ctx, f.Snapshot, f.Target.Version, sc.documents, p.Position, wt.Pick(latest.incremental != nil, func() *analysis.SchemaCache { return latest.incremental.schemas }, func() *analysis.SchemaCache { return nil })()); len(items) > 0 {
					answer, localAnswer = items, true
				} else {
					failRPC(latest.documentOnly, -32801, "workspace reference candidates are not ready; retry after workspace analysis")
				}
			}
		}
		break
	}
	wt.Set(&answer, m.Method == "textDocument/completion" && !localAnswer && latest.candidatesTruncated, any(M{"isIncomplete": true, "items": answer}))
	return
}
func (proof *readProof) localize(uri string) {
	if proof != nil {
		proof.localOnly, proof.complete, proof.allProjects, proof.allScope = true, false, false, false
		proof.candidates, proof.uses, proof.hashes = nil, nil, nil
		proof.files, proof.knownFiles = map[string]bool{uri: true}, map[string]bool{uri: true}
	}
}
func newReadProof(m message, input completed, buffers map[string]buffer, roots []string, override string, disk map[string]uint64) *readProof {
	defer wt.CatchStop()
	uri := queryURI(m)
	path, err := workspace.PathFromURI(uri)
	root := workspace.Owner(roots, path)
	wt.StopIf(err != nil || root == "")
	proof := &readProof{root: root, override: override, diskGeneration: disk[root], files: map[string]bool{}, knownFiles: map[string]bool{}, buffers: buffers}
	if qp := input.queryProof; qp != nil {
		cp := *qp
		cp.root, cp.override, cp.diskGeneration, cp.files, cp.knownFiles, cp.buffers = root, override, disk[root], proof.files, proof.knownFiles, buffers
		proof = &cp
	}
	found := false
	for _, sc := range input.scopes {
		if sc.root != root {
			continue
		}
		selected := false
		for _, f := range sc.files {
			u := string(f.Snapshot.URI())
			proof.knownFiles[u], selected = true, selected || u == uri
		}
		wt.DoIf(selected, func() {
			found = true
			wt.Each(sc.files, func(f workspace.File) { proof.files[string(f.Snapshot.URI())] = true })
		})
	}
	return wt.Pick(found, proof, nil)
}
func (proof *readProof) valid(current map[string]buffer, roots []string, override string, disk map[string]uint64) (ok bool) {
	defer wt.CatchOK(&ok)
	wt.StopIf((proof.engine != nil && !proof.engine.proofValid(proof)) || proof.override != override || (proof.engine == nil && proof.diskGeneration != disk[proof.root]))
	relevant := func(uri string) bool {
		p, e := workspace.PathFromURI(uri)
		return e == nil && workspace.Owner(roots, p) == proof.root && (proof.files[uri] || filepath.Base(p) == ".argocd-ls.yaml")
	}
	same := func(a, b buffer) bool {
		return a.revision == b.revision && a.version == b.version && a.unavailable == b.unavailable && a.snapshot.Text() == b.snapshot.Text()
	}
	for uri := range proof.files {
		p, err := workspace.PathFromURI(uri)
		wt.StopIf(err != nil || workspace.Owner(roots, p) != proof.root)
	}
	for uri, b := range proof.buffers {
		now, open := current[uri]
		wt.StopIf(relevant(uri) && (!open || !same(b, now)))
	}
	for uri, b := range current {
		p, err := workspace.PathFromURI(uri)
		if err != nil || workspace.Owner(roots, p) != proof.root {
			continue
		}
		old, wasOpen := proof.buffers[uri]
		if relevant(uri) {
			wt.StopIf(!wasOpen || !same(old, b))
		} else if !proof.localOnly && !proof.knownFiles[uri] && (!wasOpen || !same(old, b)) {
			wt.StopIf(proof.catalog == nil)
			t, inc, err := proof.catalog.Select(p, true)
			wt.StopIf(err != nil || (inc && t.Scope == proof.scopeName))
		}
	}
	return true
}
func (s *workspaceIndex) renameRequest(ctx context.Context, m message, input *completed, buffers map[string]buffer, canEdit bool) (ans any, code int, why string, local bool) {
	defer catchRPC(&code, &why, &input.refusal)
	failRPC(!canEdit, -32602, "", analysis.Refuse("CLIENT_CAPABILITY_MISSING", "client does not support versioned documentChanges"))
	params, ok := parseParams(m.Params)
	failRPC(!ok, -32602, "invalid rename parameters")
	b, exists := buffers[params.TextDocument.URI]
	failRPC(!exists || b.unavailable != "" || input.err != nil, -32801, "", analysis.Refuse("INPUT_UNAVAILABLE", "rename requires the current accepted open document"))
	for _, sc := range input.scopes {
		for _, doc := range sc.documents {
			if string(doc.Snapshot.URI()) == params.TextDocument.URI && doc.Snapshot.Revision() == b.snapshot.Revision() && analysis.SourceRefRenamePosition(doc, params.Position) {
				target, err := analysis.PrepareSourceRefRename(ctx, doc, params.Position)
				plan := edit.Plan{}
				if err == nil {
					if m.Method == "textDocument/prepareRename" {
						return target, 0, "", true
					}
					plan, err = analysis.RenameSourceRef(ctx, doc, params.Position, params.NewName)
				}
				if err != nil {
					input.refusal = analysis.ExplainRefusal(err)
					return nil, wt.Pick(m.Method == "textDocument/prepareRename", 0, -32602), wt.Pick(m.Method == "textDocument/prepareRename", "", err.Error()), true
				}
				return M{"documentChanges": []any{docChange(params.TextDocument.URI, b.version, wt.Map(plan.Replacements, func(r edit.Replacement) analysis.TextEdit { return replacementEdit(b.snapshot, r.Span, r.NewText) })...)}}, 0, "", true
			}
		}
	}
	ans, code, why = s.projectRenameRequest(ctx, m, input, buffers, params)
	return ans, code, why, false
}
func (s *workspaceIndex) completeQueryScope(ctx context.Context, input *completed, uri string) (scope *scopeResult, err error) {
	defer wt.Catch(&err)
	proof := input.queryProof
	refuseIf(proof == nil || proof.catalog == nil || len(input.scopes) != 1, "INDEX_INCOMPLETE", "query requires a ready configured scope")
	selected, canonical := input.scopes[0], canonURI(wt.Must(workspace.PathFromURI(uri)))
	s.mu.RLock()
	defer s.mu.RUnlock()
	root := s.roots[selected.root]
	refuseIf(root == nil || root.catalog != proof.catalog || !s.scopeComplete(root, selected.scope), "INDEX_INCOMPLETE", "query requires a completely analyzed selected scope")
	files := []*indexedFile{}
	for _, file := range s.files {
		wt.Chk(ctx.Err())
		if file.root == selected.root && file.target.Scope == selected.scope {
			refuseIf(!fileOK(file), "INDEX_INCOMPLETE", "scope contains unavailable or incomplete input")
			files = append(files, file)
		}
	}
	slices.SortFunc(files, func(a, b *indexedFile) int { return cmp.Compare(a.uri, b.uri) })
	scope = &scopeResult{root: selected.root, scope: selected.scope, options: selected.options, checked: selected.checked}
	scope.options.Complete, proof.hashes = true, map[source.URI][32]byte{}
	found := false
	for _, file := range files {
		proof.hashes[file.uri] = file.hash
		if file.uri == canonical {
			found = true
			for _, sf := range selected.files {
				if string(sf.Snapshot.URI()) == uri {
					refuseIf(sha256.Sum256([]byte(sf.Snapshot.Text())) != file.hash, "STALE_INPUT", "selected input changed during scope acquisition")
					scope.files = append(scope.files, sf)
				}
			}
			wt.Each(selected.documents, func(doc analysis.Document) { wt.AppendIf(&scope.documents, string(doc.Snapshot.URI()) == uri, doc) })
		} else {
			scope.documents, scope.files = append(scope.documents, file.summary.Documents...), append(scope.files, workspace.File{Snapshot: wt.Must(source.New(source.URI(file.spelling), file.revision, "")), Path: file.path, Target: file.target})
		}
	}
	refuseIf(!found, "INDEX_INCOMPLETE", "selected file is not committed in its scope")
	_, state := s.facts.Definitions(proof.scope, "")
	proof.allScope, proof.scopeGeneration, proof.complete = true, state.Generation, true
	return scope, nil
}
func (s *workspaceIndex) projectRenameRequest(ctx context.Context, m message, input *completed, buffers map[string]buffer, params rpcParams) (ans any, code int, why string) {
	var err error
	defer func() {
		if err != nil {
			input.refusal = analysis.ExplainRefusal(err)
			ans, code, why = nil, wt.Pick(m.Method == "textDocument/prepareRename", 0, -32602), wt.Pick(m.Method == "textDocument/prepareRename", "", err.Error())
		}
	}()
	defer wt.Catch(&err)
	refuseIf(len(input.scopes) == 1 && strings.HasPrefix(input.scopes[0].scope, "isolated:"), "ISOLATED_DOCUMENT", "excluded documents cannot authorize cross-resource rename")
	refuseIf(input.queryProof == nil || input.queryProof.catalog == nil || len(input.scopes) != 1, "INDEX_INCOMPLETE", "Project rename requires a ready configured scope")
	refuseIf(input.scopes[0].options.ControlPlaneNamespace == "", "TARGET_UNKNOWN", "Project rename requires an explicit controlPlaneNamespace")
	refuseIf(input.scopes[0].options.ReferencePolicy != "closed", "REFERENCE_SCOPE_OPEN", "Project rename requires an intentionally closed reference scope")
	scope := wt.Must(s.completeQueryScope(ctx, input, params.TextDocument.URI))
	target := wt.Must(analysis.PrepareProjectRename(ctx, scope.documents, scope.options, params.TextDocument.URI, params.Position))
	byPath, ambiguous := make(map[string]buffer, len(buffers)), map[string]bool{}
	for u, b := range buffers {
		if p, e := workspace.PathFromURI(u); e == nil {
			b.uri = u
			ambiguous[p], byPath[p] = ambiguous[p] || byPath[p].uri != "", b
		}
	}
	full, analyzer := map[string][]analysis.Document{}, newAnalyzer(s.schemas, scope.documents)
	for _, uri := range target.URIs {
		wt.Chk(ctx.Err())
		path := wt.Must(workspace.PathFromURI(uri))
		b, opened := byPath[path]
		refuseIf(ambiguous[path], "AMBIGUOUS_BINDING", "multiple open spellings prevent a unique document-version proof")
		refuseIf(!opened || b.unavailable != "", "AFFECTED_FILE_NOT_OPEN", "every affected Project file must be open with an accepted client version", analysis.Location{URI: uri})
		refuseIf(sha256.Sum256([]byte(b.snapshot.Text())) != input.queryProof.hashes[canonURI(path)], "STALE_INPUT", "affected input changed during scope acquisition")
		file, inc, skipped, e := input.queryProof.catalog.File(b.snapshot, path, true)
		refuseIf(e != nil || !inc || skipped || file.Target.Scope != scope.scope, "STALE_INPUT", "affected input no longer belongs to the selected scope")
		checked, e := analyzer.Analyze(ctx, b.snapshot, file.Target.Version)
		refuseIf(e != nil || checked.Incomplete, "INDEX_INCOMPLETE", "an affected Project file cannot be completely analyzed")
		full[path] = checked.Documents
		for i := range scope.files {
			wt.Set(&scope.files[i], scope.files[i].Path == path, file)
		}
	}
	documents, replaced := []analysis.Document{}, map[string]bool{}
	for _, doc := range scope.documents {
		path, _ := workspace.PathFromURI(string(doc.Snapshot.URI()))
		if fresh, ok := full[path]; !ok {
			documents = append(documents, doc)
		} else if !replaced[path] {
			documents, replaced[path] = append(documents, fresh...), true
		}
	}
	scope.documents = documents
	input.scopes = []scopeResult{*scope}
	target = wt.Must(analysis.PrepareProjectRename(ctx, documents, scope.options, params.TextDocument.URI, params.Position))
	wt.SetStop(&ans, m.Method == "textDocument/prepareRename", any(target))
	plans := wt.Must(analysis.RenameProject(ctx, documents, scope.options, params.TextDocument.URI, params.Position, params.NewName))
	return M{"documentChanges": wt.Map(plans, func(pl analysis.DocumentPlan) any {
		path, _ := workspace.PathFromURI(string(pl.Document.Snapshot.URI()))
		b := byPath[path]
		return docChange(string(b.snapshot.URI()), b.version, wt.Map(pl.Plan.Replacements, func(r edit.Replacement) analysis.TextEdit { return replacementEdit(b.snapshot, r.Span, r.NewText) })...)
	})}, 0, ""
}
func pinRequest(ctx context.Context, m message, latest completed, buffers map[string]buffer, epoch uint64, canEdit bool, roots []string, override string) (ans any, code int, why string, handled bool) {
	p, ok := parseParams(m.Params)
	uri := wt.Pick(m.Method == "codeAction/resolve", p.Data.URI, p.TextDocument.URI)
	file, err := workspace.PathFromURI(uri)
	if !ok || (m.Method == "codeAction/resolve" && p.Data.FixCode != "FIX_PIN_VERSION") || err != nil || filepath.Base(file) != ".argocd-ls.yaml" {
		return nil, 0, "", false
	}
	handled = true
	defer wt.CatchStop()
	defer catchRPC(&code, &why, nil)
	b, open := buffers[uri]
	if !canEdit || !open {
		failRPC(m.Method == "codeAction/resolve", -32801, "configuration is no longer open for versioned editing")
		return []any{}, 0, "", true
	}
	failRPC(latest.epoch != epoch || latest.err != nil, -32801, "analysis changed")
	failRPC(m.Method == "codeAction/resolve" && (p.Data.Epoch != latest.editGeneration || p.Data.Revision != uint64(b.snapshot.Revision())), -32801, "pin action is stale")
	idx := slices.IndexFunc(latest.inputs, func(in workspace.Input) bool { return in.Root == filepath.Dir(file) })
	wt.SetStop(&ans, idx < 0, any([]any{}))
	actions := []any{}
	for _, pin := range workspace.Pins(ctx, latest.inputs[idx], b.snapshot) {
		r := pin.Plan.Replacements[0]
		span, spanErr := spanFromRange(b.snapshot, p.Range)
		if (m.Method == "textDocument/codeAction" && (spanErr != nil || pin.Selection.Start > span.End || pin.Selection.End < span.Start)) || (m.Method != "textDocument/codeAction" && (p.Data.Target != pin.Version || p.Data.Start != r.Span.Start || p.Data.End != r.Span.End || p.Data.NewText != r.NewText)) {
			continue
		}
		next, err := edit.Apply(b.snapshot, b.snapshot.Revision()+1, pin.Plan)
		if err != nil {
			continue
		}
		copied, schemas := maps.Clone(buffers), (*analysis.SchemaCache)(nil)
		copied[uri] = buffer{snapshot: next, version: b.version, revision: next.Revision()}
		wt.DoIf(latest.incremental != nil, func() { schemas = latest.incremental.schemas })
		if after := analyze(ctx, epoch, roots, copied, override, completed{}, false, "", schemas); ctx.Err() != nil || after.err != nil || !pinSafe(latest, after, filepath.Dir(file), pin) {
			continue
		}
		if m.Method == "textDocument/codeAction" {
			actions = append(actions, M{"title": "Pin " + pin.Scope + " to " + pin.Version, "kind": "quickfix", "data": fixData{URI: uri, Epoch: latest.editGeneration, Revision: uint64(b.snapshot.Revision()), Target: pin.Version, FixCode: "FIX_PIN_VERSION", Start: r.Span.Start, End: r.Span.End, NewText: r.NewText}})
		} else {
			action := M{}
			_ = json.Unmarshal(m.Params, &action)
			action["edit"] = M{"documentChanges": []any{docChange(uri, b.version, replacementEdit(b.snapshot, r.Span, r.NewText))}}
			return action, 0, "", true
		}
	}
	failRPC(m.Method == "codeAction/resolve", -32801, "pin action is no longer safe")
	return actions, 0, "", true
}
func pinSafe(before, after completed, root string, pin workspace.Pin) (ok bool) {
	defer wt.CatchOK(&ok)
	for _, res := range []completed{before, after} {
		found := false
		for _, sc := range res.scopes {
			if sc.root == root && (pin.Root || sc.scope == pin.Scope) {
				found = true
				wt.StopIf(!sc.options.Complete)
			}
		}
		wt.StopIf(!found)
	}
	counts := map[string]int{}
	for i, res := range []completed{before, after} {
		delta := wt.Pick(i == 0, 1, -1)
		for _, p := range res.publications {
			for _, d := range p.diagnostics {
				k := d.URI + "\n" + d.Code + "\n" + d.Message
				wt.IncIf(d.Severity == 1, counts, k, delta)
				wt.StopIf(d.Severity == 1 && counts[k] < 0)
			}
		}
	}
	idx := slices.IndexFunc(after.inputs, func(in workspace.Input) bool { return in.Root == root })
	wt.StopIf(idx < 0)
	in := after.inputs[idx]
	return wt.Pick(pin.Root, in.Config.TargetVersion == pin.Version, slices.ContainsFunc(in.Config.Scopes, func(s workspace.Scope) bool { return s.Name == pin.Scope && s.TargetVersion == pin.Version }))
}
func explainCompatibility(ctx context.Context, analyzer *analysis.CompatibilityAnalyzer, m message, previous completed, buffers map[string]buffer, roots []string, override string, trace io.Writer) (report M, msg string, input completed, err error) {
	defer wt.Catch(&err)
	uri := queryURI(m)
	b, opened := buffers[uri]
	refuseIf(!opened || b.unavailable != "", "INPUT_UNAVAILABLE", "compatibility explanation requires an accepted open buffer")
	path := wt.Must(workspace.PathFromURI(uri))
	root := workspace.Owner(roots, path)
	refuseIf(root == "", "OUTSIDE_WORKSPACE", "document is outside the roots supplied by the client")
	config := wt.Must(renderConfiguration(root, buffers))
	catalog := wt.Must(workspace.Prepare(ctx, root, override, config, roots))
	file, included, skipped, e := catalog.File(b.snapshot, path, true)
	wt.Chk(e)
	refuseIf(!included, "OUTSIDE_WORKSPACE", "document has no owning workspace target")
	checked, reused := findCachedCheck(ctx, previous, b.snapshot, file.Target)
	wt.Set(&checked, skipped, analysis.Result{Incomplete: true})
	wt.DoIf(!skipped && !reused, func() { checked = wt.Must(analyzer.Analyze(ctx, b.snapshot)) })
	identity := M{"source": "buffer", "uri": uri, "version": b.version, "revision": uint64(b.snapshot.Revision()), "sha256": sha256Text(b.snapshot.Text()), "configHash": file.Target.ConfigHash, "configSource": wt.Pick(config != nil, "buffer", "disk-or-defaults"), "targetVersion": file.Target.Version, "targetSource": file.Target.Source}
	report, _, msg, e = analyzer.Explain(ctx, checked, file.Target.Version, root, file.Target.Scope, identity, skipped, trace)
	wt.Chk(e)
	input.scopes = []scopeResult{{map[source.URI]analysis.Result{b.snapshot.URI(): checked}, root, file.Target.Scope, []workspace.File{file}, checked.Documents, analysis.DomainOptions{}}}
	return report, msg, input, nil
}
func explainActions(p rpcParams, buffers map[string]buffer, roots []string) []any {
	b, opened := buffers[p.TextDocument.URI]
	path, err := workspace.PathFromURI(p.TextDocument.URI)
	if !opened || b.unavailable != "" || err != nil || workspace.Owner(roots, path) == "" {
		return nil
	}
	result, arg := []any{}, explainArgument{p.TextDocument.URI, b.version, uint64(b.snapshot.Revision()), p.Range.Start}
	for _, spec := range [][3]string{{"source.argocd.explainAnalysis", "Explain current Argo CD analysis", explainCmd}, {"source.argocd.explainCompatibility", "Explain Argo CD compatibility candidates", compatCmd}} {
		wt.AppendIf(&result, len(p.Context.Only) == 0 || slices.ContainsFunc(p.Context.Only, func(k string) bool { return spec[0] == k || strings.HasPrefix(spec[0], k+".") }), any(M{"title": spec[1], "kind": spec[0], "command": M{"title": spec[1], "command": spec[2], "arguments": []explainArgument{arg}}}))
	}
	return result
}
func explainRequest(m message, buffers map[string]buffer) (out message, ref *analysis.Refusal, handled bool) {
	defer wt.CatchStop()
	out = m
	cmd, args, ok := parseCmd[explainArgument](m.Params, explainCmd, compatCmd)
	wt.StopIf(!ok)
	handled = true
	wt.SetStop(&ref, len(args) != 1, analysis.Refuse("INPUT_UNAVAILABLE", "explain analysis requires one current document argument"))
	arg := args[0]
	b, opened := buffers[arg.URI]
	wt.SetStop(&ref, !opened || b.unavailable != "" || b.version != arg.Version || uint64(b.snapshot.Revision()) != arg.Revision, analysis.Refuse("STALE_INPUT", "analysis explanation action is stale; request it again"))
	params, err := json.Marshal(M{"textDocument": M{"uri": arg.URI}, "position": arg.Position})
	wt.SetStop(&ref, err != nil, analysis.ExplainRefusal(err))
	out.Method, out.Params = wt.Pick(cmd == compatCmd, compatibilityM, analysisStatusM), params
	return
}
func (s *workspaceIndex) explainAnalysis(ctx context.Context, m message, input *completed, buffers map[string]buffer, roots []string, canEdit bool, candReport M, candMsg string) (M, string) {
	reasons, ops, opLines := []*analysis.Refusal{}, []M{}, []string{}
	id := M{"source": "disk", "uri": "", "version": 0, "revision": uint64(0), "sha256": "", "configHash": "", "configSource": "", "targetVersion": "", "targetSource": ""}
	rootPath, scope, phase, docComp, wsComp := "", "", "pending", false, false
	addOp := func(name string, allowed bool, ref *analysis.Refusal, count int, hasCount bool) {
		op := M{"operation": name, "allowed": allowed}
		if ref != nil {
			op["reasonCode"], op["message"], op["nextStep"] = ref.ReasonCode, ref.Message, ref.NextStep
			wt.SetIf(len(ref.RelatedLocations) > 0, op, "relatedLocations", any(ref.RelatedLocations))
		}
		wt.SetIf(hasCount, op, "resultCount", any(count))
		ops = append(ops, op)
		if allowed {
			opLines = append(opLines, wt.Pick(hasCount, fmt.Sprintf("%s: available for this input and selection (%d locations)", name, count), name+": available for this input and selection"))
		} else if ref != nil {
			opLines = append(opLines, name+": "+ref.ReasonCode+" \u2014 "+ref.Message+" "+ref.NextStep)
			wt.Each(ref.RelatedLocations, func(loc analysis.Location) { opLines = append(opLines, "Affected file: "+loc.URI) })
		}
	}
	build := func() (M, string) {
		out := M{"root": rootPath, "roots": slices.Clone(roots), "scope": scope, "phase": phase, "inputIdentity": id, "completeness": M{"document": docComp, "workspace": wsComp}, "reasons": reasons, "operations": ops}
		wt.SetIf(candReport != nil, out, "referenceCandidates", any(candReport))
		lines := []string{fmt.Sprintf("Argo CD analysis \u2014 %s input, version %d", id["source"], id["version"]), fmt.Sprintf("Root: %s\nScope: %s\nPhase: %s", rootPath, scope, phase), fmt.Sprintf("Current document complete: %t; workspace scope complete: %t", docComp, wsComp)}
		wt.AppendIf(&lines, candMsg != "", candMsg)
		wt.Each(reasons, func(r *analysis.Refusal) { lines = append(lines, r.ReasonCode+": "+r.Message+" "+r.NextStep) })
		return out, strings.Join(append(lines, opLines...), "\n")
	}
	params, ok := parseParams(m.Params)
	if !ok {
		reasons = append(reasons, analysis.Refuse("INPUT_UNAVAILABLE", "invalid analysis status params"))
		return build()
	}
	uri := params.TextDocument.URI
	path, err := workspace.PathFromURI(uri)
	wt.Set(&rootPath, err == nil, workspace.Owner(roots, path))
	id["uri"] = uri
	if b, opened := buffers[uri]; opened {
		id["source"], id["version"], id["revision"], id["sha256"] = "buffer", b.version, uint64(b.revision), sha256Text(b.snapshot.Text())
	}
	for _, sc := range input.scopes {
		if checked, found := sc.checked[source.URI(uri)]; found {
			rootPath, scope, docComp, wsComp = sc.root, sc.scope, !checked.Incomplete && input.err == nil, sc.options.Complete && !input.documentOnly
			target := inputTarget(*input, uri)
			_, _, cfgOpen := findBufferPath(buffers, configFile(sc.root))
			id["configHash"], id["targetVersion"], id["targetSource"], id["configSource"] = target.ConfigHash, target.Version, target.Source, wt.Pick(cfgOpen, "buffer", "disk-or-defaults")
			if !wsComp {
				addOp("references", false, incompleteScopeReason(scope), 0, false)
			} else if full, err := s.completeQueryScope(ctx, input, uri); err != nil {
				addOp("references", false, analysis.ExplainRefusal(err), 0, false)
			} else if locs, lim := analysis.ReferencesExplained(full.documents, full.options, uri, params.Position, false); lim != nil {
				addOp("references", false, lim, 0, false)
			} else {
				addOp("references", true, nil, len(locs), true)
			}
			break
		}
	}
	phase = s.analysisPhase(ctx, rootPath, wsComp)
	wt.AppendIf(&reasons, rootPath == "", analysis.Refuse("OUTSIDE_WORKSPACE", "document is outside the roots supplied by the client"))
	wt.AppendIf(&reasons, rootPath != "" && input.err != nil, analysis.ExplainRefusal(input.err))
	wt.AppendIf(&reasons, rootPath != "" && input.err == nil && !docComp, analysis.Refuse("INPUT_UNAVAILABLE", "the current document has not completed independent analysis"))
	wt.AppendIf(&reasons, !wsComp, incompleteScopeReason(scope))
	wt.Set(&phase, !wsComp && strings.HasPrefix(scope, "isolated:"), "isolated")
	answer, _, _, _ := s.renameRequest(ctx, message{ID: m.ID, Method: "textDocument/prepareRename", Params: m.Params}, input, buffers, canEdit)
	ref := input.refusal
	wt.Set(&ref, answer == nil && ref == nil, analysis.Refuse("NOT_RENAME_TARGET", "position is not a supported rename binding"))
	addOp("rename", answer != nil, ref, 0, false)
	return build()
}
func incompleteScopeReason(scope string) *analysis.Refusal {
	return wt.Pick(strings.HasPrefix(scope, "isolated:"), analysis.Refuse("ISOLATED_DOCUMENT", "excluded documents receive independent analysis without entering the workspace index"), analysis.Refuse("INDEX_INCOMPLETE", "selected workspace scope is not completely analyzed; absence of references is unproved"))
}
func (s *workspaceIndex) analysisPhase(ctx context.Context, rootPath string, complete bool) (phase string) {
	defer wt.CatchStop()
	wt.SetStop(&phase, complete, "complete")
	wt.SetStop(&phase, s.queryReadLock(ctx) != nil, "cancelled")
	defer s.mu.RUnlock()
	root := s.roots[rootPath]
	wt.SetStop(&phase, root == nil || root.catalog == nil, "acquisition")
	return wt.Pick(root.err != nil, "incomplete", wt.Pick(!root.discovered || !root.scanComplete, "discovery", wt.Pick(root.pending != 0, "analysis", "incomplete")))
}
func (s *workspaceIndex) renderEvents(roots []string) map[string]uint64 {
	events := make(map[string]uint64, len(roots))
	s.withLock(func() { wt.Each(roots, func(r string) { events[r] = s.configEvents[r] }) })
	return events
}
func renderConfiguration(root string, buffers map[string]buffer) (result *string, err error) {
	defer wt.Catch(&err)
	for uri, b := range buffers {
		if file, e := workspace.PathFromURI(uri); e == nil && file == configFile(root) {
			wt.Reqf(b.unavailable == "", "configuration buffer is unavailable")
			text := b.snapshot.Text()
			wt.Reqf(result == nil || *result == text, "configuration aliases disagree")
			result = &text
		}
	}
	return result, nil
}
func renderSource(ctx context.Context, uri string, buffers map[string]buffer, roots []string) (string, string, bool) {
	b, ok := buffers[uri]
	path, err := workspace.PathFromURI(uri)
	root := workspace.Owner(roots, path)
	_, err = wt.Pick(ok && b.unavailable == "" && err == nil && root != "" && analysis.HelmSourceOwned(ctx, b.snapshot), func() (string, error) { return workspace.FindChart(root, path) }, func() (string, error) { return "", io.EOF })()
	return root, path, err == nil
}
func resolveRender(ctx context.Context, uri, profile string, buffers map[string]buffer, roots []string, target string) (req workspace.RenderRequest, err error) {
	defer wt.Catch(&err)
	root, path, ok := renderSource(ctx, uri, buffers, roots)
	wt.Reqf(ok, "render requires an owned open chart source inside the workspace")
	return workspace.ResolveRenderRequest(ctx, workspace.RenderOptions{Root: root, File: path, Profile: profile, Target: target, Config: wt.Must(renderConfiguration(root, buffers)), Roots: roots})
}
func renderAction(req workspace.RenderRequest, arg renderArgument) any {
	title := wt.Pick(req.Profile != "", "Render profile "+req.Profile+" and check Argo CD (saved files)", "Render chart and check Argo CD (saved files)")
	return M{"title": title, "kind": "source", "command": M{"title": title, "command": renderCmd, "arguments": []any{arg}}}
}
func renderActions(ctx context.Context, uri string, buffers map[string]buffer, roots []string, target string, events map[string]uint64) (actions []any) {
	defer wt.CatchStop()
	root, _, ok := renderSource(ctx, uri, buffers, roots)
	cfg, err := renderConfiguration(root, buffers)
	wt.StopIf(!ok || err != nil)
	catalog, err := workspace.Prepare(ctx, root, target, cfg, roots)
	wt.StopIf(err != nil)
	b := buffers[uri]
	for _, name := range append([]string{""}, slices.Sorted(maps.Keys(catalog.Input.Config.RenderProfiles))...) {
		if req, err := resolveRender(ctx, uri, name, buffers, roots, target); err == nil {
			actions = append(actions, renderAction(req, renderArgument{uri, b.version, uint64(b.revision), events[root], name, req.Fingerprint}))
		}
	}
	return actions
}
func renderInput(req workspace.RenderRequest, file string) bool {
	var info os.FileInfo
	return wt.PathWithin(req.Chart, file) || file == configFile(req.Root) || slices.ContainsFunc(req.Inputs, func(in workspace.RenderFileIdentity) bool {
		if in.Path == file {
			return true
		}
		wt.DoIf(info == nil, func() { info, _ = os.Stat(file) })
		other, _ := os.Stat(in.Path)
		return info != nil && other != nil && os.SameFile(info, other)
	})
}
func renderInputsSaved(ctx context.Context, req workspace.RenderRequest, buffers map[string]buffer) error {
	for uri, opened := range buffers {
		if file, err := workspace.PathFromURI(uri); err == nil && renderInput(req, file) {
			if text, err := workspace.ReadFile(ctx, file); err != nil || opened.unavailable != "" || text != opened.snapshot.Text() {
				return fmt.Errorf("save all open chart, configuration and selected values files before render-check: %s", file)
			}
		}
	}
	return nil
}
func renderCurrent(ctx context.Context, arg renderArgument, buffers map[string]buffer, roots []string, target string, events map[string]uint64, requireSaved bool) (req workspace.RenderRequest, err error) {
	defer wt.Catch(&err)
	b, ok := buffers[arg.URI]
	path, e := workspace.PathFromURI(arg.URI)
	root := workspace.Owner(roots, path)
	wt.Reqf(ok && e == nil && root != "" && b.version == arg.Version && uint64(b.revision) == arg.Revision && events[root] == arg.RootEvent, "render action is stale; request it again")
	req, e = resolveRender(ctx, arg.URI, arg.Profile, buffers, roots, target)
	wt.Reqf(e == nil, "render action is stale: %v", e)
	wt.DoIf(requireSaved, func() { wt.Chk(renderInputsSaved(ctx, req, buffers)) })
	wt.Reqf(req.Fingerprint == arg.Fingerprint, "render action is stale; inputs changed, request it again")
	return req, nil
}
func (proof *renderProof) valid(ctx context.Context, buffers map[string]buffer, roots []string, target string, events map[string]uint64) (ok bool) {
	defer wt.CatchOK(&ok)
	wt.StopIf(proof == nil || ctx.Err() != nil || proof.override != target)
	cur := slices.Clone(roots)
	slices.Sort(cur)
	path, err := workspace.PathFromURI(proof.argument.URI)
	wt.StopIf(!slices.Equal(cur, proof.request.Roots) || err != nil || workspace.Owner(roots, path) != proof.request.Root || events[proof.request.Root] != proof.argument.RootEvent)
	for uri, rev := range proof.opened {
		b, open := buffers[uri]
		wt.StopIf(!open || uint64(b.revision) != rev)
	}
	return renderInputsSaved(ctx, proof.request, buffers) == nil
}
func referenceCandidateAction(arg referenceCandidateArgument) any {
	item, p := arg.Candidate, arg.Candidate.Location.URI
	if path, err := workspace.PathFromURI(p); err == nil {
		rel, err := filepath.Rel(arg.Root, path)
		p = wt.Pick(err == nil, filepath.ToSlash(rel), path)
	}
	title := fmt.Sprintf("Candidate: %s %s/%s \u2014 %s:%d:%d", item.Kind, cmp.Or(item.Namespace, "unknown namespace"), item.Name, p, item.Location.Range.Start.Line+1, item.Location.Range.Start.Character+1)
	return M{"title": title, "kind": refCandKind, "command": M{"title": title, "command": refCandCmd, "arguments": []referenceCandidateArgument{arg}}}
}
func referenceCandidateRequest(m message, buffers map[string]buffer) (out message, ref *analysis.Refusal, handled bool) {
	defer wt.CatchStop()
	out = m
	wt.StopIf(m.Method != "workspace/executeCommand" && m.Method != "codeAction/resolve")
	raw := m.Params
	if m.Method == "codeAction/resolve" {
		p, ok := parseParams(raw)
		wt.StopIf(!ok)
		raw = p.Command
	}
	_, args, ok := parseCmd[referenceCandidateArgument](raw, refCandCmd)
	wt.StopIf(!ok)
	stale, handled := analysis.Refuse("STALE_INPUT", "Reference candidate action changed; request current candidates again."), true
	wt.SetStop(&ref, len(args) != 1, stale)
	arg := args[0]
	b, opened := buffers[arg.Source.URI]
	wt.SetStop(&ref, !opened || b.unavailable != "" || b.version != arg.Source.Version || uint64(b.snapshot.Revision()) != arg.Source.Revision || sha256Text(b.snapshot.Text()) != arg.SourceHash, stale)
	encoded, err := json.Marshal(M{"textDocument": M{"uri": arg.Source.URI}, "position": arg.Source.Position, "argument": arg, "resolve": m.Method == "codeAction/resolve"})
	wt.SetStop(&ref, err != nil, analysis.ExplainRefusal(err))
	out.Method, out.Params = refCandM, encoded
	return
}
func candidateSnapshot(ctx context.Context, path string, buffers map[string]buffer) (snap source.Snapshot, id candidateFileIdentity, err error) {
	defer wt.Catch(&err)
	for uri, b := range buffers {
		if canonical, e := workspace.PathFromURI(uri); e == nil && canonical == path {
			refuseIf(id.Opened || b.unavailable != "", "INPUT_UNAVAILABLE", "A candidate has ambiguous or unavailable open input.")
			snap, id.Opened, id.Version, id.Revision = b.snapshot, true, b.version, uint64(b.snapshot.Revision())
		}
	}
	wt.DoIf(!id.Opened, func() { snap = wt.Must(source.New(canonURI(path), 1, wt.Must(workspace.ReadFile(ctx, path)))) })
	id.SHA256 = sha256Text(snap.Text())
	return snap, id, nil
}
func (s *workspaceIndex) referenceCandidates(ctx context.Context, m message, buffers map[string]buffer, roots []string, override string, disk map[string]uint64) (report M, reportMsg string, arguments []referenceCandidateArgument, proof *readProof, err error) {
	defer wt.Catch(&err)
	const limit, label = 20, "Same-name resource candidates; binding unproven"
	params, ok := parseParams(m.Params)
	wt.Reqf(ok, "invalid reference candidate params")
	wt.Set(&params.Position, m.Method == "textDocument/codeAction", params.Range.Start)
	uri := params.TextDocument.URI
	b, opened := buffers[uri]
	path, e := workspace.PathFromURI(uri)
	root := workspace.Owner(roots, path)
	wt.StopIf(e != nil || !opened || b.unavailable != "" || root == "")
	_, _, e = candidateSnapshot(ctx, path, buffers)
	wt.Chk(e)
	catalog := wt.Must(workspace.Prepare(ctx, root, override, wt.Must(renderConfiguration(root, buffers)), roots))
	wt.StopIf(catalog.Input.Config.ControlPlaneNamespace != "")
	file, included, skipped, e := catalog.File(b.snapshot, path, false)
	wt.Chk(e)
	wt.StopIf(!included || skipped)
	analyzer := newAnalyzer(s.schemas)
	checked := wt.Must(analyzer.Analyze(ctx, b.snapshot, file.Target.Version))
	name, selection, supported := analysis.ProjectCandidateSelection(checked.Documents, uri, params.Position)
	wt.StopIf(checked.Incomplete || !supported)
	idxCat, gen, event, complete := (*workspace.Catalog)(nil), uint64(0), uint64(0), false
	wt.Chk(s.withQueryRLock(ctx, func() {
		if idxRoot := s.roots[file.Target.Root]; idxRoot != nil && idxRoot.catalog != nil {
			idxCat, gen, event, complete = idxRoot.catalog, idxRoot.projectGeneration[file.Target.Scope], s.configEvents[file.Target.Root], s.scopeComplete(idxRoot, file.Target.Scope) && idxRoot.pending == 0
		}
	}))
	ref := analysis.Refuse("TARGET_UNKNOWN", "The control-plane namespace is unknown. These same-name declarations are candidates for inspection, not proved bindings.")
	makeReport := func(scopeComp, trunc bool, items []analysis.ProjectCandidate) (M, string) {
		comp := scopeComp && !trunc
		lines := append([]string{label, ref.Message, fmt.Sprintf("Candidate scope complete: %t; candidate list truncated: %t; enumeration complete: %t", scopeComp, trunc, comp)}, wt.Map(items, func(it analysis.ProjectCandidate) string {
			return fmt.Sprintf("Candidate %s %s/%s \u2014 %s:%d:%d", it.Kind, it.Namespace, it.Name, it.Location.URI, it.Location.Range.Start.Line+1, it.Location.Range.Start.Character+1)
		})...)
		return M{"label": label, "selection": selection, "scopeComplete": scopeComp, "truncated": trunc, "complete": comp, "items": items, "reasonCode": ref.ReasonCode, "message": ref.Message, "nextStep": ref.NextStep}, strings.Join(lines, "\n")
	}
	if idxCat == nil {
		report, reportMsg = makeReport(false, false, []analysis.ProjectCandidate{})
		return
	}
	matches, e := s.facts.SymbolsWithPrefixContext(ctx, indexScope(file.Target.Root, file.Target.Scope), analysis.ProjectKey("", ""), name, 1000, workspaceSymbolWork/2)
	wt.ChkIf(!errors.Is(e, index.ErrQueryBudget), e)
	paths := map[string][32]byte{}
	wt.Chk(s.withQueryRLock(ctx, func() {
		idxRoot := s.checkCatalog(file.Target.Root, idxCat)
		wt.ChkIf(idxRoot.projectGeneration[file.Target.Scope] != gen || s.configEvents[file.Target.Root] != event, index.ErrQueryChanged)
		proof = &readProof{engine: s, catalog: idxCat, root: file.Target.Root, scopeName: file.Target.Scope, scope: indexScope(file.Target.Root, file.Target.Scope), complete: complete, allProjects: true, projectGeneration: gen, override: override, diskGeneration: disk[file.Target.Root], buffers: buffers, files: map[string]bool{uri: true}, knownFiles: map[string]bool{uri: true}}
		for _, match := range matches.Items {
			if match.Symbol.Kind == "AppProject" && match.Symbol.Name == name && match.Symbol.Key == analysis.ProjectKey("", name) {
				if f := s.files[match.URI]; f == nil || f.root != file.Target.Root || f.target.Scope != file.Target.Scope || f.revision != match.Revision {
					complete = false
				} else {
					paths[f.path] = f.hash
				}
			}
		}
	}))
	idxTarget, idxInc, selErr := idxCat.Select(path, false)
	file.Target = stripTarget(file.Target)
	scopeComp, trunc, items := complete && selErr == nil && idxInc && stripTarget(idxTarget) == file.Target, matches.Truncated || !matches.Complete, []analysis.ProjectCandidate{}
	arg := referenceCandidateArgument{Source: explainArgument{uri, b.version, uint64(b.snapshot.Revision()), params.Position}, SourceHash: sha256Text(b.snapshot.Text()), Root: root, RootEvent: event, Override: override, InputTarget: file.Target}
	for i, srcPath := range slices.Sorted(maps.Keys(paths)) {
		if i > limit || len(items) >= limit {
			trunc = true
			break
		}
		wt.Chk(ctx.Err())
		target, inc, e := catalog.Select(srcPath, false)
		snap, identity, se := candidateSnapshot(ctx, srcPath, buffers)
		if e != nil || !inc || target.Scope != file.Target.Scope || se != nil || workspace.IsHelmTemplate(catalog.Input.Root, srcPath, snap) {
			scopeComp = false
			continue
		}
		scopeComp = scopeComp && sha256.Sum256([]byte(snap.Text())) == paths[srcPath]
		analyzer.BeginFile()
		ch, e := analyzer.Analyze(ctx, snap, target.Version)
		if e != nil || ch.Incomplete {
			scopeComp = false
			continue
		}
		cURI := string(snap.URI())
		proof.files[cURI], proof.knownFiles[cURI] = true, true
		decls, ok := analysis.ProjectCandidateDeclarations(ch.Documents, name, limit+1)
		scopeComp = scopeComp && ok
		for _, item := range decls {
			if len(items) >= limit {
				trunc = true
				break
			}
			arg.Candidate, arg.Target = item, identity
			items, arguments = append(items, item), append(arguments, arg)
		}
	}
	report, reportMsg = makeReport(scopeComp, trunc, items)
	return
}
func (s *workspaceIndex) resolveReferenceCandidate(ctx context.Context, m message, buffers map[string]buffer, roots []string, override string, disk map[string]uint64) (ans any, loc *analysis.Location, msg string, proof *readProof, ref *analysis.Refusal) {
	defer wt.CatchStop()
	stale := analysis.Refuse("STALE_INPUT", "Reference candidate source, target or configuration changed; request current candidates again.")
	params, ok := parseParams(m.Params)
	wt.SetStop(&ref, !ok, stale)
	_, _, args, pr, err := s.referenceCandidates(ctx, m, buffers, roots, override, disk)
	proof = pr
	wt.SetStop(&ref, err != nil, stale)
	for _, cur := range args {
		if reflect.DeepEqual(cur, params.Argument) {
			wt.SetStop(&ans, params.Resolve, referenceCandidateAction(cur))
			l := cur.Candidate.Location
			msg = fmt.Sprintf("Candidate binding is unproven. Open %s at line %d, column %d to inspect this AppProject.", l.URI, l.Range.Start.Line+1, l.Range.Start.Character+1)
			return M{"location": l, "message": msg}, &l, msg, proof, nil
		}
	}
	return nil, nil, "", proof, stale
}
func newWorkspaceIndex() *workspaceIndex {
	return newWorkspaceIndexWithOptions(nil, os.Getenv("ARGOCD_LS_TRACE") == "1")
}
func newWorkspaceIndexWithOptions(sharedSchemas *analysis.SchemaCache, trace bool) *workspaceIndex {
	docs, _ := shared.NewDocuments(shared.DocumentLimits{Entries: indexFileLimit, FileBytes: workspace.MaxFileText, OpenBytes: workspace.MaxRetainedText})
	facts, _ := index.New(index.Limits{Files: indexFileLimit, Symbols: 500000, References: 1000000, Bytes: indexSummaryBytes})
	queue, _ := shared.NewWorkQueue(indexQueueLimit, indexFileLimit+1)
	wt.DoIf(sharedSchemas == nil, func() { sharedSchemas = analysis.NewSchemaCache(analysis.DefaultSchemaCacheEntries) })
	idx := &workspaceIndex{queueStarted: wt.Pick(trace, map[source.URI]time.Time{}, nil), documents: docs, facts: facts, queue: queue, roots: map[string]*indexedRoot{}, files: map[source.URI]*indexedFile{}, open: map[source.URI]buffer{}, schemas: sharedSchemas, configEvents: map[string]uint64{}}
	idx.analyzer.SetSchemaCache(sharedSchemas)
	return idx
}
func (s *workspaceIndex) withLock(fn func())  { s.mu.Lock(); defer s.mu.Unlock(); fn() }
func (s *workspaceIndex) withRLock(fn func()) { s.mu.RLock(); defer s.mu.RUnlock(); fn() }
func (s *workspaceIndex) withQueryRLock(ctx context.Context, fn func()) error {
	if err := s.queryReadLock(ctx); err != nil {
		return err
	}
	defer s.mu.RUnlock()
	fn()
	return nil
}
func (s *workspaceIndex) checkCatalog(root string, cat *workspace.Catalog) *indexedRoot {
	r := s.roots[root]
	wt.ChkIf(r == nil || r.catalog != cat, index.ErrQueryChanged)
	return r
}
func (s *workspaceIndex) invalidateRoot(root string) {
	s.withLock(func() { s.event++; s.configEvents[root] = s.event })
}
func (s *workspaceIndex) close() {
	s.withLock(func() {
		s.closed = true
		for _, r := range wt.Pick(!s.running, s.roots, nil) {
			wt.CloseIf(r.scanner)
		}
	})
}
func (s *workspaceIndex) withdraw(spelling string) {
	defer wt.CatchStop()
	path := wt.ErrStop(workspace.PathFromURI(spelling))
	uri := canonURI(path)
	s.withLock(func() {
		defer wt.CatchStop()
		if root := workspace.Owner(s.rootOrder, path); filepath.Base(path) == ".argocd-ls.yaml" && root != "" {
			s.event++
			s.configEvents[root] = s.event
		}
		file := s.files[uri]
		if file == nil {
			wt.Call3(isYAMLPath(path), s.enqueue, uri, true, shared.Related)
			return
		}
		cp := *file
		s.event++
		cp.event, cp.invalidated = s.event, true
		root := s.roots[cp.root]
		wt.DoIf(root != nil, func() {
			cp.seen, root.scopeInvalid[cp.target.Scope] = root.membership.Observe(), root.scopeInvalid[cp.target.Scope]+wt.B2i(!file.invalidated)
		})
		wt.DoIf(cp.revision != 0, func() { _, _ = s.facts.Begin(uri, indexScope(cp.root, cp.target.Scope), cp.revision) })
		s.documents.Invalidate(source.URI(cp.spelling))
		s.files[uri] = &cp
	})
}
func (s *workspaceIndex) enqueue(uri source.URI, read bool, priority shared.Priority) {
	defer wt.CatchStop()
	file, path := s.files[uri], ""
	if file != nil {
		path = file.path
	} else {
		path = wt.ErrStop(workspace.PathFromURI(string(uri)))
	}
	root := s.roots[workspace.Owner(s.rootOrder, path)]
	wt.StopIf(root == nil || root.catalog == nil)
	if file == nil {
		wt.SetStop(&root.err, len(s.files) >= indexFileLimit, errFileLimit)
		file = &indexedFile{uri: uri, path: path, spelling: string(uri), root: root.catalog.Input.Root}
		file.target, _, _ = root.catalog.Select(path, true)
		file.bytes = retainedFileBytes(file)
		wt.SetStop(&root.err, s.summaryBytes+file.bytes > indexSummaryBytes, errMetadataBudget)
		s.summaryBytes, s.files[uri] = s.summaryBytes+file.bytes, file
	}
	waiting := s.queue.Waiting(uri)
	err := s.queue.Put(shared.Job{URI: uri, Priority: priority})
	wt.SetStop(&root.err, err != nil, err)
	wt.SetIf(s.queueStarted != nil && !waiting, s.queueStarted, uri, time.Now())
	cp, addRead := *file, wt.B2i(read && !file.workRead)
	wt.DoIf(read, func() { cp.seen = root.membership.Observe() })
	root.pending, root.readPending, root.scopeReads[cp.target.Scope], cp.workRead = root.pending+wt.B2i(!waiting), root.readPending+addRead, root.scopeReads[cp.target.Scope]+addRead, cp.workRead || read
	s.files[uri] = &cp
}
func (s *workspaceIndex) enqueueAffected(uri source.URI, change index.Change) {
	wt.Each(change.Affected, func(aff source.URI) { wt.Call3(aff != uri, s.enqueue, aff, false, shared.Related) })
}
func (s *workspaceIndex) remove(uri source.URI) (pub publication) {
	defer wt.CatchStop()
	old := s.files[uri]
	wt.StopIf(old == nil)
	change, _ := s.facts.Remove(uri)
	s.summaryBytes -= old.bytes
	delete(s.files, uri)
	if root := s.roots[old.root]; root != nil {
		delete(root.deferredDomain, uri)
		w := wt.B2i(s.queue.Waiting(uri))
		wr := w * wt.B2i(old.workRead)
		root.pending, root.readPending, root.scopeReads[old.target.Scope], root.issues[old.target.Scope], root.scopeInvalid[old.target.Scope], root.projectGeneration[old.target.Scope] = root.pending-w, root.readPending-wr, root.scopeReads[old.target.Scope]-wr, root.issues[old.target.Scope]-wt.B2i(old.err != nil || old.incomplete), root.scopeInvalid[old.target.Scope]-wt.B2i(old.invalidated), root.projectGeneration[old.target.Scope]+uint64(wt.B2i(hasProject(old.summary)))
	}
	s.queue.Remove(uri)
	delete(s.queueStarted, uri)
	s.enqueueAffected(uri, change)
	return publication{uri: old.spelling, diagnostics: []analysis.Diagnostic{}}
}
func (s *workspaceIndex) startScan(root *indexedRoot) {
	if root.catalog != nil {
		root.scanPass, root.discovered, root.scanComplete, root.finalDomain, root.passActive = root.membership.Start(), false, false, true, true
		root.scanner, root.err = shared.NewScanner([]string{root.catalog.Input.Root}, shared.ScanOptions{Extensions: []string{".yaml", ".yml"}, ExcludeDirs: root.catalog.ScanExclusions(), MaxDirectories: indexFileLimit})
	}
}
func (s *workspaceIndex) clearRootFilesLocked(root string, toMap map[source.URI]publication, toSlice *[]publication) {
	for uri, file := range s.files {
		if file.root == root {
			p := s.remove(uri)
			wt.SetIf(toMap != nil, toMap, uri, p)
			wt.AppendIf(toSlice, toMap == nil, p)
		}
	}
}
func (s *workspaceIndex) apply(ctx context.Context, roots []string, buffers map[string]buffer, override string, events workspaceEvents) ([]publication, map[source.URI]publication) {
	publications, resetClears, prevRoots, oldOverride := []publication{}, map[source.URI]publication{}, []string(nil), ""
	s.withLock(func() {
		prevRoots, oldOverride, s.rootOrder, s.override = slices.Clone(s.rootOrder), s.override, slices.Clone(roots), override
		for root, prev := range s.roots {
			if !slices.Contains(roots, root) {
				wt.CloseIf(prev.scanner)
				s.clearRootFilesLocked(root, nil, &publications)
				delete(s.roots, root)
				delete(s.configEvents, root)
			}
		}
	})
	ownershipChanged := func(root string) bool {
		return slices.ContainsFunc(append(slices.Clone(prevRoots), roots...), func(c string) bool {
			return slices.Contains(prevRoots, c) != slices.Contains(roots, c) && (wt.PathWithin(root, c) || wt.PathWithin(c, root))
		})
	}
	for _, path := range roots {
		prev, configEvent, reset, forced := (*indexedRoot)(nil), uint64(0), false, false
		s.withRLock(func() {
			prev, configEvent = s.roots[path], s.configEvents[path]
			reset, forced = prev == nil || ownershipChanged(path) || oldOverride != override, events.reset[path]
		})
		if !reset && !forced && !events.reconcile[path] {
			continue
		}
		cfgPath := configFile(path)
		configSpelling, config, err := workspace.FileURI(cfgPath), (*string)(nil), error(nil)
		for uri, b := range buffers {
			if p, _ := workspace.PathFromURI(uri); p == cfgPath {
				configSpelling = uri
				if b.unavailable != "" {
					err = &workspace.Error{Code: "INPUT_BUDGET_EXCEEDED", Message: b.unavailable}
				} else {
					t := b.snapshot.Text()
					config = &t
				}
			}
		}
		catalog := (*workspace.Catalog)(nil)
		wt.DoIf(err == nil, func() { catalog, err = workspace.Prepare(ctx, path, override, config, roots) })
		configNotified := events.files[workspace.FileURI(cfgPath)] || slices.ContainsFunc(slices.Collect(maps.Keys(events.files)), func(sp string) bool { p, _ := workspace.PathFromURI(sp); return p == cfgPath })
		if !reset && (!forced || configNotified) && err == nil && prev.catalog != nil && reflect.DeepEqual(prev.catalog.Input.Config, catalog.Input.Config) && reflect.DeepEqual(prev.catalog.Input.Targets, catalog.Input.Targets) {
			s.withLock(func() { prev.configEvent = configEvent })
			continue
		}
		s.withLock(func() {
			wt.DoIf(prev != nil, func() { wt.CloseIf(prev.scanner) })
			s.clearRootFilesLocked(path, wt.Pick(err == nil, resetClears, nil), &publications)
			root := &indexedRoot{catalog: catalog, err: err, issues: map[string]int{}, scopeReads: map[string]int{}, scopeInvalid: map[string]int{}, projectGeneration: map[string]uint64{}, deferredDomain: map[source.URI]bool{}, configEvent: configEvent}
			s.roots[path] = root
			wt.Call1(err == nil, s.startScan, root)
			wt.AppendIf(&publications, err != nil, publication{uri: configSpelling, diagnostics: []analysis.Diagnostic{inputDiagnostic(configSpelling, err)}})
		})
	}
	s.withLock(func() {
		open, resolver := map[source.URI]buffer{}, workspace.NewPathResolver()
		for uri, b := range buffers {
			if path, err := resolver.PathFromURI(uri); err == nil && workspace.Owner(roots, path) != "" {
				canonical := canonURI(path)
				b.uri = uri
				open[canonical] = b
				if old, existed := s.open[canonical]; !existed || s.files[canonical] == nil || old.revision != b.revision || old.version != b.version || old.unavailable != b.unavailable || old.snapshot.URI() != b.snapshot.URI() {
					s.enqueue(canonical, true, shared.Current)
					if root := s.roots[workspace.Owner(roots, path)]; root != nil && root.scanner != nil {
						_ = root.scanner.Prioritize(filepath.Dir(path))
					}
				}
			}
		}
		for uri := range s.open {
			_, exists := open[uri]
			wt.Call3(!exists, s.enqueue, uri, true, shared.Related)
		}
		s.open = open
		for spelling := range events.files {
			path, err := workspace.PathFromURI(spelling)
			root := s.roots[workspace.Owner(roots, path)]
			if err != nil || root == nil || root.catalog == nil {
				continue
			}
			uri := canonURI(path)
			wt.Call3(s.files[uri] != nil || isYAMLPath(path), s.enqueue, uri, true, shared.Related)
			isChart := filepath.Base(path) == "Chart.yaml"
			if !isChart && !slices.ContainsFunc(root.catalog.Input.Config.Repositories, func(repo workspace.Repository) bool {
				base := filepath.Join(root.catalog.Input.Root, repo.Path)
				return wt.PathWithin(base, path) || wt.PathWithin(path, base)
			}) {
				continue
			}
			for cand, file := range s.files {
				if file.root != root.catalog.Input.Root {
					continue
				}
				if isChart && wt.PathWithin(filepath.Dir(path), file.path) {
					s.enqueue(cand, true, shared.Related)
					continue
				}
				for _, repo := range root.catalog.Input.Config.Repositories {
					if base := filepath.Join(root.catalog.Input.Root, repo.Path); wt.PathWithin(base, path) || wt.PathWithin(path, base) {
						for _, ref := range file.summary.Repositories {
							target := filepath.Join(base, ref.Path)
							wt.Call3(ref.RepoURL == repo.RepoURL && ref.TargetRevision == repo.TargetRevision && (wt.PathWithin(path, target) || wt.PathWithin(target, path)), s.enqueue, cand, false, shared.Related)
						}
					}
				}
			}
		}
		for path := range events.reconcile {
			if root := s.roots[path]; root != nil && root.catalog != nil {
				scanning := root.scanner != nil
				wt.Call1(!scanning, s.startScan, root)
				wt.Set(&root.rescan, scanning, true)
			}
		}
	})
	return publications, resetClears
}
func inputDiagnostic(uri string, err error) (d analysis.Diagnostic) {
	defer wt.CatchStop()
	wt.StopIf(err == nil)
	code := "ANALYSIS_INCOMPLETE"
	if e, ok := err.(*workspace.Error); ok {
		code = e.Code
	}
	wt.Set(&code, errors.Is(err, shared.ErrLimit) || errors.Is(err, index.ErrLimit), "INPUT_BUDGET_EXCEEDED")
	return diag(uri, code, 1, err.Error())
}
func retainedFileBytes(f *indexedFile) int {
	n := 256 + len(f.uri) + len(f.path) + len(f.spelling) + len(f.root) + len(f.target.Scope) + f.summary.Bytes
	for _, list := range [][]analysis.Diagnostic{f.schema, f.diagnostics} {
		for _, v := range list {
			n += 96 + len(v.URI) + len(v.Code) + len(v.Source) + len(v.TargetID) + len(v.Message)
		}
	}
	return n
}
func boundedDiagnostics(values []analysis.Diagnostic) ([]analysis.Diagnostic, bool) {
	limited := len(values) > 256
	wt.DoIf(limited, func() { values = values[:256] })
	out := slices.Clone(values)
	for i := range out {
		wt.DoIf(len(out[i].Message) > 4096, func() { out[i].Message, limited = out[i].Message[:4096]+"\u2026", true })
		out[i].URI, out[i].Code, out[i].Source, out[i].TargetID, out[i].Message = strings.Clone(out[i].URI), strings.Clone(out[i].Code), strings.Clone(out[i].Source), strings.Clone(out[i].TargetID), strings.Clone(out[i].Message)
	}
	return out, limited
}
func (s *workspaceIndex) scopeComplete(root *indexedRoot, scope string) bool {
	return root != nil && root.catalog != nil && root.err == nil && root.discovered && root.scanComplete && root.scopeReads[scope] == 0 && root.scopeReads[""] == 0 && root.scopeInvalid[scope] == 0 && root.scopeInvalid[""] == 0 && !strings.HasPrefix(scope, "isolated:") && s.configEvents[root.catalog.Input.Root] == root.configEvent && root.issues[scope] == 0 && root.issues[""] == 0
}
func hasProject(summary analysis.Summary) bool {
	return slices.ContainsFunc(summary.Documents, func(d analysis.Document) bool { return d.Kind == "AppProject" })
}
func collectFactKeys(facts index.Facts, references bool) map[index.Key]bool {
	keys := map[index.Key]bool{}
	wt.Each(facts.References, func(ref index.Reference) { keys[ref.Target] = true })
	wt.AddSet(keys, facts.Dependencies...)
	wt.Each(wt.Pick(references, facts.Symbols, nil), func(sym index.Symbol) { keys[sym.Key] = true })
	return keys
}
func (s *workspaceIndex) related(file *indexedFile, facts index.Facts, references bool, candidates *index.SymbolQueryResult) ([]analysis.Document, bool) {
	docs, seen := slices.Clone(file.summary.Documents), map[source.URI]bool{file.uri: true}
	add := func(uri source.URI) {
		f := s.files[uri]
		wt.DoIf(!seen[uri] && fileOK(f), func() { docs = append(docs, f.summary.Documents...) })
		seen[uri] = true
	}
	scope := indexScope(file.root, file.target.Scope)
	for key := range collectFactKeys(facts, references) {
		defs, _ := s.facts.Definitions(scope, key)
		wt.Each(defs, func(def index.Definition) { add(def.URI) })
		wt.DoIf(references, func() { users, _ := s.facts.Dependents(scope, key); wt.Each(users, add) })
	}
	if candidates == nil {
		return docs, true
	}
	complete := candidates.Complete && !candidates.Truncated
	for _, cand := range candidates.Items {
		if cur := s.files[cand.URI]; !fileOK(cur) || cur.revision != cand.Revision || cur.root != file.root || cur.target.Scope != file.target.Scope {
			complete = false
		} else {
			add(cand.URI)
		}
	}
	return docs, complete
}
func (s *workspaceIndex) domain(ctx context.Context, file *indexedFile) (diags []analysis.Diagnostic, count int) {
	defer wt.CatchStop()
	wt.SetStop(&diags, len(file.summary.Documents) == 0, file.schema)
	catalog, docs, complete := (*workspace.Catalog)(nil), []analysis.Document(nil), false
	s.withRLock(func() {
		if root := s.roots[file.root]; root != nil && root.catalog != nil {
			entry, _, _ := s.facts.GetFile(file.uri)
			catalog, complete = root.catalog, s.scopeComplete(root, file.target.Scope)
			docs, _ = s.related(file, entry.Facts, false, nil)
		}
	})
	wt.SetStop(&diags, catalog == nil, file.schema)
	paths, err := catalog.LocalPaths(ctx, file.summary.Repositories)
	wt.SetStop2(&diags, &count, err != nil, append(slices.Clone(file.schema), inputDiagnostic(file.spelling, err)), len(docs))
	diags = slices.Clone(file.schema)
	for _, d := range analysis.Domain(docs, analysis.DomainOptions{Context: ctx, Complete: complete, ControlPlaneNamespace: catalog.Input.Config.ControlPlaneNamespace, ReferencePolicy: catalog.Input.Config.ReferencePolicy, LocalPaths: paths}) {
		wt.AppendIf(&diags, d.URI == file.spelling, d)
	}
	return diags, len(docs)
}
func (s *workspaceIndex) process(ctx context.Context, uri source.URI, read bool, releaseRead func(), result *completed) {
	defer wt.CatchStop()
	old, root, b, opened, rootPath := (*indexedFile)(nil), (*indexedRoot)(nil), buffer{}, false, ""
	path, _ := workspace.PathFromURI(string(uri))
	s.withRLock(func() {
		old, rootPath = s.files[uri], workspace.Owner(s.rootOrder, path)
		b, opened = s.open[uri]
		root = s.roots[rootPath]
	})
	wt.StopIf(old == nil || root == nil || root.catalog == nil)
	expectedEvent, catalog, spelling, file := old.event, root.catalog, wt.Pick(opened, cmp.Or(string(b.snapshot.URI()), b.uri, string(uri)), string(uri)), old
	if read || old.revision == 0 {
		target, included, err := catalog.Select(path, opened)
		remove := func() {
			p := publication{}
			s.withLock(func() {
				if cur := s.files[uri]; cur != nil && cur.event == expectedEvent {
					p = s.remove(uri)
				}
			})
			wt.DoIf(p.uri != "", func() { result.publications, result.unchIn = append(result.publications, p), false })
			wt.StopIf(true)
		}
		wt.DoIf(err == nil && !included, remove)
		snapshot := source.Snapshot{}
		if opened {
			if b.unavailable != "" {
				err = fmt.Errorf("%s", b.unavailable)
			} else if cur, stillOpen := s.documents.Snapshot(b.snapshot.URI()); !stillOpen || cur.Revision() != b.snapshot.Revision() {
				return
			} else {
				snapshot = b.snapshot
			}
		} else if err == nil {
			if ticket, beginErr := s.documents.BeginRead(source.URI(spelling)); beginErr != nil {
				err = beginErr
			} else if text, readErr := workspace.ReadFile(ctx, path); readErr != nil {
				result.stats.DiskReads++
				s.documents.DiscardRead(ticket)
				err = readErr
			} else {
				result.stats.DiskReads++
				snapshot, err = s.documents.PublishRead(ticket, text)
			}
		}
		wt.DoIf(!opened && os.IsNotExist(err), remove)
		wt.StopIf(errors.Is(err, shared.ErrStale) || errors.Is(err, shared.ErrOverlay))
		file = &indexedFile{uri: uri, path: path, spelling: spelling, root: rootPath, target: target, err: err, event: expectedEvent}
		wt.DoIf(snapshot.URI() != "", func() { file.hash, file.revision = sha256.Sum256([]byte(snapshot.Text())), snapshot.Revision() })
		same := err == nil && old.err == nil && old.hash == file.hash && old.target == target && old.spelling == spelling
		if same {
			cp := *old
			file, cp.revision, cp.invalidated = &cp, snapshot.Revision(), false
		} else if err == nil {
			checked := analysis.Result{}
			if workspace.IsHelmTemplate(rootPath, path, snapshot) {
				checked.Incomplete = true
				wt.AppendIf(&checked.Diagnostics, analysis.HelmSourceOwned(ctx, snapshot), diag(spelling, "HELM_UNRENDERED", 3, helmUnrenderedMsg))
			} else {
				s.analyzer.BeginFile()
				checked, err = s.analyzer.Analyze(ctx, snapshot, target.Version)
				s.analyzer.BeginFile()
				result.stats.ParsedFiles++
			}
			if err == nil {
				limited := false
				file.summary = analysis.Summarize(checked.Documents, catalog.Input.Config.ControlPlaneNamespace)
				file.schema, limited = boundedDiagnostics(checked.Diagnostics)
				file.incomplete = checked.Incomplete || limited
			}
		}
		aborted := false
		s.withLock(func() {
			cur := s.files[uri]
			if cur == nil || cur.event != expectedEvent {
				aborted = true
				return
			}
			wt.Set(&err, err == nil && s.summaryBytes-cur.bytes+retainedFileBytes(file) > indexSummaryBytes, errSummaryBudget)
			change := index.Change{}
			if err == nil {
				if ticket, bErr := s.facts.Begin(uri, indexScope(rootPath, target.Scope), file.revision); bErr != nil {
					err = bErr
				} else if same {
					change, err = s.facts.Reuse(ticket)
					wt.Add(ctx, "indexFactReuses", 1)
				} else {
					change, err = s.facts.Commit(ticket, file.summary.Facts)
				}
			}
			if err != nil {
				file.err, file.incomplete, file.summary, file.schema = err, true, analysis.Summary{}, []analysis.Diagnostic{inputDiagnostic(spelling, err)}
				change, _ = s.facts.Remove(uri)
			}
			root.issues[cur.target.Scope] -= wt.B2i(cur.err != nil || cur.incomplete)
			root.issues[file.target.Scope] += wt.B2i(file.err != nil || file.incomplete)
			root.scopeInvalid[cur.target.Scope] -= wt.B2i(cur.invalidated)
			file.invalidated, file.seen, file.workRead, file.summary.Facts = false, root.membership.Observe(), cur.workRead, index.Facts{}
			file.bytes = retainedFileBytes(file)
			s.summaryBytes, s.files[uri] = s.summaryBytes+file.bytes-cur.bytes, file
			root.projectGeneration[file.target.Scope] += uint64(wt.B2i(!same && (hasProject(cur.summary) || hasProject(file.summary))))
			root.finalDomain = root.finalDomain || cur.incomplete != file.incomplete || (cur.err != nil) != (file.err != nil)
			s.enqueueAffected(uri, change)
		})
		wt.StopIf(aborted)
		wt.Set(&result.unchIn, !same, false)
	}
	releaseRead()
	diags, count := s.domain(ctx, file)
	result.stats.DomainDocuments += count
	diags, limited := boundedDiagnostics(diags)
	cp, phase, ok := *file, "workspace", false
	cp.diagnostics = diags
	s.withLock(func() {
		cur := s.files[uri]
		if cur == nil || cur.event != expectedEvent || cur.invalidated {
			return
		}
		ok, cp.bytes = true, retainedFileBytes(&cp)
		if limited || s.summaryBytes-cur.bytes+cp.bytes > indexSummaryBytes {
			cp.summary, cp.schema, cp.err, cp.incomplete = analysis.Summary{}, nil, fmt.Errorf("workspace diagnostics exceed retained budget"), true
			cp.diagnostics = []analysis.Diagnostic{inputDiagnostic(spelling, cp.err)}
			root.issues[file.target.Scope] += wt.B2i(!file.incomplete && file.err == nil)
			change, _ := s.facts.Remove(uri)
			s.enqueueAffected(uri, change)
			cp.bytes, diags = retainedFileBytes(&cp), cp.diagnostics
		}
		s.summaryBytes, s.files[uri] = s.summaryBytes+cp.bytes-cur.bytes, &cp
		if !root.discovered || root.scopeReads[file.target.Scope] > 0 || root.scopeReads[""] > 0 {
			phase = "document"
			wt.SetIf(root.discovered, root.deferredDomain, uri, true)
		}
	})
	wt.AppendIf(&result.publications, ok, publication{phase, spelling, wt.Pick(opened, &b.version, nil), diags})
}
func (s *workspaceIndex) processNext(ctx context.Context, result *completed) bool {
	job, root, ok, read, readScope := shared.WorkTicket{}, (*indexedRoot)(nil), false, false, ""
	s.withLock(func() {
		if job, ok = s.queue.Pop(); !ok {
			return
		}
		if start, has := s.queueStarted[job.URI]; has {
			wt.Queue(ctx, time.Since(start))
			delete(s.queueStarted, job.URI)
		}
		if file := s.files[job.URI]; file != nil {
			cp := *file
			root, read, readScope, cp.workRead, s.files[job.URI] = s.roots[file.root], file.workRead, file.target.Scope, false, &cp
		}
	})
	if !ok {
		return false
	}
	defer s.queue.Complete(job)
	defer wt.DoIf(root != nil, func() { s.withLock(func() { root.pending-- }) })
	fileCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	released := false
	releaseRead := func() {
		if read && !released {
			released = true
			wt.DoIf(root != nil, func() { s.withLock(func() { root.readPending--; root.scopeReads[readScope]-- }) })
		}
	}
	defer releaseRead()
	s.process(fileCtx, job.URI, read, releaseRead, result)
	return true
}
func (s *workspaceIndex) advance(ctx context.Context, epoch uint64, roots []string, buffers map[string]buffer, override string, events workspaceEvents) (result completed) {
	started := time.Now()
	s.withLock(func() { s.running = true })
	defer s.withLock(func() {
		s.running = false
		for _, r := range wt.Pick(s.closed, s.roots, nil) {
			wt.CloseIf(r.scanner)
		}
	})
	result = completed{epoch: epoch, incremental: s, unchIn: true, failures: map[string]error{}, stats: runStats{Scope: "incremental", Phase: "indexing"}}
	resetClears := map[source.URI]publication(nil)
	result.publications, resetClears = s.apply(ctx, roots, buffers, override, events)
	s.withLock(func() {
		for path, root := range s.roots {
			wt.Set(&result.stats.FullScan, root.passActive, true)
			wt.AppendIf(&result.stats.AcquisitionRoots, root.passActive, path)
		}
	})
	for _, path := range roots {
		root, canScan := (*indexedRoot)(nil), false
		s.withRLock(func() { root = s.roots[path]; canScan = root != nil && root.scanner != nil && s.queue.Backlog() == 0 })
		if !canScan || s.queue.Len() >= indexQueueLimit-indexScanWork {
			continue
		}
		batch, err := root.scanner.Next(ctx, indexScanWork)
		s.withLock(func() {
			result.stats.DiscoveryWork += batch.Visited
			for _, fp := range batch.Files {
				uri := canonURI(fp)
				if _, inc, selErr := root.catalog.Select(fp, false); workspace.Owner(roots, fp) != root.catalog.Input.Root || (selErr == nil && !inc) {
					continue
				}
				if s.files[uri] == nil && len(s.files) >= indexFileLimit {
					wt.CloseIf(root.scanner)
					root.err, root.scanner, root.discovered, root.scanComplete = errFileLimit, nil, true, false
					break
				}
				old := s.files[uri]
				wt.Call3(old == nil || !root.membership.Seen(old.seen), s.enqueue, uri, true, shared.Background)
			}
			wt.Set(&root.err, err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded), err)
			if batch.Done && root.scanner != nil {
				root.discovered, root.scanComplete = true, batch.Complete
				wt.Set(&root.err, !batch.Complete && root.err == nil, errDiscoveryIncomplete)
				wt.CloseIf(root.scanner)
				root.scanner = nil
				if root.membership.Finish(root.scanPass, batch.Complete) {
					for uri, file := range s.files {
						_, opened := s.open[uri]
						wt.DoIf(file.root == path && root.scanPass.Missing(file.seen) && !opened, func() { result.publications = append(result.publications, s.remove(uri)) })
					}
				}
			}
		})
	}
	for i := 0; i < indexBatchFiles && ctx.Err() == nil && (i == 0 || time.Since(started) < 40*time.Millisecond); i++ {
		if !s.processNext(ctx, &result) {
			more := false
			s.withLock(func() { more = len(s.files) <= indexBatchFiles-(i+1) && s.enqueueReadyDomainLocked() })
			if !more || !s.processNext(ctx, &result) {
				break
			}
		}
	}
	s.withLock(func() {
		for uri, clearPub := range resetClears {
			wt.AppendIf(&result.publications, s.files[uri] == nil, clearPub)
		}
		s.enqueueReadyDomainLocked()
		for path, root := range s.roots {
			if root.catalog != nil {
				result.inputs = append(result.inputs, root.catalog.Input)
				wt.DoIf(root.discovered && root.pending == 0 && root.rescan, func() { root.rescan = false; s.startScan(root) })
			}
			if root.err != nil {
				result.failures[path] = root.err
				uri := workspace.FileURI(configFile(path))
				wt.Set(&uri, s.open[source.URI(uri)].uri != "", s.open[source.URI(uri)].uri)
				result.publications = append(result.publications, publication{uri: uri, diagnostics: []analysis.Diagnostic{inputDiagnostic(uri, root.err)}})
			}
			wt.Set(&root.passActive, root.discovered && root.pending == 0 && !root.rescan, false)
			result.more = result.more || root.scanner != nil || root.pending > 0
		}
		result.stats.QueueDepth, result.stats.SummaryBytes, result.stats.KnownFiles, result.stats.State = s.queue.Len(), s.summaryBytes, len(s.files), wt.Pick(result.more, "Indexing", "Ready")
		for _, root := range s.roots {
			wt.Set(&result.stats.State, !root.discovered && root.catalog != nil, "Discovering")
			wt.Set(&result.stats.State, root.err != nil || slices.ContainsFunc(slices.Collect(maps.Values(root.issues)), func(n int) bool { return n > 0 }), "Limited")
		}
	})
	result.stats.Complete, result.stats.ElapsedMilliseconds = !result.more && result.stats.State == "Ready", time.Since(started).Milliseconds()
	return result
}
func (s *workspaceIndex) lookup(uri string) (file *indexedFile, cat *workspace.Catalog, complete bool) {
	if path, err := workspace.PathFromURI(uri); err == nil {
		s.withRLock(func() {
			file = s.files[canonURI(path)]
			root := s.roots[workspace.Owner(s.rootOrder, path)]
			wt.DoIf(root != nil && (root.catalog == nil || root.configEvent == s.configEvents[root.catalog.Input.Root]), func() { cat, complete = root.catalog, file != nil && s.scopeComplete(root, file.target.Scope) })
		})
	}
	return
}
func (s *workspaceIndex) retryPublications(values []publication, buffers map[string]buffer) (clears []publication) {
	opened := map[source.URI]bool{}
	for sp := range buffers {
		if path, err := workspace.PathFromURI(sp); err == nil {
			opened[canonURI(path)] = true
		}
	}
	s.withLock(func() {
		for _, v := range values {
			if path, err := workspace.PathFromURI(v.uri); err == nil {
				if uri := canonURI(path); s.files[uri] != nil {
					s.enqueue(uri, false, shared.Related)
				} else if !opened[uri] && len(v.diagnostics) == 0 {
					clears = append(clears, publication{uri: v.uri, diagnostics: []analysis.Diagnostic{}})
				}
			}
		}
	})
	return
}
func (s *workspaceIndex) enqueueReadyDomainLocked() bool {
	enqueued := false
	for path, root := range s.roots {
		if root.catalog == nil {
			continue
		}
		if root.discovered && root.readPending == 0 && root.finalDomain {
			root.finalDomain = false
			for uri, file := range s.files {
				_, opened := s.open[uri]
				wt.DoIf(file.root == path && (len(file.summary.Documents) > 0 || len(file.schema) > 0 || file.incomplete || opened), func() { s.enqueue(uri, false, shared.Background); enqueued = true })
			}
		}
		for uri := range root.deferredDomain {
			file := s.files[uri]
			ready := file != nil && root.scopeReads[file.target.Scope] == 0 && root.scopeReads[""] == 0
			wt.DelIf(file == nil || ready, root.deferredDomain, uri)
			wt.Call3(ready, s.enqueue, uri, false, shared.Related)
			enqueued = enqueued || ready
		}
	}
	return enqueued
}
func findCachedCheck(ctx context.Context, previous completed, snap source.Snapshot, target workspace.Target) (analysis.Result, bool) {
	target = stripTarget(target)
	for _, sc := range previous.scopes {
		for _, prev := range sc.files {
			if prev.Snapshot.URI() == snap.URI() && stripTarget(prev.Target) == target && prev.Snapshot.Text() == snap.Text() && prev.Snapshot.Revision() == snap.Revision() {
				if val, ok := sc.checked[snap.URI()]; ok {
					wt.Add(ctx, "factsRestored", int64(len(val.Documents)))
					wt.Add(ctx, "resultCacheHits", 1)
					return val, true
				}
			}
		}
	}
	return analysis.Result{}, false
}
func (s *workspaceIndex) query(ctx context.Context, m message, latest, local completed, buffers map[string]buffer, roots []string, override string, epoch uint64) (result completed) {
	result = completed{epoch: epoch, editGeneration: latest.editGeneration, incremental: s}
	defer wt.Catch(&result.err)
	uri := queryURI(m)
	wt.Reqf(uri != "", "invalid query params")
	localInput := func() completed {
		res := analyze(ctx, epoch, roots, buffers, override, local, true, uri, s.schemas)
		res.editGeneration = latest.editGeneration
		return res
	}
	path := wt.Must(workspace.PathFromURI(uri))
	if workspace.Owner(roots, path) == "" {
		return completed{epoch: epoch}
	}
	old, catalog, complete := s.lookup(uri)
	if catalog == nil || (override != "" && slices.ContainsFunc(catalog.Input.Targets, func(t workspace.Target) bool { return t.Version != override })) {
		return localInput()
	}
	for sp, b := range buffers {
		if cfgPath, _ := workspace.PathFromURI(sp); cfgPath == configFile(catalog.Input.Root) && (b.unavailable != "" || len(catalog.Input.Targets) == 0 || catalog.Input.Targets[0].ConfigHash != sha256Text(b.snapshot.Text())) {
			return localInput()
		}
	}
	if filepath.Base(path) == ".argocd-ls.yaml" {
		wt.Chk(s.withQueryRLock(ctx, func() {
			for rootPath, root := range s.roots {
				if root.catalog != nil {
					in := root.catalog.Input
					in.Complete = root.pending == 0
					for _, t := range root.catalog.Input.Targets {
						c := s.scopeComplete(root, t.Scope) && root.pending == 0
						in.Complete, result.scopes = in.Complete && c, append(result.scopes, scopeResult{root: rootPath, scope: t.Scope, options: analysis.DomainOptions{Complete: c}})
					}
					result.inputs = append(result.inputs, in)
				}
			}
			for _, f := range s.files {
				result.publications = append(result.publications, publication{uri: f.spelling, diagnostics: f.diagnostics})
			}
		}))
		return result
	}
	_, openBuf, opened := findBufferPath(buffers, path)
	wt.Reqf(!opened || openBuf.unavailable == "", "%s", openBuf.unavailable)
	snapshot := openBuf.snapshot
	if !opened {
		text, rev := wt.Must(workspace.ReadFile(ctx, path)), source.Revision(1)
		wt.DoIf(old != nil, func() { rev = old.revision })
		snapshot, complete = wt.Must(source.New(source.URI(uri), rev, text)), complete && old != nil && old.hash == sha256.Sum256([]byte(text))
	}
	file, included, skipped, err := catalog.File(snapshot, path, opened)
	wt.Chk(err)
	wt.StopIf(!included)
	checked, reused := analysis.Result{}, false
	if skipped {
		wt.StopIf(m.Method != "textDocument/definition" && m.Method != "textDocument/documentSymbol")
		checked.Documents, checked.Incomplete, reused = analysis.HelmSourceDocuments(ctx, snapshot, file.Target.Version), true, true
	} else {
		checked, reused = findCachedCheck(ctx, local, snapshot, file.Target)
	}
	if !reused {
		analyzer := newAnalyzer(s.schemas)
		wt.Each(local.scopes, func(sc scopeResult) { analyzer.ReuseSchemas(sc.documents) })
		checked = wt.Must(analyzer.Analyze(ctx, snapshot, file.Target.Version))
	}
	if p, ok := parseParams(m.Params); m.Method == "textDocument/definition" && checked.Incomplete && !skipped && ok {
		if rec := analysis.RecoverProjectUse(ctx, snapshot, file.Target.Version, p.Position); rec != nil {
			checked.Documents = append(slices.Clone(checked.Documents), *rec)
		}
	}
	if m.Method == "textDocument/hover" || m.Method == "textDocument/documentSymbol" {
		wt.Chk(s.withQueryRLock(ctx, func() { s.checkCatalog(catalog.Input.Root, catalog) }))
		proof := &readProof{engine: s, catalog: catalog, scope: indexScope(catalog.Input.Root, file.Target.Scope), scopeName: file.Target.Scope, localOnly: true, hashes: map[source.URI][32]byte{}}
		wt.SetIf(!opened, proof.hashes, canonURI(path), sha256.Sum256([]byte(snapshot.Text())))
		result.queryProof, result.inputs, result.scopes = proof, []workspace.Input{catalog.Input}, []scopeResult{{map[source.URI]analysis.Result{snapshot.URI(): checked}, catalog.Input.Root, file.Target.Scope, []workspace.File{file}, checked.Documents, analysis.DomainOptions{Context: ctx, ControlPlaneNamespace: catalog.Input.Config.ControlPlaneNamespace, ReferencePolicy: catalog.Input.Config.ReferencePolicy}}}
		return result
	}
	summary := analysis.Summarize(checked.Documents, catalog.Input.Config.ControlPlaneNamespace)
	selected := &indexedFile{uri: canonURI(path), path: path, spelling: string(snapshot.URI()), root: catalog.Input.Root, target: file.Target, hash: sha256.Sum256([]byte(snapshot.Text())), summary: summary}
	allProjects, references := slices.Contains([]string{"textDocument/completion", "textDocument/codeAction", "codeAction/resolve"}, m.Method), slices.Contains([]string{analysisStatusM, "textDocument/references", "textDocument/codeAction", "codeAction/resolve"}, m.Method)
	candidates, candGen := (*index.SymbolQueryResult)(nil), uint64(0)
	if allProjects {
		wt.Chk(s.withQueryRLock(ctx, func() { candGen = s.checkCatalog(selected.root, catalog).projectGeneration[selected.target.Scope] }))
		matches, err := s.facts.SymbolsWithPrefixContext(ctx, indexScope(selected.root, selected.target.Scope), analysis.ProjectKey(catalog.Input.Config.ControlPlaneNamespace, ""), "", 1000, workspaceSymbolWork/2)
		wt.DoIf(err != nil, func() { wt.Chk(ctx.Err()); matches, allProjects = index.SymbolQueryResult{}, false })
		candidates = &matches
	}
	documents, proof, files := []analysis.Document(nil), (*readProof)(nil), []workspace.File{file}
	wt.Chk(s.withQueryRLock(ctx, func() {
		root := s.checkCatalog(selected.root, catalog)
		wt.Set2(&candidates, &allProjects, allProjects && root.projectGeneration[selected.target.Scope] != candGen, &index.SymbolQueryResult{}, false)
		candsComplete := false
		documents, candsComplete = s.related(selected, summary.Facts, references, candidates)
		result.candidatesTruncated, complete = !candsComplete, complete && candsComplete
		proof = &readProof{engine: s, catalog: catalog, scope: indexScope(selected.root, selected.target.Scope), scopeName: selected.target.Scope, complete: complete, hashes: map[source.URI][32]byte{}, candidates: map[index.Key][]index.Definition{}, uses: map[index.Key][]index.Use{}, allProjects: allProjects, projectGeneration: root.projectGeneration[selected.target.Scope]}
		wt.SetIf(!opened, proof.hashes, selected.uri, selected.hash)
		for key := range collectFactKeys(summary.Facts, references) {
			proof.candidates[key], _ = s.facts.Definitions(proof.scope, key)
			wt.DoIf(references, func() { proof.uses[key], _ = s.facts.References(proof.scope, key) })
		}
		seen := map[source.URI]bool{selected.uri: true}
		for _, doc := range documents {
			p, _ := workspace.PathFromURI(string(doc.Snapshot.URI()))
			if canonical := canonURI(p); !seen[canonical] {
				seen[canonical] = true
				if rel := s.files[canonical]; rel != nil {
					proof.hashes[canonical], files = rel.hash, append(files, workspace.File{Snapshot: doc.Snapshot, Path: rel.path, Target: rel.target})
				}
			}
		}
	}))
	kept := append(slices.Clone(checked.Documents), wt.Filter(documents, func(doc analysis.Document) bool { return doc.Snapshot.URI() != snapshot.URI() })...)
	paths, err := catalog.LocalPaths(ctx, summary.Repositories)
	complete = complete && err == nil && !checked.Incomplete
	proof.complete, result.queryProof, result.inputs, result.scopes = complete, proof, []workspace.Input{catalog.Input}, []scopeResult{{map[source.URI]analysis.Result{snapshot.URI(): checked}, selected.root, selected.target.Scope, files, kept, analysis.DomainOptions{Context: ctx, Complete: complete, LocalPaths: paths, ControlPlaneNamespace: catalog.Input.Config.ControlPlaneNamespace, ReferencePolicy: catalog.Input.Config.ReferencePolicy}}}
	return result
}
func (s *workspaceIndex) proofValid(proof *readProof) (ok bool) {
	defer wt.CatchOK(&ok)
	s.mu.RLock()
	defer s.mu.RUnlock()
	root := s.roots[proof.root]
	wt.StopIf(root == nil || root.catalog != proof.catalog || s.configEvents[proof.root] != root.configEvent || (proof.complete && !s.scopeComplete(root, proof.scopeName)) || (proof.allProjects && root.projectGeneration[proof.scopeName] != proof.projectGeneration))
	if proof.allScope {
		_, st := s.facts.Definitions(proof.scope, "")
		wt.StopIf(st.Generation != proof.scopeGeneration || !s.scopeComplete(root, proof.scopeName))
	}
	for uri, hash := range proof.hashes {
		f := s.files[uri]
		wt.StopIf(f == nil || f.hash != hash || f.err != nil || f.invalidated)
	}
	for key, cands := range proof.candidates {
		cur, _ := s.facts.Definitions(proof.scope, key)
		wt.StopIf(!reflect.DeepEqual(cur, cands))
	}
	for key, uses := range proof.uses {
		cur, _ := s.facts.References(proof.scope, key)
		wt.StopIf(!reflect.DeepEqual(cur, uses))
	}
	return true
}
func symbolCmp(a, b workspaceSymbol) int {
	return cmp.Or(cmp.Compare(a.Location.URI, b.Location.URI), cmp.Compare(a.Location.Range.Start.Line, b.Location.Range.Start.Line), cmp.Compare(a.Location.Range.Start.Character, b.Location.Range.Start.Character), cmp.Compare(a.Name, b.Name), cmp.Compare(a.ContainerName, b.ContainerName))
}
func (h symbolHeap) Len() int           { return len(h) }
func (h symbolHeap) Less(i, j int) bool { return symbolCmp(h[j].symbol, h[i].symbol) < 0 }
func (h symbolHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *symbolHeap) Push(v any)        { *h = append(*h, v.(symbolEntry)) }
func (h *symbolHeap) Pop() any          { old := *h; v := old[len(old)-1]; *h = old[:len(old)-1]; return v }
func (s *workspaceIndex) queryReadLock(ctx context.Context) error {
	if err := ctx.Err(); err != nil || s.mu.TryRLock() {
		return err
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			if err := ctx.Err(); err != nil || s.mu.TryRLock() {
				return err
			}
		}
	}
}
func (s *workspaceIndex) collectSymbols(ctx context.Context, rootPath, scope, query string, collected *symbolCollection) (err error) {
	defer wt.Catch(&err)
	const limit = 20000
	for _, prefix := range []index.Key{"resource:", analysis.ProjectKey("", "")} {
		remaining := workspaceSymbolWork - collected.work
		wt.ChkIf(remaining <= 0, index.ErrQueryBudget)
		matches, e := s.facts.SymbolsWithPrefixContext(ctx, indexScope(rootPath, scope), prefix, query, limit, remaining)
		collected.work += matches.Work
		wt.Chk(e)
		collected.complete = collected.complete && !matches.Truncated
		for _, match := range matches.Items {
			wt.Chk(ctx.Err())
			file := (*indexedFile)(nil)
			wt.Chk(s.withQueryRLock(ctx, func() { file = s.files[match.URI] }))
			ordinal, ok := strings.CutPrefix(string(match.Symbol.ID), "document:")
			ordinal, _, _ = strings.Cut(ordinal, ":")
			n, convErr := strconv.Atoi(ordinal)
			if !fileOK(file) || file.root != rootPath || file.target.Scope != scope || file.revision != match.Revision || !ok || convErr != nil || n < 0 || n >= len(file.summary.Documents) {
				collected.complete = false
				continue
			}
			doc := file.summary.Documents[n]
			items := analysis.Symbols([]analysis.Document{doc}, string(doc.Snapshot.URI()))
			if len(items) != 1 || items[0].Name != match.Symbol.Name {
				collected.complete = false
				continue
			}
			entry := symbolEntry{workspaceSymbol{items[0].Name, items[0].Kind, analysis.Location{URI: string(doc.Snapshot.URI()), Range: items[0].SelectionRange}, doc.Kind}, match.URI, match.Revision}
			if len(collected.retained) < limit {
				heap.Push(&collected.retained, entry)
			} else if collected.complete = false; symbolCmp(entry.symbol, collected.retained[0].symbol) < 0 {
				collected.retained[0] = entry
				heap.Fix(&collected.retained, 0)
			}
		}
	}
	return nil
}
func (s *workspaceIndex) workspaceSymbols(ctx context.Context, query string) (result []workspaceSymbol, proof *symbolReadProof, complete bool, err error) {
	defer func() { wt.DoIf(err != nil, func() { result, proof, complete = nil, nil, false }) }()
	defer wt.Catch(&err)
	proof, collected, roots := &symbolReadProof{map[string]*workspace.Catalog{}, map[string]uint64{}, map[source.URI]source.Revision{}}, symbolCollection{complete: true}, []string(nil)
	wt.Chk(s.withQueryRLock(ctx, func() { roots = s.rootOrder }))
	for _, rootPath := range roots {
		wt.Chk(ctx.Err())
		catalog := (*workspace.Catalog)(nil)
		wt.Chk(s.withQueryRLock(ctx, func() {
			root := s.roots[rootPath]
			wt.DoIf(root != nil && root.catalog != nil && root.err == nil, func() {
				catalog, proof.catalogs[rootPath], proof.events[rootPath] = root.catalog, root.catalog, root.configEvent
			})
		}))
		if catalog == nil {
			collected.complete = false
			continue
		}
		for _, target := range catalog.Input.Targets {
			wt.Chk(s.withQueryRLock(ctx, func() {
				cur := s.roots[rootPath]
				collected.complete = collected.complete && cur != nil && cur.catalog == catalog && s.scopeComplete(cur, target.Scope)
			}))
			wt.Chk(s.collectSymbols(ctx, rootPath, target.Scope, query, &collected))
		}
	}
	result = wt.Map(collected.retained, func(entry symbolEntry) workspaceSymbol {
		rev, exists := proof.files[entry.uri]
		wt.ChkIf(exists && rev != entry.revision, index.ErrQueryChanged)
		proof.files[entry.uri] = entry.revision
		return entry.symbol
	})
	slices.SortFunc(result, symbolCmp)
	wt.Chk(ctx.Err())
	return result, proof, collected.complete, nil
}
func (s *workspaceIndex) symbolsValid(proof *symbolReadProof) (ok bool) {
	defer wt.CatchOK(&ok)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for path, catalog := range proof.catalogs {
		root := s.roots[path]
		wt.StopIf(root == nil || root.catalog != catalog || s.configEvents[path] != proof.events[path])
	}
	for uri, rev := range proof.files {
		f := s.files[uri]
		wt.StopIf(!fileOK(f) || f.revision != rev)
	}
	return true
}
