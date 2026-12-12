package lsp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/applog"
	"github.com/lazysnail1024/argocd-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

// Server owns the LSP transport, session state, background analysis lanes,
// and coordinated lifecycle for one stdio session.
type Server struct {
	in           io.Reader
	out          io.Writer
	errOut       io.Writer
	opts         Options
	logger       *slog.Logger
	traceEnabled bool
	traceWriter  *wt.Writer
	workSeq      uint64

	renderer Renderer
	ws       *workspaceIndex
	compat    *analysis.CompatibilityAnalyzer
	pprofSrv  *http.Server
	pprofAddr string

	done       chan struct{}
	closeOnce  sync.Once
	messages   chan incoming
	results    chan completed
	queries    chan queryResult
	rendered   chan renderResponse
	readSlots  chan struct{}
	editSlots  chan struct{}
	requests   map[string]pendingQuery
	renderBusy bool

	buffers      map[string]buffer
	maxRev       source.Revision
	workEvents   workspaceEvents
	diskGen      map[string]uint64
	roots        []string
	published    map[string]publishedDiagnostic
	docPublished map[string]publication

	epoch            uint64
	editGeneration   uint64
	renderGeneration uint64
	initialized    bool
	shutdown       bool
	canEdit        bool
	canWatch       bool
	canShowDoc     bool
	canExplain     bool
	active         bool
	pending        bool
	docAct         bool
	docPd          bool
	cancel         context.CancelFunc
	cancelDocument context.CancelFunc
	latest         completed
	documents      completed
	override       string
	debounce       *time.Timer
	ready          <-chan time.Time
}

func Run(in io.Reader, out, errOut io.Writer, renderers ...Renderer) int {
	var r Renderer
	if len(renderers) > 0 {
		r = renderers[0]
	}
	return RunWithOptions(in, out, errOut, Options{Renderer: r, Trace: os.Getenv("ARGOCD_LS_TRACE") == "1"})
}

func RunWithOptions(in io.Reader, out, errOut io.Writer, opts Options) int {
	srv := NewServer(in, out, errOut, opts)
	defer srv.Close()
	return srv.Run()
}

func NewServer(in io.Reader, out, errOut io.Writer, opts Options) *Server {
	traceEnabled := opts.Trace || os.Getenv("ARGOCD_LS_TRACE") == "1"
	var traceWriter *wt.Writer
	if traceEnabled {
		traceWriter = &wt.Writer{Out: errOut}
		errOut = traceWriter
	}
	logger := opts.Logger
	if logger == nil {
		if lvl, err := applog.LevelFromEnv(); err == nil && lvl != applog.LevelOff {
			logger = applog.New(errOut, lvl)
		} else {
			logger = applog.Discard()
		}
	}
	ws := newWorkspaceIndexWithOptions(opts.SchemaCache, traceEnabled)
	compat := new(analysis.CompatibilityAnalyzer)
	compat.SetSchemaCache(ws.schemas)

	debounce := time.NewTimer(time.Hour)
	debounce.Stop()

	return &Server{
		in:           in,
		out:          out,
		errOut:       errOut,
		opts:         opts,
		logger:       logger,
		traceEnabled: traceEnabled,
		traceWriter:  traceWriter,
		renderer:     opts.Renderer,
		ws:           ws,
		compat:       compat,
		done:         make(chan struct{}),
		messages:     make(chan incoming),
		results:      make(chan completed, 1),
		queries:      make(chan queryResult, 8),
		rendered:     make(chan renderResponse, 1),
		readSlots:    make(chan struct{}, 4),
		editSlots:    make(chan struct{}, 1),
		requests:     map[string]pendingQuery{},
		buffers:      map[string]buffer{},
		workEvents:   workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}},
		diskGen:      map[string]uint64{},
		roots:        []string{},
		published:    map[string]publishedDiagnostic{},
		docPublished: map[string]publication{},
		debounce:     debounce,
	}
}

func (s *Server) PprofAddr() string {
	return s.pprofAddr
}

func (s *Server) Start() error {
	if s.opts.PprofAddr != "" {
		srv, bound, err := startPprofServer(s.opts.PprofAddr, s.logger)
		if err != nil {
			return err
		}
		s.pprofSrv = srv
		s.pprofAddr = bound
	}
	s.logger.Debug("lsp server started")
	go s.readLoop()
	return nil
}

func (s *Server) Shutdown() {
	if s.canWatch && !s.shutdown {
		_ = s.sendRPC("argocd-watch-unregister", "client/unregisterCapability", unregistrationParams{
			Unregisterations: []unregistrationItem{{ID: "argocd-workspace-files", Method: "workspace/didChangeWatchedFiles"}},
		})
	}
	s.shutdown = true
	s.epoch++
	if s.cancel != nil {
		s.cancel()
	}
	if s.cancelDocument != nil {
		s.cancelDocument()
	}
	for key, req := range s.requests {
		req.stop()
		s.reject(json.RawMessage(key), -32800, "server shutting down")
		delete(s.requests, key)
	}
}

func (s *Server) Close() {
	s.closeOnce.Do(func() {
		close(s.done)
		s.debounce.Stop()
		for _, req := range s.requests {
			req.stop()
		}
		if s.cancel != nil {
			s.cancel()
		}
		if s.cancelDocument != nil {
			s.cancelDocument()
		}
		if s.pprofSrv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = s.pprofSrv.Shutdown(ctx)
			cancel()
		}
		s.ws.close()
		s.logger.Debug("lsp server closed")
		if s.traceWriter != nil {
			s.traceWriter.Close()
		}
	})
}

func (s *Server) readLoop() {
	reader := bufio.NewReader(s.in)
	for {
		m, err := readMessage(reader)
		var received time.Time
		if s.traceWriter != nil {
			received = time.Now()
		}
		sendOrDone(s.messages, incoming{received: received, message: m, err: err}, s.done)
		if err != nil {
			return
		}
	}
}

func (s *Server) Run() int {
	if err := s.Start(); err != nil {
		fmt.Fprintln(s.errOut, err)
		return 2
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ready:
			s.ready = nil
			s.startAnalysis()
		case <-ticker.C:
			if s.initialized && !s.shutdown {
				for _, r := range s.roots {
					s.diskGen[r]++
					s.workEvents.reconcile[r] = true
					s.ws.markReconcile(r)
				}
				if len(s.roots) > 0 {
					s.renderGeneration++
				}
				s.launch(false)
			}
		case r := <-s.rendered:
			s.handleRenderResponse(r)
		case q := <-s.queries:
			if exit := s.handleQueryResult(q); exit != 0 {
				return exit
			}
		case res := <-s.results:
			s.handleAnalysisResult(res)
		case event := <-s.messages:
			if event.err != nil {
				if event.err != io.EOF {
					fmt.Fprintln(s.errOut, event.err)
				}
				if !s.shutdown {
					fmt.Fprintln(s.errOut, "LSP ended before shutdown")
					return 2
				}
				return 0
			}
			if event.message.Method == "exit" {
				if s.shutdown {
					return 0
				}
				return 2
			}
			s.handleMessage(event)
		}
	}
}

func (s *Server) newWork(ctx context.Context, origin, method string, id json.RawMessage, received time.Time) (context.Context, *wt.Recorder) {
	ctx = applog.WithLogger(ctx, s.logger)
	if method != "" {
		ctx = applog.WithAttrs(ctx, "method", method)
	}
	if s.traceWriter == nil {
		return ctx, nil
	}
	s.workSeq++
	return wt.New(ctx, s.traceWriter, s.workSeq, origin, method, id, received)
}

func (s *Server) send(value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(s.out, "Content-Length: %d\r\n\r\n%s", len(b), b)
	return err
}

func (s *Server) sendRPC(id any, method string, params any) error {
	return s.send(rpcEnvelope{JSONRPC: "2.0", ID: id, Method: method, Params: params})
}

func (s *Server) showMsg(typ int, text string) {
	_ = s.sendRPC(nil, "window/showMessage", showMessageParams{Type: typ, Message: text})
}

func (s *Server) reply(id json.RawMessage, value any) {
	_ = s.send(rpcResponse{JSONRPC: "2.0", ID: id, Result: value})
}

func (s *Server) reject(id json.RawMessage, code int, why string, ref ...*analysis.Refusal) {
	if len(id) == 0 {
		return
	}
	var r *analysis.Refusal
	if len(ref) > 0 {
		r = ref[0]
	}
	_ = s.send(rpcEnvelope{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcErrorPayload{Code: code, Message: why, Data: r},
	})
}

func (s *Server) publish(params publishDiagnosticsParams) {
	if params.Diagnostics == nil {
		params.Diagnostics = []analysis.Diagnostic{}
	}
	if params.AnalysisScope == "" {
		params.AnalysisScope = "workspace"
	}
	payload, err := json.Marshal(params)
	if err != nil {
		return
	}
	next := publishedDiagnostic{payload: payload}
	if cur, opened := s.buffers[params.URI]; params.AnalysisScope == "workspace" && opened && cur.unavailable == "" {
		if file, cat, _ := s.ws.lookup(params.URI); cat != nil && file != nil && file.err == nil && !file.invalidated && file.revision != 0 && !s.ws.queue.Pending(file.uri) && file.revision == cur.revision {
			next.revision, next.target, next.hasInput = cur.revision, stripTarget(file.target), true
		}
	}
	if bytes.Equal(s.published[params.URI].payload, payload) || s.sendRPC(nil, "textDocument/publishDiagnostics", json.RawMessage(payload)) == nil {
		s.published[params.URI] = next
	}
}

func (s *Server) arm(d time.Duration) {
	s.debounce.Reset(d)
	s.ready = s.debounce.C
}

func (s *Server) launch(inputChanged bool) {
	if inputChanged {
		s.editGeneration++
		s.renderGeneration++
		s.docPd = true
		if s.cancelDocument != nil {
			s.cancelDocument()
		}
	}
	s.epoch++
	s.pending = true
	s.arm(120 * time.Millisecond)
}

func (s *Server) acceptBuffer(uri, text string, minRev source.Revision) (source.Snapshot, error) {
	floor := max(minRev, s.maxRev)
	var snap source.Snapshot
	var err error
	if old, open := s.ws.documents.Snapshot(source.URI(uri)); open {
		snap, err = s.ws.documents.Change(source.URI(uri), old.Revision(), []source.Change{{Range: source.Span{End: len(old.Text())}, Text: text}})
	} else {
		snap, err = s.ws.documents.Open(source.URI(uri), text)
	}
	for err == nil && snap.Revision() <= floor {
		snap, err = s.ws.documents.Change(source.URI(uri), snap.Revision(), nil)
	}
	if err == nil && snap.Revision() > s.maxRev {
		s.maxRev = snap.Revision()
	}
	return snap, err
}

func (s *Server) recordFileEvent(uri string) {
	path, err := workspace.PathFromURI(uri)
	root := workspace.Owner(s.roots, path)
	if err != nil || root == "" {
		return
	}
	s.ws.documents.Invalidate(source.URI(uri))
	s.ws.withdraw(uri)
	if filepath.Base(path) == ".argocd-ls.yaml" {
		s.workEvents.reset[root] = true
	}
	if s.workEvents.files[uri] || len(s.workEvents.files) < indexQueueLimit {
		s.workEvents.files[uri] = true
	} else {
		s.workEvents.reconcile[root] = true
		s.ws.markReconcile(root)
	}
}

func (s *Server) fitsBuffer(uri string, size int) bool {
	old, _ := s.ws.documents.Snapshot(source.URI(uri))
	return size >= 0 && size <= workspace.MaxFileText && size <= workspace.MaxRetainedText-(s.ws.documents.OpenBytes()-len(old.Text()))
}

func (s *Server) refuseBuffer(uri string, version int, minRev source.Revision, reason string) {
	floor := max(minRev, s.maxRev)
	s.ws.documents.Close(source.URI(uri))
	rev := floor + 1
	if snap, err := s.ws.documents.Open(source.URI(uri), ""); err == nil {
		for err == nil && snap.Revision() <= floor {
			snap, err = s.ws.documents.Change(source.URI(uri), snap.Revision(), nil)
		}
		s.ws.documents.Close(source.URI(uri))
		if err == nil && snap.Revision() > floor {
			rev = snap.Revision()
		}
	}
	if rev > s.maxRev {
		s.maxRev = rev
	}
	p, _ := workspace.PathFromURI(uri)
	s.buffers[uri] = buffer{uri: uri, path: p, version: version, revision: rev, unavailable: reason}
	s.recordFileEvent(uri)
	for _, req := range s.requests {
		req.stop()
	}
	s.launch(true)
	if workspace.Owner(s.roots, p) == "" {
		return
	}
	v := version
	s.publish(publishDiagnosticsParams{
		URI:         uri,
		Version:     &v,
		Diagnostics: []analysis.Diagnostic{diag(uri, "INPUT_BUDGET_EXCEEDED", 1, reason)},
	})
}

func (s *Server) traceJSON(tag string, v any) {
	if s.traceEnabled {
		b, _ := json.Marshal(v)
		fmt.Fprintln(s.errOut, tag, string(b))
	}
}

func (s *Server) startAnalysis() {
	if s.shutdown {
		return
	}
	copyBufs, copyRoots, current, selected := maps.Clone(s.buffers), slices.Clone(s.roots), s.epoch, s.override
	spawn := func(ctx context.Context, stop context.CancelFunc, origin string, fn func(context.Context) completed) {
		ctx, work := s.newWork(ctx, origin, "", nil, time.Time{})
		go func() {
			defer stop()
			work.Start()
			res := fn(ctx)
			res.work = work
			work.Finish()
			status := "finished"
			if ctx.Err() != nil {
				status = "cancelled"
			}
			work.Complete(status)
			sendOrDone(s.results, res, s.done)
		}()
	}
	if s.docPd && !s.docAct {
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		prev := s.documents
		s.docPd, s.docAct, s.cancelDocument = false, true, stop
		spawn(ctx, stop, "document-background", func(ctx context.Context) completed {
			return analyze(ctx, current, copyRoots, copyBufs, selected, prev, true, "", s.ws.schemas)
		})
	}
	if !s.active && s.pending {
		ctx, stop := context.WithCancel(context.Background())
		events := s.workEvents
		s.pending, s.active, s.cancel = false, true, stop
		s.workEvents = workspaceEvents{files: map[string]bool{}, reset: map[string]bool{}, reconcile: map[string]bool{}}
		spawn(ctx, stop, "workspace-background", func(ctx context.Context) completed {
			return s.ws.advance(ctx, current, copyRoots, copyBufs, selected, events)
		})
	}
}

func (s *Server) handleRenderResponse(r renderResponse) {
	req, ok := s.requests[string(r.id)]
	if !ok || req.ctx != r.ctx {
		s.renderBusy = false
		return
	}
	preflightNotice := r.err != nil && r.proof == nil && r.ctx.Err() == nil
	if r.err == nil {
		if !r.proof.stateValid(r.ctx, s.buffers, s.roots, s.override, s.ws.renderEvents(s.roots), s.diskGen) {
			r.err = fmt.Errorf("render inputs changed while running; request a fresh render action")
		} else if !r.diskValidated || r.validatedRenderGen != s.renderGeneration {
			if r.revalidations >= 2 {
				r.err = fmt.Errorf("render inputs changed while running; request a fresh render action")
			} else {
				curBuffers, curRenderGen := maps.Clone(s.buffers), s.renderGeneration
				next := r
				next.revalidations++
				go func() {
					if !next.proof.diskValid(next.ctx, curBuffers) {
						next.err = fmt.Errorf("render inputs changed while running; request a fresh render action")
					} else {
						next.diskValidated = true
						next.validatedRenderGen = curRenderGen
					}
					sendOrDone(s.rendered, next, s.done)
				}()
				return
			}
		}
	}
	s.renderBusy = false
	req.stop()
	delete(s.requests, string(r.id))
	if r.err != nil {
		s.reject(r.id, -32803, r.err.Error())
		if preflightNotice {
			s.showMsg(2, "Argo CD render-check: "+r.err.Error())
		}
		return
	}
	s.reply(r.id, r.result)
	s.showMsg(3, r.result.Message)
	if s.canShowDoc {
		_ = s.sendRPC("argocd-render-output", "window/showDocument", showDocumentParams{
			URI:       workspace.FileURI(r.result.Output),
			TakeFocus: true,
		})
	}
}

func (s *Server) handleQueryResult(q queryResult) int {
	if q.trace != "" {
		fmt.Fprint(s.errOut, q.trace)
	}
	key := string(q.id)
	req, ok := s.requests[key]
	if !ok || req.ctx != q.ctx {
		return 0
	}
	req.stop()
	delete(s.requests, key)
	if s.shutdown || (q.epoch != s.epoch && (q.proof == nil || q.candidateProof != nil)) || (q.editGeneration != nil && *q.editGeneration != s.editGeneration) || (q.proof != nil && !q.proof.valid(s.buffers, s.roots, s.override, s.diskGen)) || (q.candidateProof != nil && !q.candidateProof.valid(s.buffers, s.roots, s.override, s.diskGen)) || (q.symbolProof != nil && !s.ws.symbolsValid(q.symbolProof)) {
		s.reject(q.id, -32801, "analysis changed", analysis.Refuse("STALE_INPUT", "analysis changed"))
		req.work.Reply("stale")
		return 0
	}
	if q.code != 0 {
		s.reject(q.id, q.code, q.why, q.refusal)
		req.work.Reply("refused")
		return 0
	}
	s.reply(q.id, q.answer)
	req.work.Reply("delivered")
	if q.candidateLoc != nil {
		var err error
		if s.canShowDoc {
			sel := q.candidateLoc.Range
			err = s.sendRPC(refCandRespPrefix+string(q.id), "window/showDocument", showDocumentParams{
				URI:       q.candidateLoc.URI,
				Selection: &sel,
				TakeFocus: true,
			})
		} else {
			err = s.sendRPC(nil, "window/showMessage", showMessageParams{Type: 3, Message: q.candidateMsg})
		}
		if err != nil {
			fmt.Fprintln(s.errOut, "candidate navigation delivery failed:", err)
			return 2
		}
	}
	if q.explainMsg != "" {
		s.showMsg(3, q.explainMsg)
	}
	return 0
}

func (s *Server) handleAnalysisResult(res completed) {
	if res.documentOnly {
		s.docAct = false
	} else {
		s.active = false
		if !res.unchIn {
			s.editGeneration++
		}
	}
	s.pending = s.pending || res.more
	if (s.pending && !s.active) || (s.docPd && !s.docAct) {
		s.arm(time.Millisecond)
	}
	if res.epoch != s.epoch || s.shutdown {
		res.work.Publish("discarded")
		if !s.shutdown && !res.documentOnly && len(res.publications) > 0 {
			for _, clr := range s.ws.retryPublications(res.publications, s.buffers) {
				s.publish(publishDiagnosticsParams{URI: clr.uri, Diagnostics: clr.diagnostics})
				delete(s.published, clr.uri)
			}
			s.pending = true
			s.arm(time.Millisecond)
		}
		s.traceJSON("argocd-analysis-discarded", res.stats)
		return
	}
	res.work.Publish("accepted")
	if res.documentOnly {
		s.traceJSON("argocd-document-analysis", res.stats)
		nextPub, targets := map[string]publication{}, map[string]workspace.Target{}
		for _, sc := range res.scopes {
			for _, f := range sc.files {
				targets[string(f.Snapshot.URI())] = stripTarget(f.Target)
			}
		}
		for _, p := range res.publications {
			cur, opened := s.buffers[p.uri]
			stronger, prev := s.published[p.uri], s.docPublished[p.uri]
			_, ok := s.docPublished[p.uri]
			if (!ok || !reflect.DeepEqual(prev, p)) && !(opened && stronger.hasInput && stronger.revision == cur.revision && stronger.target == targets[p.uri]) {
				s.publish(publishDiagnosticsParams{
					URI:           p.uri,
					Version:       p.version,
					Diagnostics:   p.diagnostics,
					AnalysisScope: "document",
				})
			}
			nextPub[p.uri] = p
		}
		s.docPublished, s.documents = nextPub, res
		return
	}
	res.editGeneration = s.editGeneration
	s.latest = res
	s.traceJSON("argocd-analysis", res.stats)
	last := map[string]publication{}
	for _, p := range recoverDocumentPublications(res, s.documents, s.roots, s.buffers) {
		if p.uri != "" {
			last[p.uri] = p
		}
	}
	for _, uri := range slices.Sorted(maps.Keys(last)) {
		pub := last[uri]
		pub.version = optVer(s.buffers, pub.uri)
		s.publish(publishDiagnosticsParams{
			URI:           pub.uri,
			Version:       pub.version,
			Diagnostics:   pub.diagnostics,
			AnalysisScope: cmp.Or(pub.phase, "workspace"),
		})
		retained := false
		owned := false
		if p, err := workspace.PathFromURI(pub.uri); err == nil {
			owned = workspace.Owner(s.roots, p) != ""
			s.ws.withRLock(func() { retained = s.ws.files[canonURI(p)] != nil })
		}
		if (!owned || pub.version == nil) && len(pub.diagnostics) == 0 && !retained {
			delete(s.published, pub.uri)
		}
	}
}

func (s *Server) handleMessage(event incoming) {
	if err := s.dispatchMessage(event); err != nil {
		s.reject(event.message.ID, err.code, err.msg, err.refusal)
	}
}

func (s *Server) dispatchMessage(event incoming) *rpcErr {
	m := event.message
	if m.Method == "" {
		idStr := string(m.ID)
		if idStr == `"argocd-watch-registration"` && len(m.Error) > 0 && string(m.Error) != "null" {
			fmt.Fprintln(s.errOut, "file watcher registration failed; using 30-second reconciliation")
		}
		if strings.HasPrefix(idStr, `"`+refCandRespPrefix) || slices.Contains([]string{`"argocd-render-output"`, `"argocd-watch-unregister"`, `"argocd-watch-registration"`}, idStr) {
			return nil
		}
	}
	s.logger.Debug("lsp message received", "method", m.Method, "epoch", s.epoch)
	if m.Method == "initialize" {
		return s.handleInitialize(m)
	}
	if !s.initialized {
		return newRPCErr(-32002, "server not initialized")
	}
	if s.shutdown {
		return newRPCErr(-32600, "server is shut down")
	}
	showExplanation, candidateRequest := false, false
	if converted, refusal, handled := referenceCandidateRequest(m, s.buffers); handled {
		if refusal != nil {
			return newRPCErr(-32801, "", refusal)
		}
		m, candidateRequest = converted, true
	}
	if m.Method == refCandM && !candidateRequest {
		return newRPCErr(-32601, "candidate navigation requires an explicit candidate command")
	}
	if m.Method == "workspace/executeCommand" {
		if converted, refusal, handled := explainRequest(m, s.buffers); handled {
			if refusal != nil {
				return newRPCErr(-32801, "", refusal)
			}
			m, showExplanation = converted, true
		}
	}
	if p, ok := parseParams(m.Params); m.Method == "codeAction/resolve" && ok && len(p.Command) > 0 {
		if _, refusal, handled := explainRequest(message{Params: p.Command}, s.buffers); handled {
			if refusal != nil {
				return newRPCErr(-32801, "", refusal)
			}
			s.reply(m.ID, json.RawMessage(m.Params))
			return nil
		}
	}
	b, opened := s.buffers[queryURI(m)]
	if (m.Method == analysisStatusM || m.Method == compatibilityM) && (!opened || b.unavailable != "") {
		return newRPCErr(-32602, "", analysis.Refuse("INPUT_UNAVAILABLE", "editor analysis status requires an accepted open buffer"))
	}
	var extraActions []any
	if p, ok := parseParams(m.Params); s.canExplain && ok && m.Method == "textDocument/codeAction" {
		extraActions = explainActions(p, s.buffers, s.roots)
		if len(extraActions) > 0 && len(p.Context.Only) > 0 && !slices.ContainsFunc(p.Context.Only, func(k string) bool {
			return k != "source.argocd.explainAnalysis" && k != "source.argocd.explainCompatibility"
		}) {
			s.reply(m.ID, extraActions)
			return nil
		}
	}
	switch m.Method {
	case "initialized":
		if s.canWatch {
			_ = s.sendRPC("argocd-watch-registration", "client/registerCapability", registrationParams{
				Registrations: []registrationItem{{
					ID:              "argocd-workspace-files",
					Method:          "workspace/didChangeWatchedFiles",
					RegisterOptions: watcherOptions{Watchers: []watcherItem{{GlobPattern: "**/*", Kind: 7}}},
				}},
			})
		}
		s.launch(true)
	case "shutdown":
		s.Shutdown()
		s.reply(m.ID, nil)
	case "textDocument/didOpen":
		s.handleDidOpen(m)
	case "textDocument/didChange":
		s.handleDidChange(m)
	case "textDocument/didClose":
		s.handleDidClose(m)
	case "textDocument/didSave", "workspace/didChangeWatchedFiles":
		s.handleFilesChanged(m)
	case "workspace/didChangeWorkspaceFolders":
		s.handleWorkspaceFoldersChanged(m)
	case "workspace/didChangeConfiguration":
		s.handleConfigurationChanged(m)
	case "workspace/executeCommand":
		return s.handleRenderCommand(m)
	case analysisStatusM, compatibilityM, refCandM, "textDocument/codeAction", "codeAction/resolve", "textDocument/definition", "textDocument/references", "textDocument/documentSymbol", "textDocument/hover", "textDocument/completion", "workspace/symbol", "textDocument/prepareRename", "textDocument/rename":
		return s.dispatchQuery(m, event.received, showExplanation, extraActions)
	case "$/cancelRequest":
		s.handleCancelRequest(m)
	case "$/setTrace":
	default:
		return newRPCErr(-32601, "method is not implemented")
	}
	return nil
}

func (s *Server) handleInitialize(m message) *rpcErr {
	if s.initialized {
		return newRPCErr(-32600, "already initialized")
	}
	p, ok := parseParams(m.Params)
	if !ok {
		return newRPCErr(-32602, "invalid initialize params")
	}
	s.roots = nil
	candidates := p.WorkspaceFolders
	if len(candidates) == 0 {
		candidates = append(candidates, uriDoc{URI: p.RootURI})
	}
	for _, u := range candidates {
		if u.URI == "" {
			continue
		}
		if path, e := workspace.PathFromURI(u.URI); e == nil {
			s.roots = append(s.roots, path)
		}
	}
	if len(s.roots) == 0 {
		return newRPCErr(-32602, "a local workspace root is required")
	}
	s.override = p.InitializationOptions.TargetVersion
	s.initialized = true
	s.canEdit = p.Capabilities.Workspace.WorkspaceEdit.DocumentChanges
	s.canWatch = p.Capabilities.Workspace.DidChangeWatchedFiles.DynamicRegistration
	s.canShowDoc = p.Capabilities.Window.ShowDocument.Support
	s.canExplain = len(p.Capabilities.TextDocument.CodeAction.CodeActionLiteralSupport) > 0 && string(p.Capabilities.TextDocument.CodeAction.CodeActionLiteralSupport) != "null"

	commands := []string{explainCmd, compatCmd}
	if s.canExplain {
		commands = append(commands, refCandCmd)
	}
	if s.canEdit && s.renderer != nil {
		commands = append(commands, renderCmd)
	}
	caps := serverCapabilities{
		TextDocumentSync:        textDocumentSyncOptions{OpenClose: true, Change: 2, Save: true},
		HoverProvider:           true,
		DefinitionProvider:      true,
		ReferencesProvider:      true,
		DocumentSymbolProvider:  true,
		WorkspaceSymbolProvider: true,
		ExecuteCommandProvider:  executeCommandOptions{Commands: commands},
		Workspace: workspaceCapabilities{
			WorkspaceFolders: workspaceFoldersCapabilities{Supported: true, ChangeNotifications: true},
		},
	}
	if s.canEdit || s.canExplain {
		caps.CodeActionProvider = &codeActionOptions{ResolveProvider: true}
	}
	if s.canEdit {
		caps.RenameProvider = &renameOptions{PrepareProvider: true}
	}
	s.logger.Info("lsp initialized", "roots", len(s.roots), "override", s.override)
	s.reply(m.ID, initializeResult{
		Capabilities: caps,
		ServerInfo:   serverInfo{Name: buildinfo.Server, Version: buildinfo.ServerVersion},
	})
	return nil
}

func (s *Server) handleDidOpen(m message) {
	p, ok := parseParams(m.Params)
	td := p.TextDocument
	old, existed := s.buffers[td.URI]
	docPath, e := workspace.PathFromURI(td.URI)
	if !ok || e != nil || (existed && td.Version <= old.version) {
		return
	}
	if len(td.URI) > 4096 || (!existed && len(s.buffers) >= 2048) {
		fmt.Fprintln(s.errOut, "open buffer URI or entry budget exhausted")
		return
	}
	if !s.fitsBuffer(td.URI, len(td.Text)) {
		s.refuseBuffer(td.URI, td.Version, old.revision, "open buffer text exceeds the 5 MiB file or 128 MiB retained-text budget")
		return
	}
	snap, err := s.acceptBuffer(td.URI, td.Text, old.revision)
	if err != nil {
		s.refuseBuffer(td.URI, td.Version, old.revision, err.Error())
		return
	}
	s.buffers[td.URI] = buffer{
		path:     docPath,
		hash:     sha256.Sum256([]byte(snap.Text())),
		hasHash:  true,
		snapshot: snap,
		version:  td.Version,
		revision: snap.Revision(),
	}
	s.recordFileEvent(td.URI)
	s.launch(true)
}

func (s *Server) handleDidChange(m message) {
	p, ok := parseParams(m.Params)
	uri, ver := p.TextDocument.URI, p.TextDocument.Version
	old, existed := s.buffers[uri]
	if !ok || !existed || ver <= old.version {
		return
	}
	snap, valid, unavailable, budgetErr, nextRev := old.snapshot, true, old.unavailable != "", "", old.revision+1
	for _, ch := range p.ContentChanges {
		var next source.Snapshot
		var e error
		if unavailable {
			if ch.Range != nil {
				budgetErr, valid = "buffer unavailable after budget refusal; send a full replacement or close/reopen", false
			} else if !s.fitsBuffer(uri, len(ch.Text)) {
				budgetErr, valid = "replacement exceeds retained text budget", false
			} else {
				next, e = source.New(source.URI(uri), nextRev, ch.Text)
				unavailable = false
			}
		} else {
			span := source.Span{End: len(snap.Text())}
			if ch.Range != nil {
				span, e = spanFromRange(snap, *ch.Range)
			}
			if e == nil && !s.fitsBuffer(uri, len(snap.Text())-(span.End-span.Start)+len(ch.Text)) {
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
	if unavailable && budgetErr == "" {
		budgetErr = "buffer unavailable after budget refusal; send a full replacement or close/reopen"
	}
	if budgetErr != "" {
		s.refuseBuffer(uri, ver, old.revision, budgetErr)
		return
	}
	if !valid {
		fmt.Fprintln(s.errOut, "rejected invalid incremental edit")
		return
	}
	accepted, err := s.acceptBuffer(uri, snap.Text(), old.revision)
	if err != nil {
		s.refuseBuffer(uri, ver, old.revision, err.Error())
		return
	}
	s.recordFileEvent(uri)
	docPath := old.path
	if docPath == "" {
		docPath, _ = workspace.PathFromURI(uri)
	}
	s.buffers[uri] = buffer{
		path:     docPath,
		hash:     sha256.Sum256([]byte(accepted.Text())),
		hasHash:  true,
		snapshot: accepted,
		version:  ver,
		revision: accepted.Revision(),
	}
	s.launch(true)
}

func (s *Server) handleDidClose(m message) {
	p, ok := parseParams(m.Params)
	if !ok {
		return
	}
	uri := p.TextDocument.URI
	old, existed := s.buffers[uri]
	s.ws.documents.Close(source.URI(uri))
	s.recordFileEvent(uri)
	delete(s.buffers, uri)
	delete(s.docPublished, uri)
	if existed {
		owned := workspace.Owner(s.roots, old.path) != ""
		if owned || len(s.published[uri].payload) > 0 {
			s.publish(publishDiagnosticsParams{
				URI:           uri,
				Diagnostics:   []analysis.Diagnostic{},
				AnalysisScope: "document",
			})
		}
		if !owned {
			delete(s.published, uri)
		}
	}
	s.launch(existed)
}

func (s *Server) handleFilesChanged(m message) {
	p, _ := parseParams(m.Params)
	changedRoots := map[string]bool{}
	for _, u := range append(p.Changes, p.TextDocument) {
		if u.URI != "" {
			path, _ := workspace.PathFromURI(u.URI)
			changedRoots[workspace.Owner(s.roots, path)] = true
			s.recordFileEvent(u.URI)
		}
	}
	if len(changedRoots) == 0 {
		for _, r := range s.roots {
			changedRoots[r] = true
			s.workEvents.reconcile[r] = true
			s.ws.markReconcile(r)
		}
	}
	for r := range changedRoots {
		s.diskGen[r]++
	}
	if len(changedRoots) > 0 {
		s.renderGeneration++
	}
	s.launch(false)
}

func (s *Server) handleWorkspaceFoldersChanged(m message) {
	prevRoots := slices.Clone(s.roots)
	p, ok := parseParams(m.Params)
	if !ok {
		return
	}
	for _, f := range p.Event.Removed {
		if path, e := workspace.PathFromURI(f.URI); e == nil {
			s.ws.invalidateRoot(path)
			s.roots = slices.DeleteFunc(s.roots, func(r string) bool { return r == path })
		}
	}
	for _, f := range p.Event.Added {
		if path, e := workspace.PathFromURI(f.URI); e == nil {
			s.ws.invalidateRoot(path)
			s.workEvents.reset[path] = true
			if !slices.Contains(s.roots, path) {
				s.roots = append(s.roots, path)
			}
		}
	}
	sortRootsDesc(s.roots)
	for uri := range s.published {
		if path, _ := workspace.PathFromURI(uri); workspace.Owner(s.roots, path) == "" {
			s.publish(publishDiagnosticsParams{URI: uri, Diagnostics: []analysis.Diagnostic{}})
			delete(s.published, uri)
		}
	}
	s.launch(!slices.Equal(prevRoots, s.roots))
}

func (s *Server) handleConfigurationChanged(m message) {
	p, ok := parseParams(m.Params)
	if !ok {
		return
	}
	changed := s.override != p.Settings.TargetVersion
	s.override = p.Settings.TargetVersion
	if changed {
		for _, r := range s.roots {
			s.workEvents.reset[r] = true
		}
	}
	s.launch(changed)
}

func (s *Server) handleCancelRequest(m message) {
	p, ok := parseParams(m.Params)
	req, has := s.requests[string(p.ID)]
	if !ok || !has {
		return
	}
	req.work.Cancel()
	req.stop()
	delete(s.requests, string(p.ID))
	s.reject(p.ID, -32800, "request cancelled")
	req.work.Reply("cancelled")
}

func (s *Server) dispatchQuery(m message, received time.Time, showExplanation bool, extraActions []any) *rpcErr {
	key := string(m.ID)
	if _, dup := s.requests[key]; dup {
		return newRPCErr(-32600, "duplicate request id")
	}
	slots := s.readSlots
	if slices.Contains([]string{analysisStatusM, compatibilityM, refCandM, "textDocument/codeAction", "codeAction/resolve", "textDocument/rename", "textDocument/prepareRename", "workspace/symbol", "textDocument/references"}, m.Method) {
		slots = s.editSlots
	}
	select {
	case slots <- struct{}{}:
	default:
		return newRPCErr(-32803, "request capacity is busy; retry the current request")
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	ctx, work := s.newWork(ctx, "request", m.Method, m.ID, received)
	s.requests[key] = pendingQuery{work: work, ctx: ctx, stop: stop}
	snap := querySnapshot{
		msg:             m,
		input:           s.latest,
		localInput:      s.documents,
		buffers:         maps.Clone(s.buffers),
		roots:           slices.Clone(s.roots),
		override:        s.override,
		diskGen:         maps.Clone(s.diskGen),
		epoch:           s.epoch,
		editable:        s.canEdit,
		canCandidates:   s.canExplain,
		showExplanation: showExplanation,
		extraActions:    extraActions,
	}
	go func() {
		res, terminal := queryResult{}, "finished"
		work.Start()
		defer func() {
			<-slots
			work.Release(terminal)
			if res.ctx != nil {
				sendOrDone(s.queries, res, s.done)
			}
		}()
		res = s.runQueryWorker(ctx, snap)
		if ctx.Err() != nil {
			res.code, res.why, terminal = -32800, "request cancelled", "cancelled"
		} else if res.code != 0 {
			terminal = "refused"
		}
		work.Finish()
	}()
	return nil
}
