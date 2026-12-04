// Package lsp implements a bounded stdio transport and a serial workspace owner.
// Background workers only receive immutable snapshots and publish through epoch checks.
package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	"github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A slow workspace must not consume the independent open-document budget.
const workspaceAnalysisTimeout = 5 * time.Second

type message struct {
	Error  json.RawMessage `json:"error"`
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}
type incoming struct {
	received time.Time
	message  message
	err      error
}
type buffer struct {
	uri         string
	snapshot    source.Snapshot
	version     int
	revision    source.Revision
	unavailable string
}
type publication struct {
	phase       string
	uri         string
	version     *int
	diagnostics []analysis.Diagnostic
}
type publicationInput struct {
	revision source.Revision
	target   workspace.Target
}
type publishedDiagnostic struct {
	payload []byte
	// Only open, successfully checked inputs acquire this stronger-result
	// proof. It retains neither source text nor a workspace summary.
	input *publicationInput
}
type scopeResult struct {
	checked     map[source.URI]analysis.Result
	root, scope string
	files       []workspace.File
	documents   []analysis.Document
	options     analysis.DomainOptions
}

type pendingQuery struct {
	work *worktrace.Recorder
	ctx  context.Context
	stop context.CancelFunc
}

type queryResult struct {
	refusal         *analysis.Refusal
	showExplanation bool
	candidateProof  *readProof
	candidateOpen   *referenceCandidateOpen
	proof           *readProof
	symbolProof     *symbolReadProof
	editGeneration  *uint64 // Configuration pin proofs cover the complete workspace.
	trace           string
	ctx             context.Context
	id              json.RawMessage
	epoch           uint64
	answer          any
	code            int
	why             string
}

type completed struct {
	work                *worktrace.Recorder
	refusal             *analysis.Refusal // Request-local guard explanation; never retained by the index.
	candidatesTruncated bool
	more                bool
	incremental         *workspaceIndex
	queryProof          *readProof
	stats               struct {
		Scope                string   `json:"scope"`
		Root                 string   `json:"root,omitempty"`
		Phase                string   `json:"phase,omitempty"`
		ElapsedMilliseconds  int64    `json:"elapsedMilliseconds"`
		AcquisitionRoots     []string `json:"acquisitionRoots"`
		AcquisitionFallbacks int      `json:"acquisitionFallbacks"`
		RepositoryDecodes    int      `json:"repositoryDecodes"`
		DiskReads            int      `json:"diskReads"`
		ParsedFiles          int      `json:"parsedFiles"`
		DomainDocuments      int      `json:"domainDocuments"`
		FullScan             bool     `json:"fullScan"`
		DiscoveryWork        int      `json:"discoveryWork"`
		KnownFiles           int      `json:"knownFiles"`
		QueueDepth           int      `json:"queueDepth"`
		SummaryBytes         int      `json:"summaryBytes"`
		State                string   `json:"state,omitempty"`
		Complete             bool     `json:"complete"`
	}
	documentOnly    bool
	failures        map[string]error
	editGeneration  uint64
	unchangedInputs bool
	inputs          []workspace.Input
	scopes          []scopeResult
	failureURI      string
	epoch           uint64
	publications    []publication
	err             error
}

// Options configures an LSP session without mutating process-wide environment state.
type Options struct {
	Renderer    Renderer
	SchemaCache *analysis.SchemaCache
	Trace       bool
}

func Run(in io.Reader, out, errOut io.Writer, renderers ...Renderer) int {
	var renderer Renderer
	if len(renderers) > 0 {
		renderer = renderers[0]
	}
	return RunWithOptions(in, out, errOut, Options{
		Renderer: renderer,
		Trace:    os.Getenv("ARGOCD_LS_TRACE") == "1",
	})
}

func RunWithOptions(in io.Reader, out, errOut io.Writer, opts Options) int {
	traceEnabled := opts.Trace || os.Getenv("ARGOCD_LS_TRACE") == "1"
	var traceWriter io.Writer
	if traceEnabled {
		writer := &worktrace.Writer{Out: errOut}
		defer writer.Close()
		errOut = writer
		traceWriter = errOut
	}
	var workSequence uint64
	newWork := func(ctx context.Context, origin, method string, id json.RawMessage, received time.Time) (context.Context, *worktrace.Recorder) {
		if traceWriter == nil {
			return ctx, nil
		}
		workSequence++
		return worktrace.New(ctx, traceWriter, workSequence, origin, method, id, received)
	}
	renderer := opts.Renderer
	rendered := make(chan renderResponse, 1)
	renderBusy := false
	messages := make(chan incoming)
	done := make(chan struct{})
	defer close(done)
	go func() {
		reader := bufio.NewReader(in)
		for {
			m, e := readMessage(reader)
			var received time.Time
			if traceWriter != nil {
				received = time.Now()
			}
			select {
			case messages <- incoming{message: m, err: e, received: received}:
			case <-done:
				return
			}
			if e != nil {
				return
			}
		}
	}()
	results := make(chan completed, 1)
	queries := make(chan queryResult, 8)
	requests := map[string]pendingQuery{}
	// Reservations remain held until workers exit, including after the client
	// cancels and its request ID is removed. Edits cannot occupy read slots.
	readSlots := make(chan struct{}, 4)
	editSlots := make(chan struct{}, 1)
	defer func() {
		for _, request := range requests {
			request.stop()
		}
	}()
	buffers := map[string]buffer{}
	workspaceState := newWorkspaceIndexWithOptions(opts.SchemaCache, traceEnabled)
	compatibility := new(analysis.CompatibilityAnalyzer)
	compatibility.SetSchemaCache(workspaceState.schemas)
	defer workspaceState.close()
	workEvents := workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
	diskGenerations := map[string]uint64{}
	roots := []string{}
	published := map[string]publishedDiagnostic{}
	documentPublished := map[string]publication{}
	epoch := uint64(0)
	editGeneration := uint64(0)
	initialized := false
	shutdown := false
	canEdit := false
	canWatch := false
	canShowDocument := false
	canExplainAction := false
	override := ""
	var cancel, cancelDocument context.CancelFunc
	var latest completed
	var documents completed // Partial facts never become the editable workspace.
	defer func() {
		if cancel != nil {
			cancel()
		}
		if cancelDocument != nil {
			cancelDocument()
		}
	}()
	send := func(value any) error {
		b, e := json.Marshal(value)
		if e != nil {
			return e
		}
		_, e = fmt.Fprintf(out, "Content-Length: %d\r\n\r\n%s", len(b), b)
		return e
	}
	// Keep only the current payload actually sent for each URI. Equal payloads
	// use the new bytes so this state does not retain older result data.
	publish := func(params map[string]any) {
		uri := params["uri"].(string)
		if diagnostics, ok := params["diagnostics"].([]analysis.Diagnostic); ok && diagnostics == nil {
			params["diagnostics"] = []analysis.Diagnostic{}
		}
		if _, ok := params["x-argocd-analysis-scope"]; !ok {
			params["x-argocd-analysis-scope"] = "workspace"
		}
		payload, err := json.Marshal(params)
		if err != nil {
			return
		}
		next := publishedDiagnostic{payload: payload}
		if params["x-argocd-analysis-scope"] == "workspace" {
			if current, opened := buffers[uri]; opened && current.unavailable == "" {
				file, catalog, _ := workspaceState.lookup(uri)
				if catalog != nil && file != nil && file.err == nil && !file.incomplete && !file.invalidated && !workspaceState.queue.Pending(file.uri) && file.revision == current.revision {
					target := file.target
					target.Complete = false
					next.input = &publicationInput{current.revision, target}
				}
			}
		}
		if bytes.Equal(published[uri].payload, payload) {
			published[uri] = next
			return
		}
		if send(map[string]any{"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": json.RawMessage(payload)}) == nil {
			published[uri] = next
		}
	}
	reply := func(id json.RawMessage, value any) {
		_ = send(map[string]any{"jsonrpc": "2.0", "id": id, "result": value})
	}
	reject := func(id json.RawMessage, code int, why string, details ...any) {
		if len(id) > 0 {
			failure := map[string]any{"code": code, "message": why}
			if len(details) > 0 && details[0] != nil {
				failure["data"] = details[0]
			}
			_ = send(map[string]any{"jsonrpc": "2.0", "id": id, "error": failure})
		}
	}
	var active, pending, documentActive, documentPending bool
	debounce := time.NewTimer(time.Hour)
	debounce.Stop()
	defer debounce.Stop()
	var ready <-chan time.Time
	launch := func(inputChanged bool) {
		if inputChanged {
			editGeneration++
		}
		epoch++
		if inputChanged {
			documentPending = true
			if cancelDocument != nil {
				cancelDocument()
			}
		}
		pending = true
		debounce.Reset(120 * time.Millisecond)
		ready = debounce.C
	}
	acceptBuffer := func(uri, text string) (source.Snapshot, error) {
		if old, open := workspaceState.documents.Snapshot(source.URI(uri)); open {
			return workspaceState.documents.Change(source.URI(uri), old.Revision(), []source.Change{{Range: source.Span{Start: 0, End: len(old.Text())}, Text: text}})
		}
		return workspaceState.documents.Open(source.URI(uri), text)
	}
	recordFileEvent := func(uri string) {
		path, err := workspace.PathFromURI(uri)
		root := workspace.Owner(roots, path)
		if err != nil || root == "" {
			return
		}
		workspaceState.documents.Invalidate(source.URI(uri))
		workspaceState.withdraw(uri)
		if filepath.Base(path) == ".argocd-ls.yaml" {
			workEvents.reset[root] = true
		}
		if workEvents.files[uri] || len(workEvents.files) < indexQueueLimit {
			workEvents.files[uri] = true
		} else {
			// Coalescing overflow schedules a bounded full membership pass. The
			// event's already withdrawn facts cannot be served in the meantime.
			workEvents.reconcile[root] = true
		}
	}
	fitsBuffer := func(uri string, size int) bool {
		if size < 0 || size > workspace.MaxFileText {
			return false
		}
		retained := workspaceState.documents.OpenBytes()
		if old, opened := workspaceState.documents.Snapshot(source.URI(uri)); opened {
			retained -= len(old.Text())
		}
		return size <= workspace.MaxRetainedText-retained
	}
	refuseBuffer := func(uri string, version int, revision source.Revision, reason string) {
		workspaceState.documents.Close(source.URI(uri))
		buffers[uri] = buffer{uri: uri, version: version, revision: revision, unavailable: reason}
		recordFileEvent(uri)
		// Release current owner facts immediately. Already-running consumers are
		// cancelled and still must pass the independent epoch delivery guard.
		for _, request := range requests {
			request.stop()
		}
		launch(true)
		publish(map[string]any{"uri": uri, "version": version, "diagnostics": []analysis.Diagnostic{{URI: uri, Code: "INPUT_BUDGET_EXCEEDED", Source: "argocd-ls", Severity: 1, Message: reason}}})
	}
	startAnalysis := func() {
		if shutdown {
			return
		}
		copyBuffers := map[string]buffer{}
		for uri, b := range buffers {
			copyBuffers[uri] = b
		}
		copyRoots := append([]string(nil), roots...)
		current, selected := epoch, override
		if documentPending && !documentActive {
			documentPending, documentActive = false, true
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			ctx, work := newWork(ctx, "document-background", "", nil, time.Time{})
			cancelDocument = stop
			previous := documents
			go func() {
				defer stop()
				work.Start()
				local := analyzeDocumentsWithCache(ctx, current, copyRoots, copyBuffers, selected, previous, "", workspaceState.schemas)
				local.work = work
				work.Finish()
				if ctx.Err() != nil {
					work.Complete("cancelled")
				} else {
					work.Complete("finished")
				}
				select {
				case results <- local:
				case <-done:
				}
			}()
		}
		if active || !pending {
			return
		}
		pending, active = false, true
		ctx, stop := context.WithCancel(context.Background())
		ctx, work := newWork(ctx, "workspace-background", "", nil, time.Time{})
		cancel = stop
		events := workEvents
		workEvents = workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
		go func() {
			defer stop()
			work.Start()
			result := workspaceState.advance(ctx, current, copyRoots, copyBuffers, selected, events)
			result.work = work
			work.Finish()
			if ctx.Err() != nil {
				work.Complete("cancelled")
			} else {
				work.Complete("finished")
			}
			select {
			case results <- result:
			case <-done:
			}
		}()
	}

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ready:
			ready = nil
			startAnalysis()
		case <-ticker.C:
			if initialized && !shutdown {
				for _, root := range roots {
					diskGenerations[root]++
					workEvents.reconcile[root] = true
				}
				launch(false)
			}
		case r := <-rendered:
			renderBusy = false
			if request, ok := requests[string(r.id)]; ok && request.ctx == r.ctx {
				// Some clients show only a generic execute-command error. Surface
				// the concrete saved-input refusal for this explicit preflight,
				// before any rendering proof exists. Cancelled or obsolete render
				// completions must not produce a later notification.
				preflightNotice := r.err != nil && r.proof == nil && r.ctx.Err() == nil
				if r.err == nil && !r.proof.valid(r.ctx, buffers, roots, override, workspaceState.renderEvents(roots)) {
					r.err = fmt.Errorf("render inputs changed while running; request a fresh render action")
				}
				request.stop()
				delete(requests, string(r.id))
				if r.err != nil {
					reject(r.id, -32803, r.err.Error())
					if preflightNotice {
						_ = send(map[string]any{"jsonrpc": "2.0", "method": "window/showMessage", "params": map[string]any{"type": 2, "message": "Argo CD render-check: " + r.err.Error()}})
					}
				} else {
					reply(r.id, r.result)
					_ = send(map[string]any{"jsonrpc": "2.0", "method": "window/showMessage", "params": map[string]any{"type": 3, "message": r.result.Message}})
					if canShowDocument {
						_ = send(map[string]any{"jsonrpc": "2.0", "id": "argocd-render-output", "method": "window/showDocument", "params": map[string]any{"uri": workspace.FileURI(r.result.Output), "takeFocus": true}})
					}
				}
			}

		case q := <-queries:
			if q.trace != "" {
				fmt.Fprint(errOut, q.trace)
			}
			key := string(q.id)
			request, pending := requests[key]
			if !pending || request.ctx != q.ctx {
				continue
			}
			request.stop()
			delete(requests, key)
			if shutdown || (q.epoch != epoch && (q.proof == nil || q.candidateProof != nil)) || (q.editGeneration != nil && *q.editGeneration != editGeneration) || (q.proof != nil && !q.proof.valid(buffers, roots, override, diskGenerations)) || (q.candidateProof != nil && !q.candidateProof.valid(buffers, roots, override, diskGenerations)) || (q.symbolProof != nil && !workspaceState.symbolsValid(q.symbolProof)) {
				reject(q.id, -32801, "analysis changed", analysis.Refuse("STALE_INPUT", "analysis changed"))
				request.work.Reply("stale")
				continue
			}
			if q.code != 0 {
				reject(q.id, q.code, q.why, q.refusal)
				request.work.Reply("refused")
			} else {
				reply(q.id, q.answer)
				request.work.Reply("delivered")
				if q.candidateOpen != nil {
					if err := deliverReferenceCandidate(send, q.id, q.candidateOpen, canShowDocument); err != nil {
						fmt.Fprintln(errOut, "candidate navigation delivery failed:", err)
						return 2
					}
				}
				if status, ok := q.answer.(analysisStatus); ok && q.showExplanation {
					_ = send(map[string]any{"jsonrpc": "2.0", "method": "window/showMessage", "params": map[string]any{"type": 3, "message": status.message()}})
				}
				if report, ok := q.answer.(analysis.CompatibilityReport); ok && q.showExplanation {
					_ = send(map[string]any{"jsonrpc": "2.0", "method": "window/showMessage", "params": map[string]any{"type": 3, "message": report.Message()}})
				}
			}
		case result := <-results:
			if result.documentOnly {
				documentActive = false
			} else {
				active = false
			}
			if result.more {
				pending = true
			}
			if (pending && !active) || (documentPending && !documentActive) {
				debounce.Reset(time.Millisecond)
				ready = debounce.C
			}
			if !result.documentOnly && !result.unchangedInputs {
				// The index commit already happened, even if a newer event makes
				// this batch's diagnostic delivery stale.
				editGeneration++
			}

			if result.epoch != epoch || shutdown {
				result.work.Publish("discarded")
				if !shutdown && !result.documentOnly && len(result.publications) > 0 {
					for _, clear := range workspaceState.retryPublications(result.publications, buffers) {
						publish(map[string]any{"uri": clear.uri, "diagnostics": clear.diagnostics})
						delete(published, clear.uri)
					}
					pending = true
					debounce.Reset(time.Millisecond)
					ready = debounce.C
				}
				if traceEnabled {
					trace, _ := json.Marshal(result.stats)
					fmt.Fprintln(errOut, "argocd-analysis-discarded", string(trace))
				}
				continue
			}
			result.work.Publish("accepted")
			if result.documentOnly {
				if traceEnabled {
					trace, _ := json.Marshal(result.stats)
					fmt.Fprintln(errOut, "argocd-document-analysis", string(trace))
				}
				nextPublished := map[string]publication{}
				targets := map[string]workspace.Target{}
				for _, scope := range result.scopes {
					for _, file := range scope.files {
						target := file.Target
						target.Complete = false
						targets[string(file.Snapshot.URI())] = target
					}
				}
				for _, p := range result.publications {
					current, opened := buffers[p.uri]
					stronger := published[p.uri].input
					workspaceDelivered := opened && stronger != nil && stronger.revision == current.revision && stronger.target == targets[p.uri]
					// Independent workers may finish in either order. A late
					// Schema-only result must not clear already delivered domain
					// diagnostics for this exact accepted input and configuration.
					if previous, ok := documentPublished[p.uri]; (!ok || !reflect.DeepEqual(previous, p)) && !workspaceDelivered {
						publish(map[string]any{"uri": p.uri, "version": p.version, "diagnostics": p.diagnostics, "x-argocd-analysis-scope": "document"})
					}
					nextPublished[p.uri] = p
				}
				documentPublished = nextPublished
				documents = result
				continue
			}
			result.editGeneration = editGeneration
			latest = result
			if traceEnabled {
				trace, _ := json.Marshal(result.stats)
				fmt.Fprintln(errOut, "argocd-analysis", string(trace))
			}
			for _, publication := range sortedPublications(recoverDocumentPublications(result, documents, roots, buffers)) {
				if b, ok := buffers[publication.uri]; ok {
					version := b.version
					publication.version = &version
				}
				phase := publication.phase
				if phase == "" {
					phase = "workspace"
				}
				publish(map[string]any{"uri": publication.uri, "version": publication.version, "diagnostics": publication.diagnostics, "x-argocd-analysis-scope": phase})
				if publication.version == nil && len(publication.diagnostics) == 0 && !workspaceState.retainsURI(publication.uri) {
					delete(published, publication.uri)
				}
			}
			continue
		case event := <-messages:
			if event.err != nil {
				if event.err != io.EOF {
					fmt.Fprintln(errOut, event.err)
				}
				if shutdown {
					return 0
				}
				fmt.Fprintln(errOut, "LSP ended before shutdown")
				return 2
			}
			m := event.message
			if m.Method == "" && strings.HasPrefix(string(m.ID), `"`+referenceCandidateResponsePrefix) {
				continue
			}
			if m.Method == "" && string(m.ID) == `"argocd-render-output"` {
				continue
			}
			if m.Method == "" && string(m.ID) == `"argocd-watch-unregister"` {
				continue
			}
			if m.Method == "" && string(m.ID) == `"argocd-watch-registration"` {
				if len(m.Error) > 0 && string(m.Error) != "null" {
					fmt.Fprintln(errOut, "file watcher registration failed; using 30-second reconciliation")
				}
				continue
			}
			if m.Method == "exit" {
				if shutdown {
					return 0
				}
				return 2
			}
			if m.Method == "initialize" {
				if initialized {
					reject(m.ID, -32600, "already initialized")
					continue
				}
				var p struct {
					Capabilities struct {
						Window struct {
							ShowDocument struct {
								Support bool `json:"support"`
							} `json:"showDocument"`
						} `json:"window"`
						TextDocument struct {
							CodeAction struct {
								LiteralSupport json.RawMessage `json:"codeActionLiteralSupport"`
							} `json:"codeAction"`
						} `json:"textDocument"`
						Workspace struct {
							DidChangeWatchedFiles struct {
								DynamicRegistration bool `json:"dynamicRegistration"`
							} `json:"didChangeWatchedFiles"`
							WorkspaceEdit struct {
								DocumentChanges bool `json:"documentChanges"`
							} `json:"workspaceEdit"`
						} `json:"workspace"`
					} `json:"capabilities"`
					RootURI          string `json:"rootUri"`
					WorkspaceFolders []struct {
						URI string `json:"uri"`
					} `json:"workspaceFolders"`
					InitializationOptions struct {
						TargetVersion string `json:"targetVersion"`
					} `json:"initializationOptions"`
				}
				if json.Unmarshal(m.Params, &p) != nil {
					reject(m.ID, -32602, "invalid initialize params")
					continue
				}
				roots = nil
				if len(p.WorkspaceFolders) > 0 {
					for _, f := range p.WorkspaceFolders {
						if path, e := workspace.PathFromURI(f.URI); e == nil {
							roots = append(roots, path)
						}
					}
				} else if path, e := workspace.PathFromURI(p.RootURI); e == nil {
					roots = append(roots, path)
				}
				if len(roots) == 0 {
					reject(m.ID, -32602, "a local workspace root is required")
					continue
				}
				override = p.InitializationOptions.TargetVersion
				initialized = true
				canEdit = p.Capabilities.Workspace.WorkspaceEdit.DocumentChanges
				canWatch = p.Capabilities.Workspace.DidChangeWatchedFiles.DynamicRegistration
				canShowDocument = p.Capabilities.Window.ShowDocument.Support
				canExplainAction = len(p.Capabilities.TextDocument.CodeAction.LiteralSupport) > 0 && string(p.Capabilities.TextDocument.CodeAction.LiteralSupport) != "null"
				capabilities := map[string]any{
					"textDocumentSync":        map[string]any{"openClose": true, "change": 2, "save": true},
					"hoverProvider":           true,
					"definitionProvider":      true,
					"referencesProvider":      true,
					"documentSymbolProvider":  true,
					"workspaceSymbolProvider": true,
					"completionProvider":      map[string]any{},
					"workspace": map[string]any{
						"workspaceFolders": map[string]any{"supported": true, "changeNotifications": true},
					},
				}
				commands := []string{explainCommand, compatibilityCommand}
				if canExplainAction {
					commands = append(commands, referenceCandidateCommand)
				}
				if canEdit || canExplainAction {
					capabilities["codeActionProvider"] = map[string]any{"resolveProvider": true}
				}
				if canEdit {
					if renderer != nil {
						commands = append(commands, renderCommand)
					}
					capabilities["renameProvider"] = map[string]any{"prepareProvider": true}
				}
				capabilities["executeCommandProvider"] = map[string]any{"commands": commands}
				reply(m.ID, map[string]any{
					"capabilities": capabilities,
					"serverInfo":   map[string]any{"name": "argocd-ls", "version": buildinfo.ServerVersion},
				})
				continue
			}
			if !initialized {
				reject(m.ID, -32002, "server not initialized")
				continue
			}
			if shutdown {
				reject(m.ID, -32600, "server is shut down")
				continue
			}
			showExplanation := false
			candidateRequest := false
			if converted, refusal, handled := referenceCandidateRequest(m, buffers); handled {
				if refusal != nil {
					reject(m.ID, -32801, refusal.Message, refusal)
					continue
				}
				m = converted
				candidateRequest = true
			}
			if m.Method == referenceCandidateMethod && !candidateRequest {
				reject(m.ID, -32601, "candidate navigation requires an explicit candidate command")
				continue
			}
			if m.Method == "workspace/executeCommand" {
				converted, refusal, handled := explainRequest(m, buffers)
				if handled && refusal != nil {
					reject(m.ID, -32801, refusal.Message, refusal)
					continue
				}
				if handled {
					m, showExplanation = converted, true
				}
			}
			if m.Method == "codeAction/resolve" {
				var envelope struct {
					Command json.RawMessage `json:"command"`
				}
				if json.Unmarshal(m.Params, &envelope) == nil && len(envelope.Command) > 0 {
					_, refusal, handled := explainRequest(message{Params: envelope.Command}, buffers)
					if handled {
						if refusal != nil {
							reject(m.ID, -32801, refusal.Message, refusal)
						} else {
							reply(m.ID, json.RawMessage(m.Params))
						}
						continue
					}
				}
			}
			if m.Method == analysisStatusMethod || m.Method == compatibilityMethod {
				b, opened := buffers[queryURI(m)]
				if !opened || b.unavailable != "" {
					refusal := analysis.Refuse("INPUT_UNAVAILABLE", "editor analysis status requires an accepted open buffer")
					reject(m.ID, -32602, refusal.Message, refusal)
					continue
				}
			}
			var extraActions []any
			if canExplainAction && m.Method == "textDocument/codeAction" {
				extraActions = explainActions(m, buffers, roots)
				if len(extraActions) > 0 && explainOnly(m) {
					reply(m.ID, extraActions)
					continue
				}
			}
			switch m.Method {
			case "initialized":
				if canWatch {
					_ = send(map[string]any{"jsonrpc": "2.0", "id": "argocd-watch-registration", "method": "client/registerCapability", "params": map[string]any{"registrations": []any{map[string]any{"id": "argocd-workspace-files", "method": "workspace/didChangeWatchedFiles", "registerOptions": map[string]any{"watchers": []any{map[string]any{"globPattern": "**/*", "kind": 7}}}}}}})
				}
				launch(true)
			case "shutdown":
				if canWatch {
					_ = send(map[string]any{"jsonrpc": "2.0", "id": "argocd-watch-unregister", "method": "client/unregisterCapability", "params": map[string]any{"unregisterations": []any{map[string]any{"id": "argocd-workspace-files", "method": "workspace/didChangeWatchedFiles"}}}})
				}
				shutdown = true
				if cancelDocument != nil {
					cancelDocument()
				}
				for key, request := range requests {
					request.stop()
					reject(json.RawMessage(key), -32800, "server shutting down")
					delete(requests, key)
				}
				epoch++
				if cancel != nil {
					cancel()
				}
				reply(m.ID, nil)
			case "textDocument/didOpen":
				var p struct {
					TextDocument struct {
						URI     string `json:"uri"`
						Version int    `json:"version"`
						Text    string `json:"text"`
					} `json:"textDocument"`
				}
				if json.Unmarshal(m.Params, &p) != nil {
					continue
				}
				if _, e := workspace.PathFromURI(p.TextDocument.URI); e != nil {
					continue
				}
				if old, ok := buffers[p.TextDocument.URI]; ok && p.TextDocument.Version <= old.version {
					continue
				}
				if len(p.TextDocument.URI) > 4096 {
					fmt.Fprintln(errOut, "open URI exceeds input budget")
					continue
				}
				if _, exists := buffers[p.TextDocument.URI]; !exists && len(buffers) >= 2048 {
					fmt.Fprintln(errOut, "open document entry budget exhausted")
					continue
				}
				revision := source.Revision(1)
				if old, ok := buffers[p.TextDocument.URI]; ok {
					revision = old.revision + 1
				}
				if !fitsBuffer(p.TextDocument.URI, len(p.TextDocument.Text)) {
					refuseBuffer(p.TextDocument.URI, p.TextDocument.Version, revision, "open buffer text exceeds the 5 MiB file or 128 MiB retained-text budget")
					continue
				}
				s, e := acceptBuffer(p.TextDocument.URI, p.TextDocument.Text)
				if e != nil {
					fmt.Fprintln(errOut, e)
					continue
				}
				buffers[p.TextDocument.URI] = buffer{snapshot: s, version: p.TextDocument.Version, revision: s.Revision()}
				recordFileEvent(p.TextDocument.URI)
				launch(true)
			case "textDocument/didChange":
				var p struct {
					TextDocument struct {
						URI     string `json:"uri"`
						Version int    `json:"version"`
					} `json:"textDocument"`
					ContentChanges []struct {
						Range *analysis.Range `json:"range"`
						Text  string          `json:"text"`
					} `json:"contentChanges"`
				}
				if json.Unmarshal(m.Params, &p) != nil {
					continue
				}
				old, ok := buffers[p.TextDocument.URI]
				if !ok || p.TextDocument.Version <= old.version {
					continue
				}
				snapshot := old.snapshot
				valid := true
				unavailable := old.unavailable != ""
				budgetFailure := ""
				nextRevision := old.revision + 1
				for _, change := range p.ContentChanges {
					if unavailable {
						if change.Range != nil {
							budgetFailure = "buffer unavailable after budget refusal; send a full replacement or close/reopen"
							valid = false
							break
						}
						if !fitsBuffer(p.TextDocument.URI, len(change.Text)) {
							budgetFailure = "replacement exceeds retained text budget"
							valid = false
							break
						}
						next, e := source.New(source.URI(p.TextDocument.URI), nextRevision, change.Text)
						if e != nil {
							valid = false
							break
						}
						snapshot = next
						nextRevision++
						unavailable = false
						continue
					}
					span := source.Span{Start: 0, End: len(snapshot.Text())}
					if change.Range != nil {
						a, e1 := snapshot.Offset(source.Position{Line: change.Range.Start.Line, UTF16Column: change.Range.Start.Character})
						b, e2 := snapshot.Offset(source.Position{Line: change.Range.End.Line, UTF16Column: change.Range.End.Character})
						if e1 != nil || e2 != nil {
							valid = false
							break
						}
						span = source.Span{Start: a, End: b}
					}
					if !fitsBuffer(p.TextDocument.URI, len(snapshot.Text())-(span.End-span.Start)+len(change.Text)) {
						budgetFailure = "replacement exceeds the 5 MiB file or 128 MiB retained-text budget"
						valid = false
						break
					}
					next, e := snapshot.Apply(nextRevision, []source.Change{{Range: span, Text: change.Text}})
					if e != nil {
						valid = false
						break
					}
					snapshot = next
					nextRevision++
				}
				if unavailable && budgetFailure == "" {
					budgetFailure = "buffer unavailable after budget refusal; send a full replacement or close/reopen"
				}
				if budgetFailure != "" {
					refuseBuffer(p.TextDocument.URI, p.TextDocument.Version, nextRevision, budgetFailure)
					continue
				}
				if valid {
					accepted, err := acceptBuffer(p.TextDocument.URI, snapshot.Text())
					if err != nil {
						refuseBuffer(p.TextDocument.URI, p.TextDocument.Version, nextRevision, err.Error())
						continue
					}
					snapshot = accepted
					recordFileEvent(p.TextDocument.URI)
					buffers[p.TextDocument.URI] = buffer{snapshot: snapshot, version: p.TextDocument.Version, revision: snapshot.Revision()}
					launch(true)
				} else {
					fmt.Fprintln(errOut, "rejected invalid incremental edit")
				}
			case "textDocument/didClose":
				var p struct {
					TextDocument struct {
						URI string `json:"uri"`
					} `json:"textDocument"`
				}
				if json.Unmarshal(m.Params, &p) == nil {
					_, existed := buffers[p.TextDocument.URI]
					workspaceState.documents.Close(source.URI(p.TextDocument.URI))
					recordFileEvent(p.TextDocument.URI)
					delete(buffers, p.TextDocument.URI)
					delete(documentPublished, p.TextDocument.URI)
					if existed {
						publish(map[string]any{"uri": p.TextDocument.URI, "diagnostics": []analysis.Diagnostic{}, "x-argocd-analysis-scope": "document"})
					}
					launch(existed)
				}
			case "textDocument/didSave", "workspace/didChangeWatchedFiles":
				var event struct {
					TextDocument struct {
						URI string `json:"uri"`
					} `json:"textDocument"`
					Changes []struct {
						URI string `json:"uri"`
					} `json:"changes"`
				}
				_ = json.Unmarshal(m.Params, &event)
				changedRoots := map[string]bool{}
				if event.TextDocument.URI != "" {
					p, _ := workspace.PathFromURI(event.TextDocument.URI)
					changedRoots[workspace.Owner(roots, p)] = true
					recordFileEvent(event.TextDocument.URI)
				}
				for _, change := range event.Changes {
					p, _ := workspace.PathFromURI(change.URI)
					changedRoots[workspace.Owner(roots, p)] = true
					recordFileEvent(change.URI)
				}
				if len(changedRoots) == 0 {
					for _, root := range roots {
						changedRoots[root] = true
						workEvents.reconcile[root] = true
					}
				}
				for root := range changedRoots {
					diskGenerations[root]++
				}
				launch(false)
			case "workspace/didChangeWorkspaceFolders":
				previousRoots := append([]string(nil), roots...)
				var p struct {
					Event struct {
						Added []struct {
							URI string `json:"uri"`
						} `json:"added"`
						Removed []struct {
							URI string `json:"uri"`
						} `json:"removed"`
					} `json:"event"`
				}
				if json.Unmarshal(m.Params, &p) != nil {
					continue
				}
				for _, f := range p.Event.Removed {
					path, e := workspace.PathFromURI(f.URI)
					if e != nil {
						continue
					}
					workspaceState.invalidateRoot(path)
					remaining := roots[:0]
					for _, r := range roots {
						if r != path {
							remaining = append(remaining, r)
						}
					}
					roots = remaining
				}
				for _, f := range p.Event.Added {
					path, e := workspace.PathFromURI(f.URI)
					if e != nil {
						continue
					}
					workspaceState.invalidateRoot(path)
					// A remove/add pair may be coalesced before a worker runs.
					// Re-establish its membership and publications even then.
					workEvents.reset[path] = true
					exists := false
					for _, r := range roots {
						if r == path {
							exists = true
						}
					}
					if !exists {
						roots = append(roots, path)
					}
				}
				sort.Slice(roots, func(i, j int) bool {
					if len(roots[i]) != len(roots[j]) {
						return len(roots[i]) > len(roots[j])
					}
					return roots[i] < roots[j]
				})
				for uri := range published {
					path, _ := workspace.PathFromURI(uri)
					if workspace.Owner(roots, path) == "" {
						publish(map[string]any{"uri": uri, "diagnostics": []analysis.Diagnostic{}})
						delete(published, uri)
					}
				}
				launch(!reflect.DeepEqual(previousRoots, roots))
			case "workspace/didChangeConfiguration":
				var p struct {
					Settings struct {
						TargetVersion string `json:"targetVersion"`
					} `json:"settings"`
				}
				if json.Unmarshal(m.Params, &p) == nil {
					changed := override != p.Settings.TargetVersion
					override = p.Settings.TargetVersion
					if changed {
						for _, root := range roots {
							workEvents.reset[root] = true
						}
					}
					launch(changed)
				}

			case "workspace/executeCommand":
				var params struct {
					Command   string           `json:"command"`
					Arguments []renderArgument `json:"arguments"`
				}
				if renderer == nil || json.Unmarshal(m.Params, &params) != nil || params.Command != renderCommand || len(params.Arguments) != 1 {
					reject(m.ID, -32602, "unsupported render command")
					continue
				}
				if renderBusy {
					reject(m.ID, -32803, "render-check is already running")
					continue
				}
				if _, exists := requests[string(m.ID)]; exists {
					reject(m.ID, -32600, "duplicate request id")
					continue
				}
				ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
				requests[string(m.ID)] = pendingQuery{ctx: ctx, stop: stop}
				renderBusy = true
				copied := map[string]buffer{}
				for uri, b := range buffers {
					copied[uri] = b
				}
				selectedRoots := append([]string(nil), roots...)
				target := override
				renderEvents := workspaceState.renderEvents(selectedRoots)
				go func() {
					result, proof, err := renderSaved(ctx, renderer, params.Arguments[0], copied, selectedRoots, target, renderEvents)
					select {
					case rendered <- renderResponse{ctx, m.ID, result, proof, err}:
					case <-done:
					}
				}()

			case analysisStatusMethod, compatibilityMethod, referenceCandidateMethod, "textDocument/codeAction", "codeAction/resolve", "textDocument/definition", "textDocument/references", "textDocument/documentSymbol", "textDocument/hover", "textDocument/completion", "workspace/symbol", "textDocument/prepareRename", "textDocument/rename":
				key := string(m.ID)
				if _, exists := requests[key]; exists {
					reject(m.ID, -32600, "duplicate request id")
					continue
				}
				slots := readSlots
				if m.Method == analysisStatusMethod || m.Method == compatibilityMethod || m.Method == referenceCandidateMethod || m.Method == "textDocument/codeAction" || m.Method == "codeAction/resolve" || m.Method == "textDocument/rename" || m.Method == "textDocument/prepareRename" || m.Method == "workspace/symbol" || m.Method == "textDocument/references" {
					slots = editSlots
				}
				select {
				case slots <- struct{}{}:
				default:
					reject(m.ID, -32803, "request capacity is busy; retry the current request")
					continue
				}
				ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
				ctx, work := newWork(ctx, "request", m.Method, m.ID, event.received)
				requests[key] = pendingQuery{ctx: ctx, stop: stop, work: work}
				input, localInput, current := latest, documents, epoch
				selected := override
				var queryRoots []string
				var copied map[string]buffer
				queryDisk := make(map[string]uint64, len(diskGenerations))
				{
					queryRoots = append([]string{}, roots...)
					copied = map[string]buffer{}
					for uri, b := range buffers {
						copied[uri] = b
					}
					for root, generation := range diskGenerations {
						queryDisk[root] = generation
					}
				}
				editable := canEdit
				canCandidates := canExplainAction
				go func() {
					var res queryResult
					sendResult := false
					// Deliver the reply only after the slot reservation has been
					// released so a sequential follow-up request cannot observe
					// its own completed predecessor as busy.
					defer func() {
						if sendResult {
							select {
							case queries <- res:
							case <-done:
							}
						}
					}()
					work.Start()
					terminal := "finished"
					defer func() {
						<-slots
						work.Release(terminal)
					}()
					var proof *readProof
					var candidateProof *readProof
					var candidateOpen *referenceCandidateOpen
					var symbolProof *symbolReadProof
					var editProof *uint64
					var trace bytes.Buffer
					var answer any
					var code int
					var why string
					if m.Method == compatibilityMethod {
						var err error
						var compatibilityTrace io.Writer
						if traceEnabled {
							compatibilityTrace = &trace
						}
						answer, input, err = explainCompatibility(ctx, compatibility, m, localInput, copied, queryRoots, selected, compatibilityTrace)
						if err != nil {
							code, why, input.refusal = -32803, err.Error(), analysis.ExplainRefusal(err)
						} else {
							proof = newReadProof(m, input, copied, queryRoots, selected, queryDisk)
							if proof != nil {
								proof.localize(queryURI(m))
							}
						}
					} else if m.Method == referenceCandidateMethod {
						answer, candidateOpen, candidateProof, input.refusal = workspaceState.resolveReferenceCandidate(ctx, m, copied, queryRoots, selected, queryDisk)
						if input.refusal != nil {
							code, why = -32801, input.refusal.Message
						}
					} else if m.Method == analysisStatusMethod {
						input = workspaceState.query(ctx, m, input, localInput, copied, queryRoots, selected, current)
						status := workspaceState.explainAnalysis(ctx, m, &input, copied, queryRoots, editable)
						read, err := workspaceState.referenceCandidates(ctx, m, copied, queryRoots, selected, queryDisk)
						if err != nil {
							code, why, input.refusal = -32801, err.Error(), analysis.Refuse("STALE_INPUT", "Candidate inputs changed; retry the current selection.")
						}
						status.ReferenceCandidates, candidateProof = read.report, read.proof
						answer = status
						proof = newReadProof(m, input, copied, queryRoots, selected, queryDisk)
					} else if m.Method == "workspace/symbol" {
						var params struct {
							Query string `json:"query"`
						}
						if err := json.Unmarshal(m.Params, &params); err != nil {
							code, why = -32602, "invalid workspace symbol parameters"
						} else {
							var complete bool
							var err error
							answer, symbolProof, complete, err = workspaceState.workspaceSymbols(ctx, params.Query)
							if err != nil {
								code, why = -32803, err.Error()
								if errors.Is(err, index.ErrQueryChanged) {
									code = -32801
								}
							}
							if traceEnabled {
								fmt.Fprintf(&trace, "argocd-workspace-symbols complete=%t\n", complete)
							}
						}
					} else if m.Method == "textDocument/prepareRename" || m.Method == "textDocument/rename" {
						input = workspaceState.query(ctx, m, input, localInput, copied, queryRoots, selected, current)
						var localRename bool
						answer, code, why, localRename = workspaceState.renameRequest(ctx, m, &input, copied, editable)
						if code == 0 {
							proof = newReadProof(m, input, copied, queryRoots, selected, queryDisk)
							if proof != nil && localRename {
								proof.localize(queryURI(m))
							}
						}
					} else if m.Method == "textDocument/codeAction" && candidateActionsOnly(m) {
						answer = []any{}
					} else if m.Method == "textDocument/codeAction" || m.Method == "codeAction/resolve" {
						input = workspaceState.query(ctx, m, input, localInput, copied, queryRoots, selected, current)
						if traceEnabled {
							for i := range input.scopes {
								input.scopes[i].options.Trace = &trace
							}
						}
						answer, code, why = fixRequest(ctx, m, input, copied, current, editable, queryRoots, selected, workspaceState.renderEvents(queryRoots))
						if code == 0 {
							proof = newReadProof(m, input, copied, queryRoots, selected, queryDisk)
							if proof != nil && localFixAnswer(m, answer) {
								proof.localize(queryURI(m))
							}
							if path, _ := workspace.PathFromURI(queryURI(m)); proof == nil && filepath.Base(path) == ".argocd-ls.yaml" {
								generation := input.editGeneration
								editProof = &generation
							}
						}
						if len(extraActions) > 0 {
							if actions, ok := answer.([]any); code == 0 && ok {
								answer = append(actions, extraActions...)
							} else if code == -32801 {
								answer, code, why = extraActions, 0, ""
							}
						}
						if code == -32801 {
							input.refusal = analysis.Refuse("STALE_INPUT", why)
						}
					} else {
						fresh := workspaceState.query(ctx, m, input, localInput, copied, queryRoots, selected, current)
						var localAnswer bool
						answer, code, why, localAnswer = readRequest(ctx, m, fresh, current, queryRoots)
						if code == 0 {
							// The proof must describe the very scopes used by this
							// answer, including configuration changes refreshed above.
							proof = newReadProof(m, fresh, copied, queryRoots, selected, queryDisk)
							if _, opened := copied[queryURI(m)]; proof != nil && localAnswer && opened {
								// Schema completion uses only this buffer and its target.
								// Optional Project discovery cannot invalidate that answer.
								proof.localize(queryURI(m))
							}
						}
						if traceEnabled {
							traceReadRequest(&trace, m, fresh, proof)
						}
					}
					if m.Method == "textDocument/codeAction" && canCandidates && candidateActionAllowed(m) && code == 0 {
						read, err := workspaceState.referenceCandidates(ctx, m, copied, queryRoots, selected, queryDisk)
						if err != nil {
							code, why, input.refusal = -32801, err.Error(), analysis.Refuse("STALE_INPUT", "Candidate inputs changed; request actions again.")
						} else if actions, ok := answer.([]any); ok {
							answer, candidateProof = append(actions, read.actions()...), read.proof
						}
					}
					if ctx.Err() != nil {
						code, why = -32800, "request cancelled"
					}
					if code != 0 {
						terminal = "refused"
					}
					if ctx.Err() != nil {
						terminal = "cancelled"
					}
					work.Finish()
					res = queryResult{refusal: input.refusal, showExplanation: showExplanation, candidateProof: candidateProof, candidateOpen: candidateOpen, proof: proof, symbolProof: symbolProof, editGeneration: editProof, trace: trace.String(), ctx: ctx, id: m.ID, epoch: current, answer: answer, code: code, why: why}
					sendResult = true
				}()
			case "$/cancelRequest":
				var p struct {
					ID json.RawMessage `json:"id"`
				}
				if json.Unmarshal(m.Params, &p) == nil {
					key := string(p.ID)
					if request, ok := requests[key]; ok {
						request.work.Cancel()
						request.stop()
						delete(requests, key)
						reject(p.ID, -32800, "request cancelled")
						request.work.Reply("cancelled")
					}
				}
			case "$/setTrace":
			default:
				reject(m.ID, -32601, "method is not implemented")
			}
		}
	}
}

// A failed scan must withdraw cross-file claims without withdrawing independently
// checked current text. The merged view is for publication only, never edits.
func recoverDocumentPublications(result, documents completed, roots []string, buffers map[string]buffer) []publication {
	if documents.err != nil {
		return result.publications
	}
	checked := map[string]source.Revision{}
	for _, scope := range documents.scopes {
		for _, file := range scope.files {
			checked[string(file.Snapshot.URI())] = file.Snapshot.Revision()
		}
	}
	publications := append([]publication(nil), result.publications...)
	for i, failed := range publications {
		unavailable := false
		for _, diagnostic := range failed.diagnostics {
			unavailable = unavailable || diagnostic.Code == "ANALYSIS_INCOMPLETE" || diagnostic.Code == "INPUT_BUDGET_EXCEEDED"
		}
		if !unavailable {
			continue
		}
		for _, local := range documents.publications {
			if local.uri != failed.uri {
				continue
			}
			current, open := buffers[local.uri]
			if !open || current.unavailable != "" || checked[local.uri] != current.snapshot.Revision() {
				continue
			}
			path, err := workspace.PathFromURI(local.uri)
			if err != nil || workspace.Owner(roots, path) == "" {
				continue
			}
			merged := append([]analysis.Diagnostic(nil), local.diagnostics...)
			for _, diagnostic := range failed.diagnostics {
				duplicate := false
				for _, existing := range merged {
					duplicate = duplicate || reflect.DeepEqual(existing, diagnostic)
				}
				if !duplicate {
					merged = append(merged, diagnostic)
				}
			}
			publications[i].diagnostics = merged
		}
	}
	return publications
}

func analyzeRoots(ctx context.Context, epoch uint64, roots []string, buffers map[string]buffer, override string, schemas ...*analysis.SchemaCache) completed {
	var cache *analysis.SchemaCache
	if len(schemas) > 0 {
		cache = schemas[0]
	}
	return analyze(ctx, epoch, roots, buffers, override, completed{}, false, "", cache)
}

func analyzeDocuments(ctx context.Context, epoch uint64, roots []string, buffers map[string]buffer, override string, previous completed, documentURI string) completed {
	return analyzeDocumentsWithCache(ctx, epoch, roots, buffers, override, previous, documentURI, nil)
}

func analyzeDocumentsWithCache(ctx context.Context, epoch uint64, roots []string, buffers map[string]buffer, override string, previous completed, documentURI string, schemas *analysis.SchemaCache) completed {
	return analyze(ctx, epoch, roots, buffers, override, previous, true, documentURI, schemas)
}

func analyze(ctx context.Context, epoch uint64, roots []string, buffers map[string]buffer, override string, previous completed, documentOnly bool, documentURI string, schemas *analysis.SchemaCache) (result completed) {
	started := time.Now()
	defer func() { result.stats.ElapsedMilliseconds = time.Since(started).Milliseconds() }()
	result = completed{epoch: epoch, failures: map[string]error{}, documentOnly: documentOnly}
	result.stats.FullScan = !documentOnly
	result.stats.Scope = "diagnostic-pass"
	if documentOnly {
		result.stats.Scope = "document-pass"
	}
	if ctx.Err() != nil {
		result.err = ctx.Err()
		return result
	}
	oldPublications := map[string]publication{}
	if previous.err == nil {
		for _, p := range previous.publications {
			oldPublications[p.uri] = p
		}
	}
	seen := map[string]bool{}
	analyzer := retainedAnalyzer(previous, nil, schemas)
	var cachedDocument source.URI
	remaining := workspace.MaxRetainedText
	openFiles := map[string]source.Snapshot{}
	var selectedFile string
	resolver := workspace.NewPathResolver()
	if documentURI != "" {
		selectedFile, _ = resolver.PathFromURI(documentURI)
	}
	resolvedPaths := make(map[string]string, len(buffers))
	var selectedRoots map[string]bool
	if documentOnly {
		selectedRoots = map[string]bool{}
	}
	for uri, b := range buffers {
		// A selected-file query still reserves every accepted open byte before
		// narrowing acquisition to its source and authoritative configuration.
		remaining -= len(b.snapshot.Text())
		if remaining < 0 {
			result.err = &workspace.Error{Code: "INPUT_BUDGET_EXCEEDED", Message: "open buffer text exceeds 128 MiB"}
			result.failureURI = uri
			return result
		}
		file, pathErr := resolver.PathFromURI(uri)
		if pathErr == nil {
			resolvedPaths[uri] = file
			if documentOnly && (documentURI == "" || file == selectedFile) {
				if root := workspace.Owner(roots, file); root != "" {
					selectedRoots[root] = true
				}
			}
		}
	}
	if documentOnly {
		activeRoots := make([]string, 0, len(selectedRoots))
		for _, root := range roots {
			if selectedRoots[root] {
				activeRoots = append(activeRoots, root)
			}
		}
		roots = activeRoots
	} else {
		roots = append([]string(nil), roots...)
	}
	selectedConfig := ""
	if documentURI != "" {
		selectedConfig = filepath.Join(workspace.Owner(roots, selectedFile), ".argocd-ls.yaml")
	}
	for uri, b := range buffers {
		file, ok := resolvedPaths[uri]
		if documentURI != "" && file != selectedFile && file != selectedConfig {
			continue
		}
		if b.unavailable != "" {
			root := workspace.Owner(roots, file)
			result.failures[root] = &workspace.Error{Code: "INPUT_BUDGET_EXCEEDED", Message: b.unavailable}
			v := b.version
			result.publications = append(result.publications, publication{"", uri, &v, []analysis.Diagnostic{{URI: uri, Code: "INPUT_BUDGET_EXCEEDED", Source: "argocd-ls", Severity: 1, Message: b.unavailable}}})
			continue
		}
		if ok {
			openFiles[file] = b.snapshot
		}
	}
	sort.Slice(roots, func(i, j int) bool {
		if len(roots[i]) != len(roots[j]) {
			return len(roots[i]) > len(roots[j])
		}
		return roots[i] < roots[j]
	})
rootLoop:
	for _, root := range roots {
		if result.failures[root] != nil {
			continue
		}
		checkpoint := rootCheckpoint{len(result.inputs), len(result.scopes), len(result.publications)}
		result.stats.Root, result.stats.Phase = root, "acquisition"
		configURI := workspace.FileURI(filepath.Join(root, ".argocd-ls.yaml"))
		var config *string
		configPath, _ := workspace.PathFromURI(configURI)
		if snapshot, ok := openFiles[configPath]; ok {
			// Filesystem identity selects authority; replies retain the client's URI.
			configURI = string(snapshot.URI())
			t := snapshot.Text()
			config = &t
		}

		var input workspace.Input
		var e error
		beforeRemaining := remaining
		if documentOnly {
			input, e = workspace.LoadOpenBuffers(ctx, root, override, config, openFiles, roots, &remaining)
		} else {
			result.stats.AcquisitionRoots = append(result.stats.AcquisitionRoots, root)
			input, e = workspace.LoadBuffers(ctx, root, override, config, openFiles, roots, &remaining)
		}
		result.stats.DiskReads += input.AcquisitionReads
		input.AcquisitionReads = 0
		if e != nil {
			remaining = beforeRemaining
			if ctx.Err() != nil {
				result.err = ctx.Err()
				result.failureURI = configURI
				return result
			}
			result.failRoot(checkpoint, root, configURI, buffers, e)
			continue
		}
		result.stats.RepositoryDecodes += input.RepositoryDecodes
		input.RepositoryDecodes = 0
		result.inputs = append(result.inputs, input)
		for _, snapshot := range input.Skipped {
			uri := string(snapshot.URI())
			if b, ok := buffers[uri]; ok && analysis.HelmSourceOwned(ctx, snapshot) {
				v := b.version
				result.publications = append(result.publications, publication{"", uri, &v, []analysis.Diagnostic{{URI: uri, Code: "HELM_UNRENDERED", Source: "argocd-ls", Severity: 3, Message: "Helm template is not rendered; static Argo CD checks are incomplete. Run the explicit render-check task and inspect its generated YAML diagnostics."}}})
			}
		}

		scopeFiles := map[string][]workspace.File{}
		for _, target := range input.Targets {
			scopeFiles[target.Scope] = nil
		}
		for _, f := range input.Files {
			uri := string(f.Snapshot.URI())
			if !seen[uri] {
				seen[uri] = true
				scopeFiles[f.Target.Scope] = append(scopeFiles[f.Target.Scope], f)
			}
		}
		reusableRoot := false
		if previous.err == nil {
			for _, oldInput := range previous.inputs {
				if oldInput.Root == input.Root && oldInput.Complete == input.Complete && reflect.DeepEqual(oldInput.Config, input.Config) && reflect.DeepEqual(oldInput.LocalPaths, input.LocalPaths) {
					reusableRoot = true
					break
				}
			}
		}
		var priorScopes map[string]*scopeResult
		if reusableRoot {
			priorScopes = make(map[string]*scopeResult, len(previous.scopes))
			for i := range previous.scopes {
				old := &previous.scopes[i]
				if old.root == root {
					priorScopes[old.scope] = old
				}
			}
		}
		scopeNames := make([]string, 0, len(scopeFiles))
		for scope, files := range scopeFiles {
			if documentOnly && len(files) == 0 {
				continue
			}
			scopeNames = append(scopeNames, scope)
		}
		sort.Strings(scopeNames)
		for _, scope := range scopeNames {
			result.stats.Phase = "schema"
			currentFiles := scopeFiles[scope]
			sort.Slice(currentFiles, func(i, j int) bool { return currentFiles[i].Snapshot.URI() < currentFiles[j].Snapshot.URI() })
			if ctx.Err() != nil {
				result.err = ctx.Err()
				result.failureURI = configURI
				return result
			}
			docs := []analysis.Document{}
			checks := map[source.URI]analysis.Result{}
			var priorScope *scopeResult
			if priorScopes != nil {
				priorScope = priorScopes[scope]
			}
			var priorFiles map[source.URI]workspace.File
			if priorScope != nil {
				priorFiles = make(map[source.URI]workspace.File, len(priorScope.files))
				for _, f := range priorScope.files {
					priorFiles[f.Snapshot.URI()] = f
				}
			}
			incomplete := false
			firstPublication := len(result.publications)
			for _, f := range currentFiles {
				uri := string(f.Snapshot.URI())
				if ctx.Err() != nil {
					result.err = ctx.Err()
					result.failureURI = uri
					return result
				}
				// Match the persistent index's per-file expansion boundary while
				// preserving aggregate admission for all documents in that file.
				if documentOnly {
					analyzer.BeginFile()
				}
				var checked analysis.Result
				var e error
				reusedFile := false
				if priorScope != nil {
					if oldFile, ok := priorFiles[f.Snapshot.URI()]; ok && sameFile(oldFile, f) {
						if old, ok := priorScope.checked[f.Snapshot.URI()]; ok && analyzer.ReuseProjections(old.Documents) {
							checked = old
							worktrace.Add(ctx, "factsRestored", int64(len(old.Documents)))
							worktrace.Add(ctx, "resultCacheHits", 1)
							reusedFile = true
						} else if documentOnly && documentURI == "" && previous.documentOnly {
							if publication, ok := oldPublications[uri]; ok {
								// Diagnostics require the same file/revision/target
								// and root configuration, not a retained value graph.
								checked = analysis.Result{Diagnostics: publication.diagnostics, Incomplete: true}
								reusedFile = true
							}
						}
					}
				}

				if !reusedFile {
					checked, e = analyzer.Analyze(ctx, f.Snapshot, f.Target.Version)
					result.stats.ParsedFiles++
				}
				if e != nil {
					if ctx.Err() != nil {
						result.err = ctx.Err()
						result.failureURI = uri
						return result
					}
					// A parser/input failure invalidates this root's authority,
					// not the other roots. Discard all partial facts and charges
					// from this root before continuing with independent inputs.
					result.failRoot(checkpoint, root, uri, buffers, e)
					remaining = beforeRemaining
					for _, f := range input.Files {
						delete(seen, string(f.Snapshot.URI()))
					}
					analyzer = retainedAnalyzer(previous, result.scopes, schemas)
					continue rootLoop
				}
				diagnostics := checked.Diagnostics
				if documentOnly {
					var limited bool
					diagnostics, limited = boundedDiagnostics(checked.Diagnostics)
					incomplete = incomplete || limited
					// Keep at most one file's full values in the existing latest
					// result; all other files retain only their checked publication.
					if cachedDocument == "" && len(checked.Documents) > 0 {
						cachedDocument = f.Snapshot.URI()
					}
					if cachedDocument != f.Snapshot.URI() {
						checked.Documents = nil
					} else {
						checks[f.Snapshot.URI()] = checked
					}
				} else {
					checks[f.Snapshot.URI()] = checked
				}
				incomplete = incomplete || checked.Incomplete
				docs = append(docs, checked.Documents...)
				var version *int
				if b, ok := buffers[uri]; ok {
					v := b.version
					version = &v
				}
				result.publications = append(result.publications, publication{"", uri, version, diagnostics})
			}
			options := analysis.DomainOptions{LocalPaths: input.LocalPaths, ControlPlaneNamespace: input.Config.ControlPlaneNamespace, ReferencePolicy: input.Config.ReferencePolicy, Complete: input.Complete && !incomplete && !strings.HasPrefix(scope, "isolated:")}
			result.scopes = append(result.scopes, scopeResult{checked: checks, root: input.Root, scope: scope, files: currentFiles, documents: docs, options: options})
			if documentOnly {
				continue // No reference or repository claims from a partial index.
			}
			result.stats.Phase = "domain"
			domainOptions := options
			domainOptions.Context = ctx
			result.stats.DomainDocuments += len(docs)
			for _, d := range analysis.Domain(docs, domainOptions) {
				for i := firstPublication; i < len(result.publications); i++ {
					if result.publications[i].uri == d.URI {
						result.publications[i].diagnostics = append(result.publications[i].diagnostics, d)
						break
					}
				}
			}
			if ctx.Err() != nil {
				result.err = ctx.Err()
				result.failureURI = configURI
				return result
			}
		}
	}
	publishedURIs := make(map[string]bool, len(result.publications))
	for _, p := range result.publications {
		publishedURIs[p.uri] = true
	}
	// Open skipped documents still receive an explicit empty replacement.
	for uri, b := range buffers {
		if publishedURIs[uri] {
			continue
		}
		path, ok := resolvedPaths[uri]
		if !ok {
			continue
		}
		if documentURI != "" && path != selectedFile && path != selectedConfig {
			continue
		}
		if workspace.Owner(roots, path) == "" {
			continue
		}
		version := b.version
		result.publications = append(result.publications, publication{"", uri, &version, []analysis.Diagnostic{}})
	}

	if err := ctx.Err(); err != nil {
		result.err = err
		return result
	}
	return result
}

type rootCheckpoint struct{ inputs, scopes, publications int }

// failRoot drops the failed root's partially accumulated result, so it cannot
// supply stale diagnostics, reference authority, or edit candidates.
func (result *completed) failRoot(checkpoint rootCheckpoint, root, uri string, buffers map[string]buffer, err error) {
	clear(result.inputs[checkpoint.inputs:])
	clear(result.scopes[checkpoint.scopes:])
	clear(result.publications[checkpoint.publications:])
	result.inputs = result.inputs[:checkpoint.inputs]
	result.scopes = result.scopes[:checkpoint.scopes]
	result.publications = result.publications[:checkpoint.publications]
	result.failures[root] = err
	code := "ANALYSIS_INCOMPLETE"
	if failure, ok := err.(*workspace.Error); ok {
		code = failure.Code
	}
	var version *int
	if b, ok := buffers[uri]; ok {
		v := b.version
		version = &v
	}
	result.publications = append(result.publications, publication{"", uri, version, []analysis.Diagnostic{{URI: uri, Code: code, Source: "argocd-ls", Severity: 1, Message: err.Error()}}})
}

// Rebuild budget accounting only after a root is rolled back. Schema preparation
// remains reusable, while projections belonging to discarded roots are released.
func retainedAnalyzer(previous completed, retained []scopeResult, schemas *analysis.SchemaCache) *analysis.Analyzer {
	analyzer := new(analysis.Analyzer)
	analyzer.SetSchemaCache(schemas)
	if previous.err == nil {
		for _, scope := range previous.scopes {
			analyzer.ReuseSchemas(scope.documents)
		}
	}
	for _, scope := range retained {
		analyzer.ReuseSchemas(scope.documents)
		analyzer.ReuseProjections(scope.documents)
	}
	return analyzer
}

func sameFile(before, after workspace.File) bool {
	return before.Snapshot.URI() == after.Snapshot.URI() && before.Path == after.Path && before.Target == after.Target && before.Output == after.Output && before.Snapshot.Revision() == after.Snapshot.Revision() && before.Snapshot.Text() == after.Snapshot.Text()
}
func readMessage(reader *bufio.Reader) (message, error) {
	var m message
	length := -1
	headers := 0
	for {
		line, e := reader.ReadSlice('\n')
		if e != nil {
			return m, e
		}
		headers += len(line)
		if headers > 8192 {
			return m, fmt.Errorf("LSP headers too large")
		}
		text := strings.TrimSpace(string(line))
		if text == "" {
			break
		}
		parts := strings.SplitN(text, ":", 2)
		if len(parts) != 2 {
			return m, fmt.Errorf("invalid LSP header")
		}
		if strings.EqualFold(parts[0], "Content-Length") {
			if length >= 0 {
				return m, fmt.Errorf("duplicate Content-Length")
			}
			length, e = strconv.Atoi(strings.TrimSpace(parts[1]))
			if e != nil {
				return m, e
			}
		}
	}
	if length < 0 || length > 10*1024*1024 {
		return m, fmt.Errorf("invalid LSP message length")
	}
	body := make([]byte, length)
	if _, e := io.ReadFull(reader, body); e != nil {
		return m, e
	}
	if e := json.Unmarshal(body, &m); e != nil {
		return m, e
	}
	return m, nil
}

type fixData struct {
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

func replacementEdit(snapshot source.Snapshot, span source.Span, text string) analysis.TextEdit {
	a, _ := snapshot.Position(span.Start)
	b, _ := snapshot.Position(span.End)
	return analysis.TextEdit{Range: analysis.Range{Start: analysis.Position{Line: a.Line, Character: a.UTF16Column}, End: analysis.Position{Line: b.Line, Character: b.UTF16Column}}, NewText: text}
}

func fixRequest(ctx context.Context, m message, latest completed, buffers map[string]buffer, epoch uint64, canEdit bool, roots []string, override string, events map[string]uint64) (any, int, string) {
	if m.Method == "codeAction/resolve" {
		var action struct {
			Command struct {
				Command   string           `json:"command"`
				Arguments []renderArgument `json:"arguments"`
			} `json:"command"`
		}
		if json.Unmarshal(m.Params, &action) == nil && action.Command.Command == renderCommand {
			if len(action.Command.Arguments) != 1 {
				return nil, -32602, "invalid render action"
			}
			arg := action.Command.Arguments[0]
			request, err := renderCurrent(ctx, arg, buffers, roots, override, events, false)
			if err != nil {
				return nil, -32801, err.Error()
			}
			return renderAction(request, arg), 0, ""
		}
	}
	if result, status, message, handled := pinRequest(ctx, m, latest, buffers, epoch, canEdit, roots, override); handled {
		return result, status, message
	}
	switch m.Method {
	case "textDocument/codeAction":
		if !canEdit {
			return []any{}, 0, ""
		}
		if latest.epoch != epoch || latest.err != nil {
			return nil, -32801, "analysis changed"
		}
		var p struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Range analysis.Range `json:"range"`
		}
		if json.Unmarshal(m.Params, &p) != nil {
			return nil, -32602, "invalid codeAction params"
		}
		b, ok := buffers[p.TextDocument.URI]
		if !ok {
			return []any{}, 0, ""
		}
		actions := []any{}
		actions = append(actions, renderActions(ctx, p.TextDocument.URI, buffers, roots, override, events)...)
		for _, scope := range latest.scopes {
			for _, doc := range scope.documents {
				if string(doc.Snapshot.URI()) != p.TextDocument.URI {
					continue
				}
				rangeStart, e1 := doc.Snapshot.Offset(source.Position{Line: p.Range.Start.Line, UTF16Column: p.Range.Start.Character})
				rangeEnd, e2 := doc.Snapshot.Offset(source.Position{Line: p.Range.End.Line, UTF16Column: p.Range.End.Character})
				if e1 != nil || e2 != nil {
					continue
				}
				for _, fix := range analysis.FixCandidatesInRange(ctx, doc, scope.documents, scope.options, source.Span{Start: rangeStart, End: rangeEnd}) {
					replacement := fix.Plan.Replacements[0]
					if replacement.Span.Start > rangeEnd || replacement.Span.End < rangeStart {
						continue
					}
					data := fixData{URI: p.TextDocument.URI, Revision: uint64(b.snapshot.Revision()), Target: doc.Target, InputTarget: inputTarget(latest, p.TextDocument.URI), FixCode: fix.Code, Start: replacement.Span.Start, End: replacement.Span.End, NewText: replacement.NewText}
					actions = append(actions, map[string]any{"title": fix.Title, "kind": "quickfix", "data": data})
				}
			}
		}
		return actions, 0, ""
	case "codeAction/resolve":
		var action map[string]any
		var envelope struct {
			Data fixData `json:"data"`
		}
		if json.Unmarshal(m.Params, &action) != nil || json.Unmarshal(m.Params, &envelope) != nil {
			return nil, -32602, "invalid action"
		}
		data := envelope.Data
		b, ok := buffers[data.URI]
		if !canEdit || !ok || data.InputTarget != inputTarget(latest, data.URI) || latest.epoch != epoch || latest.err != nil || data.Revision != uint64(b.snapshot.Revision()) {
			return nil, -32801, "code action is stale"
		}
		matched := false
		for _, scope := range latest.scopes {
			for _, doc := range scope.documents {
				if string(doc.Snapshot.URI()) != data.URI || doc.Target != data.Target {
					continue
				}
				for _, fix := range analysis.ResolveFix(ctx, doc, scope.documents, scope.options, source.Span{Start: data.Start, End: data.End}, data.FixCode, data.NewText) {
					r := fix.Plan.Replacements[0]
					if fix.Code == data.FixCode && r.Span.Start == data.Start && r.Span.End == data.End && r.NewText == data.NewText {
						action["edit"] = map[string]any{"documentChanges": []any{map[string]any{"textDocument": map[string]any{"uri": data.URI, "version": b.version}, "edits": []analysis.TextEdit{replacementEdit(doc.Snapshot, r.Span, r.NewText)}}}}
						matched = true
					}
				}
			}
		}
		if !matched {
			return nil, -32801, "action is no longer safe"
		}
		return action, 0, ""
	}
	return nil, 0, ""
}

func readRequest(ctx context.Context, m message, latest completed, epoch uint64, roots []string) (answer any, code int, why string, localAnswer bool) {
	if latest.epoch != epoch || latest.err != nil {
		return nil, -32801, "analysis input changed; retry after current diagnostics", false
	}
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Position analysis.Position `json:"position"`
		Context  struct {
			IncludeDeclaration bool `json:"includeDeclaration"`
		} `json:"context"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return nil, -32602, "invalid query params", false
	}
	file, err := workspace.PathFromURI(p.TextDocument.URI)
	if err == nil {
		if failure := latest.failures[workspace.Owner(roots, file)]; failure != nil {
			return nil, -32801, "analysis input unavailable: " + failure.Error(), false
		}
	}
	answer = []any{}
	if m.Method == "textDocument/hover" {
		answer = nil
	}
	for _, scope := range latest.scopes {
		found := false
		for _, doc := range scope.documents {
			if string(doc.Snapshot.URI()) == p.TextDocument.URI {
				found = true
				break
			}
		}
		if m.Method == "textDocument/completion" {
			for _, f := range scope.files {
				if string(f.Snapshot.URI()) == p.TextDocument.URI {
					found = true
				}
			}
		}
		if m.Method == "textDocument/definition" && latest.incremental == nil {
			for _, f := range scope.files {
				if string(f.Snapshot.URI()) == p.TextDocument.URI {
					if recovered := analysis.RecoverProjectUse(ctx, f.Snapshot, f.Target.Version, p.Position); recovered != nil {
						scope.documents = append(append([]analysis.Document(nil), scope.documents...), *recovered)
						found = true
					}
				}
			}
		}
		if !found {
			continue
		}
		switch m.Method {
		case "textDocument/definition":
			answer = analysis.Definition(scope.documents, scope.options, p.TextDocument.URI, p.Position)
		case "textDocument/references":
			if !scope.options.Complete {
				return nil, -32801, "workspace discovery is incomplete; target uniqueness is unproved", false
			}
			answer = analysis.References(scope.documents, scope.options, p.TextDocument.URI, p.Position, p.Context.IncludeDeclaration)
		case "textDocument/documentSymbol":
			answer = analysis.Symbols(scope.documents, p.TextDocument.URI)
		case "textDocument/hover":
			for _, doc := range scope.documents {
				if string(doc.Snapshot.URI()) == p.TextDocument.URI {
					if hover := analysis.SchemaHover(ctx, doc, p.Position); hover != nil {
						answer = hover
						break
					}
				}
			}
		case "textDocument/completion":
			for _, f := range scope.files {
				if latest.documentOnly {
					break // Field completion needs no complete reference index.
				}
				if string(f.Snapshot.URI()) == p.TextDocument.URI {
					if items := analysis.ReferenceCandidates(ctx, f.Snapshot, f.Target.Version, scope.documents, scope.options, p.Position); len(items) > 0 {
						answer = items
						break
					}
				}
			}
			if items, ok := answer.([]analysis.Completion); ok && len(items) > 0 {
				break
			}
			for _, f := range scope.files {
				if string(f.Snapshot.URI()) == p.TextDocument.URI {
					var schemas *analysis.SchemaCache
					if latest.incremental != nil {
						schemas = latest.incremental.schemas
					}
					if items := analysis.FieldCompletions(ctx, f.Snapshot, f.Target.Version, scope.documents, p.Position, schemas); len(items) > 0 {
						answer, localAnswer = items, true
					} else if latest.documentOnly {
						// An empty field result can be a reference-value request.
						// Do not claim that a partial index has no candidates.
						return nil, -32801, "workspace reference candidates are not ready; retry after workspace analysis", false
					}
					break
				}
			}
		}
		break
	}
	if m.Method == "textDocument/completion" && !localAnswer && latest.candidatesTruncated {
		answer = map[string]any{"isIncomplete": true, "items": answer}
	}
	return
}

// A proof spans only the immutable inputs actually used for an answer. Local
// edits need the selected buffer and configuration; candidate edits and reads
// additionally retain the relevant cross-file identities and positions.
type readProof struct {
	engine                 *workspaceIndex
	catalog                *workspace.Catalog
	scope                  index.Scope
	scopeName              string
	complete               bool
	hashes                 map[source.URI][32]byte
	candidates             map[index.Key][]index.Definition
	uses                   map[index.Key][]index.Use
	allProjects, localOnly bool
	projectGeneration      uint64
	allScope               bool
	scopeGeneration        uint64
	root, override         string
	diskGeneration         uint64
	files, knownFiles      map[string]bool
	buffers                map[string]buffer
}

func traceReadRequest(out io.Writer, m message, input completed, proof *readProof) {
	if proof == nil {
		return
	}
	// Counts and identities explain which immutable dependency set was used
	// without logging document contents or unbounded lists of files.
	payload, _ := json.Marshal(map[string]any{"method": m.Method, "epoch": input.epoch, "root": proof.root, "dependencyFiles": len(proof.files), "knownFiles": len(proof.knownFiles), "diskGeneration": proof.diskGeneration})
	fmt.Fprintln(out, "argocd-read-proof", string(payload))
}

func newReadProof(m message, input completed, buffers map[string]buffer, roots []string, override string, disk map[string]uint64) *readProof {
	uri := queryURI(m)
	path, err := workspace.PathFromURI(uri)
	if err != nil {
		return nil
	}
	root := workspace.Owner(roots, path)
	if root == "" {
		return nil
	}
	proof := &readProof{root: root, override: override, diskGeneration: disk[root], files: map[string]bool{}, knownFiles: map[string]bool{}, buffers: buffers}
	if input.queryProof != nil {
		proof.engine, proof.catalog, proof.scope, proof.scopeName, proof.complete = input.queryProof.engine, input.queryProof.catalog, input.queryProof.scope, input.queryProof.scopeName, input.queryProof.complete
		proof.hashes, proof.candidates = input.queryProof.hashes, input.queryProof.candidates
		proof.uses, proof.allProjects, proof.projectGeneration = input.queryProof.uses, input.queryProof.allProjects, input.queryProof.projectGeneration
		proof.allScope, proof.scopeGeneration = input.queryProof.allScope, input.queryProof.scopeGeneration
		proof.localOnly = input.queryProof.localOnly
	}
	found := false
	for _, scope := range input.scopes {
		if scope.root != root {
			continue
		}
		selected := false
		for _, f := range scope.files {
			uri := string(f.Snapshot.URI())
			proof.knownFiles[uri] = true
			if uri == queryURI(m) {
				selected = true
			}
		}
		if selected {
			found = true
			for _, f := range scope.files {
				proof.files[string(f.Snapshot.URI())] = true
			}
		}
	}
	if !found {
		return nil
	}
	return proof
}
func (proof *readProof) valid(current map[string]buffer, roots []string, override string, disk map[string]uint64) bool {
	if proof.engine != nil && !proof.engine.proofValid(proof) {
		return false
	}
	if proof.override != override || (proof.engine == nil && proof.diskGeneration != disk[proof.root]) {
		return false
	}
	relevant := func(uri string) bool {
		p, err := workspace.PathFromURI(uri)
		return err == nil && workspace.Owner(roots, p) == proof.root && (proof.files[uri] || filepath.Base(p) == ".argocd-ls.yaml")
	}
	same := func(a, b buffer) bool {
		return a.revision == b.revision && a.version == b.version && a.unavailable == b.unavailable && a.snapshot.Text() == b.snapshot.Text()
	}
	for uri := range proof.files {
		p, err := workspace.PathFromURI(uri)
		if err != nil || workspace.Owner(roots, p) != proof.root {
			return false
		}
	}
	for uri, b := range proof.buffers {
		if relevant(uri) {
			now, ok := current[uri]
			if !ok || !same(b, now) {
				return false
			}
		}
	}
	for uri, b := range current {
		p, err := workspace.PathFromURI(uri)
		if err != nil || workspace.Owner(roots, p) != proof.root {
			continue
		}
		old, wasOpen := proof.buffers[uri]
		if relevant(uri) {
			if !wasOpen || !same(old, b) {
				return false
			}
		} else if !proof.localOnly && !proof.knownFiles[uri] && (!wasOpen || !same(old, b)) {
			if proof.catalog != nil {
				target, included, err := proof.catalog.Select(p, true)
				if err == nil && (!included || target.Scope != proof.scopeName) {
					continue
				}
			}
			return false
		}
	}
	return true
}
