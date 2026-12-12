--------------------------- MODULE ProofProtocol ---------------------------
(*
 * Faithful TLA+ model of the optimistic query/render proof protocol across:
 *   @go: internal/lsp/server.go:245-252 (30s ticker reconcile)
 *   @go: internal/lsp/server.go:358-394 (launch, recordFileEvent)
 *   @go: internal/lsp/server.go:454-463 (startAnalysis debounced launch)
 *   @go: internal/lsp/server.go:465-538 (handleRenderResponse, handleQueryResult L505!)
 *   @go: internal/lsp/server.go:917-983 (handleFilesChanged, handleWorkspaceFoldersChanged, handleConfigurationChanged)
 *   @go: internal/lsp/index_coord.go:38-167 (newReadProof, readProof.valid)
 *   @go: internal/lsp/index_coord.go:1800-1832 (workspaceIndex.proofValid)
 *   @go: internal/lsp/index_coord.go:1926-2004 (workspaceSymbols, symbolsValid)
 *   @go: internal/lsp/handlers_render.go:16-53, 166-205 (handleRenderCommand, renderProof.valid)
 *
 * Verifies whether a stale or inconsistent query, rename, workspace/symbol, or
 * render-check result can pass the Server event loop's proof acceptance gate!
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Files,          \* Finite set of files in one root, e.g. {"f1", "f2"}
    MaxGen          \* Small finite bound on epochs/generations to keep state space finite

\* Content values: "v0", "v1" (abstract SHA-256 content hashes)
Vals == {"v0", "v1"}

\* Query types modeled faithfully after handlers_query.go:24-165:
\*   "hover"        : localOnly = TRUE, uses engine=s, diskLocal=FALSE
\*   "references"   : complete = TRUE, uses engine=s, diskLocal=FALSE
\*   "rename"       : complete = TRUE, allScope = TRUE, uses engine=s, diskLocal=FALSE
\*   "definition"   : local or cross-file, diskLocal may be TRUE (ResolveLocalFile/chartScan) or FALSE
\*   "symbol"       : workspace/symbol, uses symbolProof (catalogs, events, files->rev)
\*   "render"       : executeCommand renderCheck, uses renderProof
QueryKinds == {"hover", "references", "rename", "definition", "symbol", "render"}

VARIABLES
    \* Ground truth disk & workspace state
    diskVal,        \* [Files -> Vals]
    notifiedDisk,   \* [Files -> Vals] (disk values observed by LSP via watcher/reconcile)
    diskExists,     \* [Files -> BOOLEAN]
    configVal,      \* Vals (disk .argocd-ls.yaml value)

    \* Server main event-loop state (internal/lsp/server.go:33-86)
    epoch,          \* Nat: s.epoch
    diskGen,        \* Nat: s.diskGen[root]
    override,       \* {"auto", "3.5.0"}: s.override
    buffers,        \* [Files -> [open: BOOLEAN, rev: Nat, val: Vals]]
    reconcilePend,  \* BOOLEAN: s.workEvents.reconcile[root]
    resetPend,      \* BOOLEAN: s.workEvents.reset[root]
    debounceArmed,  \* BOOLEAN: 120ms debounce pending before ws.advance runs

    \* workspaceIndex committed state (internal/lsp/index_coord.go)
    wsCatalogVer,   \* Nat: catalog pointer identity (changes on reset)
    wsConfigEvent,  \* Nat: root.configEvent
    sConfigEvent,   \* Nat: s.configEvents[root]
    wsRecEvent,     \* Nat: root.reconcileEvent (FIXED F-04)
    sRecEvent,      \* Nat: s.reconcileEvents[root] (FIXED F-04)
    wsScopeGen,     \* Nat: facts scope generation
    wsScopeComp,    \* BOOLEAN: s.scopeComplete(root, scope)
    wsFileHash,     \* [Files -> Vals]
    wsFileRev,      \* [Files -> Nat]
    wsFilePresent,  \* [Files -> BOOLEAN]
    wsFileInvalid,  \* [Files -> BOOLEAN]

    \* One in-flight query worker (sufficient to catch any single-request stale-delivery bug)
    qState,         \* "Idle" | "Running" | "ResultReady" | "Delivered" | "Rejected"
    qKind,          \* QueryKinds
    qTargetFile,    \* Files (target file of the query)
    qSnapEpoch,     \* Nat: snap.epoch
    qSnapDiskGen,   \* Nat: snap.diskGen[root]
    qSnapOverride,  \* {"auto", "3.5.0"}
    qSnapBuffers,   \* Snapshot of buffers at dispatchQuery
    qObservedDisk,  \* [Files -> Vals]: actual file contents used to compute qAnswer!
    qObservedExists,\* [Files -> BOOLEAN]: actual existence used to compute qAnswer!
    qObservedCfg,   \* Vals: actual config used to compute qAnswer!
    qProof,         \* Constructed proof record (readProof / symbolProof / renderProof)
    staleDelivery   \* Latched AT exact delivery instant: [ws, hover, render]

vars == <<diskVal, notifiedDisk, diskExists, configVal,
          epoch, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
          wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
          wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
          qState, qKind, qTargetFile, qSnapEpoch, qSnapDiskGen, qSnapOverride,
          qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof,
          staleDelivery>>

NoProof ==
    [ kind           |-> "none",
      hasEngine      |-> FALSE,
      catalogVer     |-> 0,
      scopeGen       |-> 0,
      complete       |-> FALSE,
      allScope       |-> FALSE,
      localOnly      |-> FALSE,
      diskLocal      |-> FALSE,
      override       |-> "auto",
      diskGen        |-> 0,
      configEvent    |-> 0,
      recEvent       |-> 0,
      files          |-> {},
      hashes         |-> [f \in Files |-> "v0"],
      symRevs        |-> [f \in Files |-> 0],
      openedRevs     |-> [f \in Files |-> 0],
      buffers        |-> [f \in Files |-> [open |-> FALSE, rev |-> 0, val |-> "v0"]] ]

\* Effective truth content of file f at the current instant (open buffer overrides disk).
CurrentTruthVal(f) ==
    IF buffers[f].open THEN buffers[f].val ELSE diskVal[f]

NotifiedTruthVal(f) ==
    IF buffers[f].open THEN buffers[f].val ELSE notifiedDisk[f]

CurrentTruthExists(f) ==
    buffers[f].open \/ diskExists[f]

Init ==
    /\ diskVal = [f \in Files |-> "v0"]
    /\ notifiedDisk = [f \in Files |-> "v0"]
    /\ diskExists = [f \in Files |-> TRUE]
    /\ configVal = "v0"
    /\ epoch = 1
    /\ diskGen = 1
    /\ override = "auto"
    /\ buffers = [f \in Files |-> [open |-> FALSE, rev |-> 0, val |-> "v0"]]
    /\ reconcilePend = FALSE
    /\ resetPend = FALSE
    /\ debounceArmed = FALSE
    /\ wsCatalogVer = 1
    /\ wsConfigEvent = 1
    /\ sConfigEvent = 1
    /\ wsRecEvent = 1
    /\ sRecEvent = 1
    /\ wsScopeGen = 1
    /\ wsScopeComp = TRUE
    /\ wsFileHash = [f \in Files |-> "v0"]
    /\ wsFileRev = [f \in Files |-> 1]
    /\ wsFilePresent = [f \in Files |-> TRUE]
    /\ wsFileInvalid = [f \in Files |-> FALSE]
    /\ qState = "Idle"
    /\ qKind = "references"
    /\ qTargetFile = CHOOSE f \in Files : TRUE
    /\ qSnapEpoch = 0
    /\ qSnapDiskGen = 0
    /\ qSnapOverride = "auto"
    /\ qSnapBuffers = [f \in Files |-> [open |-> FALSE, rev |-> 0, val |-> "v0"]]
    /\ qObservedDisk = [f \in Files |-> "v0"]
    /\ qObservedExists = [f \in Files |-> TRUE]
    /\ qObservedCfg = "v0"
    /\ qProof = NoProof
    /\ staleDelivery = [ws |-> FALSE, hover |-> FALSE, render |-> FALSE]

-----------------------------------------------------------------------------
\* Exact Go Proof Validation Predicates

\* @go: internal/lsp/index_coord.go:1800-1835 workspaceIndex.proofValid (FIXED F-04)
EngineProofValid(pr) ==
    /\ wsCatalogVer = pr.catalogVer
    /\ sConfigEvent = wsConfigEvent
    /\ sRecEvent = wsRecEvent
    /\ pr.recEvent = wsRecEvent
    /\ (pr.complete => wsScopeComp)
    /\ (pr.allScope => (wsScopeGen = pr.scopeGen /\ wsScopeComp))
    /\ \A f \in pr.files :
        (f \in DOMAIN pr.hashes /\ (~pr.localOnly \/ ~pr.buffers[f].open)) =>
            (wsFilePresent[f] /\ wsFileHash[f] = pr.hashes[f] /\ ~wsFileInvalid[f])

\* @go: internal/lsp/index_coord.go:101-167 readProof.valid
ReadProofValid(pr) ==
    /\ (pr.hasEngine => EngineProofValid(pr))
    /\ pr.override = override
    /\ ((~pr.hasEngine \/ pr.diskLocal) => (pr.diskGen = diskGen))
    \* Check open buffers for files in proof.files (L137-155)
    /\ \A f \in pr.files :
        /\ (pr.buffers[f].open => (buffers[f].open /\ buffers[f] = pr.buffers[f]))
        /\ (buffers[f].open => (pr.buffers[f].open /\ buffers[f] = pr.buffers[f]))
    \* Check newly opened files outside proof.files when !localOnly (L156-164)
    /\ \A f \in Files :
        (~(f \in pr.files) /\ ~pr.localOnly /\ buffers[f].open /\ (~pr.buffers[f].open \/ buffers[f] # pr.buffers[f])) => FALSE

\* @go: internal/lsp/index_coord.go:1988-2008 workspaceIndex.symbolsValid (FIXED F-04)
SymbolsValid(pr) ==
    /\ wsCatalogVer = pr.catalogVer
    /\ sConfigEvent = pr.configEvent
    /\ sRecEvent = wsRecEvent
    /\ pr.recEvent = wsRecEvent
    /\ \A f \in pr.files :
        wsFilePresent[f] /\ ~wsFileInvalid[f] /\ wsFileRev[f] = pr.symRevs[f]

\* @go: internal/lsp/handlers_render.go:188-208 renderProof.valid (FIXED F-05)
RenderProofValid(pr) ==
    /\ pr.override = override
    /\ sConfigEvent = pr.configEvent
    /\ pr.diskGen = diskGen
    /\ \A f \in Files :
        (pr.buffers[f].open => (buffers[f].open /\ buffers[f].rev = pr.openedRevs[f]))
    /\ \A f \in Files :
        buffers[f].open => (diskExists[f] /\ diskVal[f] = buffers[f].val)
    \* Revalidate(ctx) checks every chart input file on disk matches render-start snapshot!
    /\ \A f \in Files :
        (diskVal[f] = qObservedDisk[f] /\ diskExists[f] = qObservedExists[f])

\* @go: internal/lsp/server.go:505 handleQueryResult gate!
\*   s.shutdown || (q.epoch != s.epoch && (q.proof == nil || q.candidateProof != nil)) ||
\*   (q.proof != nil && !q.proof.valid(...)) ||
\*   (q.symbolProof != nil && !s.ws.symbolsValid(q.symbolProof))
HandleQueryGateAccepts ==
    IF qKind = "render" THEN
        RenderProofValid(qProof)
    ELSE IF qKind = "symbol" THEN
        \* Note: for workspace/symbol, q.proof == nil, so q.epoch != s.epoch REJECTS!
        /\ qSnapEpoch = epoch
        /\ SymbolsValid(qProof)
    ELSE
        \* For hover/references/rename/definition: q.proof != nil and q.candidateProof == nil!
        \* Therefore q.epoch != s.epoch is ALLOWED if ReadProofValid(qProof) holds!
        ReadProofValid(qProof)

-----------------------------------------------------------------------------
\* Actions

\* 1. Dispatch a query from the Server event loop (clones buffers, epoch, diskGen, override)
\* @go: internal/lsp/server.go:998-1028
DispatchQuery(kind, f) ==
    /\ qState = "Idle"
    /\ kind \in QueryKinds
    /\ qState'       = "Running"
    /\ qKind'        = kind
    /\ qTargetFile'  = f
    /\ qSnapEpoch'   = epoch
    /\ qSnapDiskGen' = diskGen
    /\ qSnapOverride'= override
    /\ qSnapBuffers' = buffers
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal,
                   epoch, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qObservedDisk, qObservedExists, qObservedCfg, qProof, staleDelivery>>

\* 2. Query worker executes against ws (RLock) & builds proof
\* @go: internal/lsp/index_coord.go:1387-1798 & 1926-1986 & handlers_render.go:34-49
WorkerFinishQuery ==
    /\ qState = "Running"
    /\ IF qKind = "symbol" THEN
           /\ qObservedDisk'   = wsFileHash
           /\ qObservedExists' = wsFilePresent
           /\ qObservedCfg'    = configVal
           /\ qProof'          = [NoProof EXCEPT
                                      !.kind        = "symbol",
                                      !.catalogVer  = wsCatalogVer,
                                      !.configEvent = wsConfigEvent,
                                      !.recEvent    = wsRecEvent,
                                      !.files       = {f \in Files : wsFilePresent[f] /\ ~wsFileInvalid[f]},
                                      !.symRevs     = wsFileRev]
           /\ qState'          = "ResultReady"
       ELSE IF qKind = "render" THEN
           \* Requires all open buffers saved to disk at start of render
           /\ \A f \in Files : qSnapBuffers[f].open => (diskExists[f] /\ diskVal[f] = qSnapBuffers[f].val)
           /\ qObservedDisk'   = diskVal
           /\ qObservedExists' = diskExists
           /\ qObservedCfg'    = configVal
           /\ qProof'          = [NoProof EXCEPT
                                      !.kind        = "render",
                                      !.override    = qSnapOverride,
                                      !.configEvent = sConfigEvent,
                                      !.diskGen     = qSnapDiskGen,
                                      !.openedRevs  = [f \in Files |-> qSnapBuffers[f].rev],
                                      !.buffers     = qSnapBuffers]
           /\ qState'          = "ResultReady"
       ELSE IF qKind = "hover" THEN
           \* localOnly query on qTargetFile (FIXED: diskLocal = !opened, recEvent = wsRecEvent)
           /\ qObservedDisk'   = [f \in Files |-> IF qSnapBuffers[f].open THEN qSnapBuffers[f].val ELSE diskVal[f]]
           /\ qObservedExists' = [f \in Files |-> qSnapBuffers[f].open \/ diskExists[f]]
           /\ qObservedCfg'    = configVal
           /\ qProof'          = [NoProof EXCEPT
                                      !.kind       = "read",
                                      !.hasEngine  = TRUE,
                                      !.catalogVer = wsCatalogVer,
                                      !.localOnly  = TRUE,
                                      !.diskLocal  = ~qSnapBuffers[qTargetFile].open,
                                      !.recEvent   = wsRecEvent,
                                      !.override   = qSnapOverride,
                                      !.diskGen    = qSnapDiskGen,
                                      !.files      = {qTargetFile},
                                      !.hashes     = [f \in Files |-> IF qSnapBuffers[f].open THEN qSnapBuffers[f].val ELSE diskVal[f]],
                                      !.buffers    = qSnapBuffers]
           /\ qState'          = "ResultReady"
       ELSE
           \* references / rename / definition over scope
           /\ (qKind \in {"references", "rename"}) => (wsScopeComp /\ sRecEvent = wsRecEvent)
           /\ qObservedDisk'   = [f \in Files |-> IF f = qTargetFile /\ qSnapBuffers[f].open THEN qSnapBuffers[f].val ELSE wsFileHash[f]]
           /\ qObservedExists' = wsFilePresent
           /\ qObservedCfg'    = configVal
           /\ qProof'          = [NoProof EXCEPT
                                      !.kind       = "read",
                                      !.hasEngine  = TRUE,
                                      !.catalogVer = wsCatalogVer,
                                      !.scopeGen   = wsScopeGen,
                                      !.complete   = wsScopeComp /\ sRecEvent = wsRecEvent,
                                      !.allScope   = (qKind = "rename"),
                                      !.localOnly  = FALSE,
                                      !.diskLocal  = FALSE,
                                      !.recEvent   = wsRecEvent,
                                      !.override   = qSnapOverride,
                                      !.diskGen    = qSnapDiskGen,
                                      !.files      = {f \in Files : wsFilePresent[f]},
                                      !.hashes     = wsFileHash,
                                      !.buffers    = qSnapBuffers]
           /\ qState'          = "ResultReady"
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal,
                   epoch, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qKind, qTargetFile, qSnapEpoch, qSnapDiskGen, qSnapOverride, qSnapBuffers, staleDelivery>>

\* 3. Event loop receives queryResult and runs the proof gate!
\*    Atomically latches whether a delivered answer was stale at the exact instant of delivery.
\* @go: internal/lsp/server.go:465-538
EventLoopHandleQueryResult ==
    /\ qState = "ResultReady"
    /\ IF HandleQueryGateAccepts THEN
           /\ qState' = "Delivered"
           /\ LET wsStale ==
                      \/ (qKind \in {"references", "rename", "definition"} /\ \E f \in Files : qObservedDisk[f] # NotifiedTruthVal(f))
                      \/ (qKind = "symbol" /\ \E f \in qProof.files : qObservedDisk[f] # NotifiedTruthVal(f))
                  hoverStale ==
                      /\ qKind = "hover"
                      /\ qObservedDisk[qTargetFile] # NotifiedTruthVal(qTargetFile)
                  renderStale ==
                      /\ qKind = "render"
                      /\ \E f \in Files : qObservedDisk[f] # diskVal[f]
              IN staleDelivery' = [ws |-> wsStale, hover |-> hoverStale, render |-> renderStale]
       ELSE
           /\ qState' = "Rejected"
           /\ UNCHANGED staleDelivery
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal,
                   epoch, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qKind, qTargetFile, qSnapEpoch, qSnapDiskGen, qSnapOverride, qSnapBuffers,
                   qObservedDisk, qObservedExists, qObservedCfg, qProof>>

\* 4. Disk file modified on filesystem AND LSP receives reconcile event:
\*    FIXED F-04: calls s.ws.markReconcile(r) synchronously, incrementing sRecEvent immediately!
DiskChangeWithReconcile(f, newVal) ==
    /\ epoch < MaxGen
    /\ diskGen < MaxGen
    /\ sRecEvent < MaxGen
    /\ diskVal[f] # newVal
    /\ diskVal'       = [diskVal EXCEPT ![f] = newVal]
    /\ notifiedDisk'  = [notifiedDisk EXCEPT ![f] = newVal]
    /\ diskGen'       = diskGen + 1
    /\ epoch'         = epoch + 1
    /\ sRecEvent'     = sRecEvent + 1
    /\ reconcilePend' = TRUE
    /\ debounceArmed' = TRUE
    /\ UNCHANGED <<diskExists, configVal, override, buffers, resetPend,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof, staleDelivery>>

\* Disk file created or modified + specific watched-file event for a file NOT yet in wsFiles
\* (or already in wsFiles, calling withdraw).
DiskChangeWithSpecificWatch(f, newVal) ==
    /\ epoch < MaxGen
    /\ diskGen < MaxGen
    /\ diskVal[f] # newVal
    /\ diskVal'       = [diskVal EXCEPT ![f] = newVal]
    /\ notifiedDisk'  = [notifiedDisk EXCEPT ![f] = newVal]
    /\ diskGen'       = diskGen + 1
    /\ epoch'         = epoch + 1
    /\ debounceArmed' = TRUE
    /\ wsFileInvalid' = [wsFileInvalid EXCEPT ![f] = TRUE]
    /\ wsScopeComp'   = FALSE
    /\ UNCHANGED <<diskExists, configVal, override, buffers, reconcilePend, resetPend,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen,
                   wsFileHash, wsFileRev, wsFilePresent,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof, staleDelivery>>

\* Disk file modified on disk AFTER executeRender finished Revalidate() and returned,
\* right before handleRenderResponse runs renderProof.valid() on the Server loop!
DiskChangeSilentDuringRender(f, newVal) ==
    /\ qState = "ResultReady"
    /\ qKind = "render"
    /\ ~buffers[f].open
    /\ diskVal[f] # newVal
    /\ diskVal' = [diskVal EXCEPT ![f] = newVal]
    /\ UNCHANGED <<notifiedDisk, diskExists, configVal,
                   epoch, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof, staleDelivery>>

\* Client edits an open buffer (didOpen / didChange) -> calls recordFileEvent(withdraw) + launch(true)
ClientEditBuffer(f, newVal) ==
    /\ epoch < MaxGen
    /\ (~buffers[f].open \/ buffers[f].val # newVal)
    /\ buffers'       = [buffers EXCEPT ![f] = [open |-> TRUE, rev |-> buffers[f].rev + 1, val |-> newVal]]
    /\ epoch'         = epoch + 1
    /\ debounceArmed' = TRUE
    /\ wsFileInvalid' = [wsFileInvalid EXCEPT ![f] = TRUE]
    /\ wsScopeComp'   = FALSE
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal, diskGen, override, reconcilePend, resetPend,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen,
                   wsFileHash, wsFileRev, wsFilePresent,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof, staleDelivery>>

\* Client changes targetVersion override (didChangeConfiguration L970-983)
ClientChangeOverride ==
    /\ epoch < MaxGen
    /\ LET newOv == IF override = "auto" THEN "3.5.0" ELSE "auto"
       IN /\ override'      = newOv
          /\ resetPend'     = TRUE
          /\ epoch'         = epoch + 1
          /\ debounceArmed' = TRUE
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal, diskGen, buffers, reconcilePend,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof, staleDelivery>>

\* Debounce fires -> ws.advance() runs and updates ws state to match disk/buffers
AdvanceSync ==
    /\ debounceArmed
    /\ wsScopeGen < MaxGen
    /\ wsCatalogVer < MaxGen
    /\ debounceArmed' = FALSE
    /\ reconcilePend' = FALSE
    /\ resetPend'     = FALSE
    /\ wsCatalogVer'  = IF resetPend THEN wsCatalogVer + 1 ELSE wsCatalogVer
    /\ wsConfigEvent' = sConfigEvent
    /\ wsRecEvent'    = sRecEvent
    /\ wsScopeGen'    = wsScopeGen + 1
    /\ wsScopeComp'   = TRUE
    /\ wsFileHash'    = [f \in Files |-> CurrentTruthVal(f)]
    /\ notifiedDisk'  = diskVal
    /\ wsFileRev'     = [f \in Files |-> IF CurrentTruthVal(f) # wsFileHash[f] THEN wsFileRev[f] + 1 ELSE wsFileRev[f]]
    /\ wsFilePresent' = [f \in Files |-> CurrentTruthExists(f)]
    /\ wsFileInvalid' = [f \in Files |-> FALSE]
    /\ UNCHANGED <<diskVal, diskExists, configVal, epoch, diskGen, override, buffers, sConfigEvent, sRecEvent,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof, staleDelivery>>

\* Allow terminal Delivered/Rejected states to reset to Idle so TLC checks sequences without deadlock
ResetQuery ==
    /\ qState \in {"Delivered", "Rejected"}
    /\ qState' = "Idle"
    /\ qProof' = NoProof
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal,
                   epoch, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qKind, qTargetFile, qSnapEpoch, qSnapDiskGen, qSnapOverride, qSnapBuffers,
                   qObservedDisk, qObservedExists, qObservedCfg, staleDelivery>>

Next ==
    \/ \E k \in QueryKinds, f \in Files : DispatchQuery(k, f)
    \/ WorkerFinishQuery
    \/ EventLoopHandleQueryResult
    \/ \E f \in Files, v \in Vals : DiskChangeWithReconcile(f, v)
    \/ \E f \in Files, v \in Vals : DiskChangeWithSpecificWatch(f, v)
    \/ \E f \in Files, v \in Vals : DiskChangeSilentDuringRender(f, v)
    \/ \E f \in Files, v \in Vals : ClientEditBuffer(f, v)
    \/ ClientChangeOverride
    \/ AdvanceSync
    \/ ResetQuery

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* SAFETY INVARIANTS (Target Properties)

\* Inv1 (BUG HUNT TARGET H1):
NoStaleWorkspaceQueryDelivered ==
    ~staleDelivery.ws

\* Inv2: Local hover query delivered MUST match current truth of its target file.
NoStaleHoverDelivered ==
    ~staleDelivery.hover

\* Inv3: Render response delivered MUST match current disk truth of all chart files.
NoStaleRenderDelivered ==
    ~staleDelivery.render

=============================================================================
