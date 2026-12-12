// Package lsp implements a bounded stdio transport and a serial workspace owner.
package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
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
		Logger      *slog.Logger
		PprofAddr   string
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
		path             string
		hash             [32]byte
		hasHash          bool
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
	querySnapshot struct {
		msg             message
		input           completed
		localInput      completed
		buffers         map[string]buffer
		roots           []string
		override        string
		diskGen         map[string]uint64
		epoch           uint64
		editable        bool
		canCandidates   bool
		showExplanation bool
		extraActions    []any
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
		Scope                string   `json:"scope"`
		Root                 string   `json:"root,omitempty"`
		Phase                string   `json:"phase,omitempty"`
		State                string   `json:"state,omitempty"`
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
		Complete             bool     `json:"complete"`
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
		ctx                context.Context
		id                 json.RawMessage
		result             RenderResult
		proof              *renderProof
		err                error
		diskValidated      bool
		validatedRenderGen uint64
		revalidations      int
	}
	renderProof struct {
		argument       renderArgument
		request        workspace.RenderRequest
		override       string
		opened         map[string]uint64
		diskGeneration uint64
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
		engine                                                             *workspaceIndex
		catalog                                                            *workspace.Catalog
		scope                                                              index.Scope
		scopeName, root, override                                          string
		complete, allProjects, localOnly, allScope, diskLocal              bool
		projectGeneration, scopeGeneration, diskGeneration, reconcileEvent uint64
		hashes                                                             map[source.URI][32]byte
		candidates                                                         map[index.Key][]index.Definition
		uses                                                               map[index.Key][]index.Use
		files, knownFiles                                                  map[string]bool
		filePaths                                                          map[string]string
		buffers                                                            map[string]buffer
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
		configEvent, reconcileEvent, reconcileTarget              uint64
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
		reconcileEvents map[string]uint64
		tracePhase       func(step string, uri source.URI)
		tracePhaseLocked func(step string, uri source.URI)
		traceMaxWave     int
	}
	workspaceSymbol struct {
		Name          string            `json:"name"`
		Kind          int               `json:"kind"`
		Location      analysis.Location `json:"location"`
		ContainerName string            `json:"containerName"`
	}
	symbolReadProof struct {
		catalogs        map[string]*workspace.Catalog
		events          map[string]uint64
		reconcileEvents map[string]uint64
		files           map[source.URI]source.Revision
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

	// Typed JSON-RPC and LSP protocol payloads.
	rpcEnvelope struct {
		JSONRPC string           `json:"jsonrpc"`
		ID      any              `json:"id,omitempty"`
		Method  string           `json:"method,omitempty"`
		Params  any              `json:"params,omitempty"`
		Result  any              `json:"result,omitempty"`
		Error   *rpcErrorPayload `json:"error,omitempty"`
	}
	rpcResponse struct {
		JSONRPC string `json:"jsonrpc"`
		ID      any    `json:"id"`
		Result  any    `json:"result"`
	}
	rpcErrorPayload struct {
		Code    int               `json:"code"`
		Message string            `json:"message"`
		Data    *analysis.Refusal `json:"data,omitempty"`
	}
	textDocumentSyncOptions struct {
		OpenClose bool `json:"openClose"`
		Change    int  `json:"change"`
		Save      bool `json:"save"`
	}
	executeCommandOptions struct {
		Commands []string `json:"commands"`
	}
	workspaceFoldersCapabilities struct {
		Supported           bool `json:"supported"`
		ChangeNotifications bool `json:"changeNotifications"`
	}
	workspaceCapabilities struct {
		WorkspaceFolders workspaceFoldersCapabilities `json:"workspaceFolders"`
	}
	codeActionOptions struct {
		ResolveProvider bool `json:"resolveProvider"`
	}
	renameOptions struct {
		PrepareProvider bool `json:"prepareProvider"`
	}
	serverCapabilities struct {
		TextDocumentSync        textDocumentSyncOptions `json:"textDocumentSync"`
		HoverProvider           bool                    `json:"hoverProvider"`
		DefinitionProvider      bool                    `json:"definitionProvider"`
		ReferencesProvider      bool                    `json:"referencesProvider"`
		DocumentSymbolProvider  bool                    `json:"documentSymbolProvider"`
		WorkspaceSymbolProvider bool                    `json:"workspaceSymbolProvider"`
		CompletionProvider      struct{}                `json:"completionProvider"`
		ExecuteCommandProvider  executeCommandOptions   `json:"executeCommandProvider"`
		Workspace               workspaceCapabilities   `json:"workspace"`
		CodeActionProvider      *codeActionOptions      `json:"codeActionProvider,omitempty"`
		RenameProvider          *renameOptions          `json:"renameProvider,omitempty"`
	}
	serverInfo struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	initializeResult struct {
		Capabilities serverCapabilities `json:"capabilities"`
		ServerInfo   serverInfo         `json:"serverInfo"`
	}
	publishDiagnosticsParams struct {
		URI           string                `json:"uri"`
		Version       *int                  `json:"version,omitempty"`
		Diagnostics   []analysis.Diagnostic `json:"diagnostics"`
		AnalysisScope string                `json:"x-argocd-analysis-scope"`
	}
	showMessageParams struct {
		Type    int    `json:"type"`
		Message string `json:"message"`
	}
	showDocumentParams struct {
		URI       string          `json:"uri"`
		Selection *analysis.Range `json:"selection,omitempty"`
		TakeFocus bool            `json:"takeFocus"`
	}
	watcherItem struct {
		GlobPattern string `json:"globPattern"`
		Kind        int    `json:"kind"`
	}
	watcherOptions struct {
		Watchers []watcherItem `json:"watchers"`
	}
	registrationItem struct {
		ID              string         `json:"id"`
		Method          string         `json:"method"`
		RegisterOptions watcherOptions `json:"registerOptions"`
	}
	registrationParams struct {
		Registrations []registrationItem `json:"registrations"`
	}
	unregistrationItem struct {
		ID     string `json:"id"`
		Method string `json:"method"`
	}
	unregistrationParams struct {
		Unregisterations []unregistrationItem `json:"unregisterations"`
	}
	versionedTextDocumentIdentifier struct {
		URI     string `json:"uri"`
		Version int    `json:"version"`
	}
	textDocumentEdit struct {
		TextDocument versionedTextDocumentIdentifier `json:"textDocument"`
		Edits        []analysis.TextEdit             `json:"edits"`
	}
	workspaceEdit struct {
		DocumentChanges []textDocumentEdit `json:"documentChanges"`
	}
	lspCommand struct {
		Title     string `json:"title"`
		Command   string `json:"command"`
		Arguments any    `json:"arguments"`
	}
	codeActionItem struct {
		Title   string         `json:"title"`
		Kind    string         `json:"kind"`
		Command *lspCommand    `json:"command,omitempty"`
		Data    *fixData       `json:"data,omitempty"`
		Edit    *workspaceEdit `json:"edit,omitempty"`
	}
	completionList struct {
		IsIncomplete bool `json:"isIncomplete"`
		Items        any  `json:"items"`
	}
	textDocumentPosParams struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Position analysis.Position `json:"position"`
	}
	refCandInternalParams struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Position analysis.Position          `json:"position"`
		Argument referenceCandidateArgument `json:"argument"`
		Resolve  bool                       `json:"resolve"`
	}
	inputIdentity struct {
		Source        string `json:"source"`
		URI           string `json:"uri"`
		Version       int    `json:"version"`
		Revision      uint64 `json:"revision"`
		SHA256        string `json:"sha256"`
		ConfigHash    string `json:"configHash"`
		ConfigSource  string `json:"configSource"`
		TargetVersion string `json:"targetVersion"`
		TargetSource  string `json:"targetSource"`
	}
	completenessStatus struct {
		Document  bool `json:"document"`
		Workspace bool `json:"workspace"`
	}
	operationStatus struct {
		Operation        string              `json:"operation"`
		Allowed          bool                `json:"allowed"`
		ReasonCode       string              `json:"reasonCode,omitempty"`
		Message          string              `json:"message,omitempty"`
		NextStep         string              `json:"nextStep,omitempty"`
		RelatedLocations []analysis.Location `json:"relatedLocations,omitempty"`
		ResultCount      *int                `json:"resultCount,omitempty"`
	}
	referenceCandidatesReport struct {
		Label         string                      `json:"label"`
		Selection     analysis.Location           `json:"selection"`
		ScopeComplete bool                        `json:"scopeComplete"`
		Truncated     bool                        `json:"truncated"`
		Complete      bool                        `json:"complete"`
		Items         []analysis.ProjectCandidate `json:"items"`
		ReasonCode    string                      `json:"reasonCode"`
		Message       string                      `json:"message"`
		NextStep      string                      `json:"nextStep"`
	}
	referenceCandidateResult struct {
		Location analysis.Location `json:"location"`
		Message  string            `json:"message"`
	}
	analysisStatusReport struct {
		Root                string                     `json:"root"`
		Roots               []string                   `json:"roots"`
		Scope               string                     `json:"scope"`
		Phase               string                     `json:"phase"`
		InputIdentity       inputIdentity              `json:"inputIdentity"`
		Completeness        completenessStatus         `json:"completeness"`
		Reasons             []*analysis.Refusal        `json:"reasons"`
		Operations          []operationStatus          `json:"operations"`
		ReferenceCandidates *referenceCandidatesReport `json:"referenceCandidates,omitempty"`
	}
	readProofTrace struct {
		Method          string `json:"method"`
		Epoch           uint64 `json:"epoch"`
		Root            string `json:"root"`
		DependencyFiles int    `json:"dependencyFiles"`
		KnownFiles      int    `json:"knownFiles"`
		DiskGeneration  uint64 `json:"diskGeneration"`
	}
)

var (
	errFileLimit           = fmt.Errorf("workspace exceeds 100,000 candidate files")
	errMetadataBudget      = fmt.Errorf("workspace file metadata exceeds %d MiB budget", indexSummaryBytes/(1024*1024))
	errSummaryBudget       = fmt.Errorf("workspace summary exceeds %d MiB budget", indexSummaryBytes/(1024*1024))
	errDiscoveryIncomplete = fmt.Errorf("workspace discovery incomplete")
)
