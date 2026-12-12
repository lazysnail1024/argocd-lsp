--------------------------- MODULE ProofProtocol ---------------------------
(*
 * Faithful TLA+ model of the optimistic query/render proof protocol across:
 *   @go: internal/lsp/server.go:245-252, 358-538, 917-1055
 *   @go: internal/lsp/index_coord.go:38-167, 1850-2060
 *   @go: internal/lsp/handlers_render.go:16-53, 166-225
 *
 * Includes:
 *   - Off-loop render disk validation (Defect 7 fix: render worker runs
 *     proof.diskValid off the main event loop, and handleRenderResponse runs
 *     fast in-memory stateValid + off-loop revalidation on editGen change).
 *   - Explicit Rejection on preflight / incomplete scope failure so TLC runs
 *     with deadlock checking ENABLED (no artificial -deadlock flag!).
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Files,          \* e.g. {"f1", "f2"}
    MaxGen          \* Small finite bound on epochs/generations

Vals == {"v0", "v1"}
QueryKinds == {"hover", "references", "rename", "definition", "symbol", "render"}

VARIABLES
    diskVal,
    notifiedDisk,
    diskExists,
    configVal,

    \* Server main event-loop state
    epoch,
    editGen,
    diskGen,
    override,
    buffers,
    reconcilePend,
    resetPend,
    debounceArmed,

    \* workspaceIndex committed state
    wsCatalogVer,
    wsConfigEvent,
    sConfigEvent,
    wsRecEvent,
    sRecEvent,
    wsScopeGen,
    wsScopeComp,
    wsFileHash,
    wsFileRev,
    wsFilePresent,
    wsFileInvalid,

    \* One in-flight query/render worker
    qState,         \* "Idle" | "Running" | "RenderRevalidating" | "ResultReady" | "Delivered" | "Rejected"
    qKind,
    qTargetFile,
    qSnapEpoch,
    qSnapEditGen,
    qSnapDiskGen,
    qSnapOverride,
    qSnapBuffers,
    qObservedDisk,
    qObservedExists,
    qObservedCfg,
    qProof,
    qDiskValidated,
    qValidatedEditGen,
    qRevalidations,
    staleDelivery

vars == <<diskVal, notifiedDisk, diskExists, configVal,
          epoch, editGen, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
          wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
          wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
          qState, qKind, qTargetFile, qSnapEpoch, qSnapEditGen, qSnapDiskGen, qSnapOverride,
          qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof,
          qDiskValidated, qValidatedEditGen, qRevalidations, staleDelivery>>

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
    /\ editGen = 1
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
    /\ qSnapEditGen = 0
    /\ qSnapDiskGen = 0
    /\ qSnapOverride = "auto"
    /\ qSnapBuffers = [f \in Files |-> [open |-> FALSE, rev |-> 0, val |-> "v0"]]
    /\ qObservedDisk = [f \in Files |-> "v0"]
    /\ qObservedExists = [f \in Files |-> TRUE]
    /\ qObservedCfg = "v0"
    /\ qProof = NoProof
    /\ qDiskValidated = FALSE
    /\ qValidatedEditGen = 0
    /\ qRevalidations = 0
    /\ staleDelivery = [ws |-> FALSE, hover |-> FALSE, render |-> FALSE]

-----------------------------------------------------------------------------
\* Proof Validation Predicates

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

ReadProofValid(pr) ==
    /\ (pr.hasEngine => EngineProofValid(pr))
    /\ pr.override = override
    /\ ((~pr.hasEngine \/ pr.diskLocal) => (pr.diskGen = diskGen))
    /\ \A f \in pr.files :
        /\ (pr.buffers[f].open => (buffers[f].open /\ buffers[f] = pr.buffers[f]))
        /\ (buffers[f].open => (pr.buffers[f].open /\ buffers[f] = pr.buffers[f]))
    /\ \A f \in Files :
        (~(f \in pr.files) /\ ~pr.localOnly /\ buffers[f].open /\ (~pr.buffers[f].open \/ buffers[f] # pr.buffers[f])) => FALSE

SymbolsValid(pr) ==
    /\ wsCatalogVer = pr.catalogVer
    /\ sConfigEvent = pr.configEvent
    /\ sRecEvent = wsRecEvent
    /\ pr.recEvent = wsRecEvent
    /\ \A f \in pr.files :
        wsFilePresent[f] /\ ~wsFileInvalid[f] /\ wsFileRev[f] = pr.symRevs[f]

\* Fast in-memory check run on the main LSP event loop (handlers_render.go:stateValid)
RenderStateValid(pr) ==
    /\ pr.override = override
    /\ sConfigEvent = pr.configEvent
    /\ pr.diskGen = diskGen
    /\ \A f \in Files :
        (pr.buffers[f].open => (buffers[f].open /\ buffers[f].rev = pr.openedRevs[f]))

\* Off-loop disk check (handlers_render.go:diskValid = renderInputsSaved + Revalidate)
RenderDiskValid(bufSnap) ==
    /\ \A f \in Files : bufSnap[f].open => (diskExists[f] /\ diskVal[f] = bufSnap[f].val)
    /\ \A f \in Files : (diskVal[f] = qObservedDisk[f] /\ diskExists[f] = qObservedExists[f])

HandleQueryGateAccepts ==
    IF qKind = "symbol" THEN
        /\ qSnapEpoch = epoch
        /\ SymbolsValid(qProof)
    ELSE
        ReadProofValid(qProof)

-----------------------------------------------------------------------------
\* Actions

DispatchQuery(kind, f) ==
    /\ qState = "Idle"
    /\ kind \in QueryKinds
    /\ qState'            = "Running"
    /\ qKind'             = kind
    /\ qTargetFile'       = f
    /\ qSnapEpoch'        = epoch
    /\ qSnapEditGen'      = editGen
    /\ qSnapDiskGen'      = diskGen
    /\ qSnapOverride'     = override
    /\ qSnapBuffers'      = buffers
    /\ qDiskValidated'    = FALSE
    /\ qValidatedEditGen' = 0
    /\ qRevalidations'    = 0
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal,
                   epoch, editGen, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qObservedDisk, qObservedExists, qObservedCfg, qProof, staleDelivery>>

WorkerFinishQuery ==
    /\ qState = "Running"
    /\ IF qKind = "symbol" THEN
           /\ qObservedDisk'     = wsFileHash
           /\ qObservedExists'   = wsFilePresent
           /\ qObservedCfg'      = configVal
           /\ qProof'            = [NoProof EXCEPT
                                        !.kind        = "symbol",
                                        !.catalogVer  = wsCatalogVer,
                                        !.configEvent = wsConfigEvent,
                                        !.recEvent    = wsRecEvent,
                                        !.files       = {f \in Files : wsFilePresent[f] /\ ~wsFileInvalid[f]},
                                        !.symRevs     = wsFileRev]
           /\ qState'            = "ResultReady"
           /\ UNCHANGED <<qDiskValidated, qValidatedEditGen>>
       ELSE IF qKind = "render" THEN
           IF ~(\A f \in Files : qSnapBuffers[f].open => (diskExists[f] /\ diskVal[f] = qSnapBuffers[f].val)) THEN
               \* renderInputsSaved preflight fails -> reject cleanly!
               /\ qState' = "Rejected"
               /\ UNCHANGED <<qObservedDisk, qObservedExists, qObservedCfg, qProof, qDiskValidated, qValidatedEditGen>>
           ELSE
               /\ qObservedDisk'     = diskVal
               /\ qObservedExists'   = diskExists
               /\ qObservedCfg'      = configVal
               /\ qProof'            = [NoProof EXCEPT
                                            !.kind        = "render",
                                            !.override    = qSnapOverride,
                                            !.configEvent = sConfigEvent,
                                            !.diskGen     = qSnapDiskGen,
                                            !.openedRevs  = [f \in Files |-> qSnapBuffers[f].rev],
                                            !.buffers     = qSnapBuffers]
               \* Transition to off-loop diskValid check before sending to event loop!
               /\ qState'            = "RenderRevalidating"
               /\ qDiskValidated'    = FALSE
               /\ qValidatedEditGen' = qSnapEditGen
       ELSE IF qKind = "hover" THEN
           /\ qObservedDisk'     = [f \in Files |-> IF qSnapBuffers[f].open THEN qSnapBuffers[f].val ELSE diskVal[f]]
           /\ qObservedExists'   = [f \in Files |-> qSnapBuffers[f].open \/ diskExists[f]]
           /\ qObservedCfg'      = configVal
           /\ qProof'            = [NoProof EXCEPT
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
           /\ qState'            = "ResultReady"
           /\ UNCHANGED <<qDiskValidated, qValidatedEditGen>>
       ELSE IF qKind \in {"references", "rename"} /\ ~(wsScopeComp /\ sRecEvent = wsRecEvent) THEN
           \* Incomplete scope refused with INDEX_INCOMPLETE!
           /\ qState' = "Rejected"
           /\ UNCHANGED <<qObservedDisk, qObservedExists, qObservedCfg, qProof, qDiskValidated, qValidatedEditGen>>
       ELSE
           /\ qObservedDisk'     = [f \in Files |-> IF f = qTargetFile /\ qSnapBuffers[f].open THEN qSnapBuffers[f].val ELSE wsFileHash[f]]
           /\ qObservedExists'   = wsFilePresent
           /\ qObservedCfg'      = configVal
           /\ qProof'            = [NoProof EXCEPT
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
           /\ qState'            = "ResultReady"
           /\ UNCHANGED <<qDiskValidated, qValidatedEditGen>>
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal,
                   epoch, editGen, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qKind, qTargetFile, qSnapEpoch, qSnapEditGen, qSnapDiskGen, qSnapOverride, qSnapBuffers,
                   qRevalidations, staleDelivery>>

\* Off-loop background goroutine executes proof.diskValid(ctx, qSnapBuffers) (Defect 7!)
RenderOffLoopRevalidate ==
    /\ qState = "RenderRevalidating"
    /\ qKind = "render"
    /\ IF RenderDiskValid(qSnapBuffers) THEN
           /\ qDiskValidated' = TRUE
           /\ qState'         = "ResultReady"
       ELSE
           /\ qDiskValidated' = FALSE
           /\ qState'         = "Rejected"
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal,
                   epoch, editGen, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qKind, qTargetFile, qSnapEpoch, qSnapEditGen, qSnapDiskGen, qSnapOverride, qSnapBuffers,
                   qObservedDisk, qObservedExists, qObservedCfg, qProof, qValidatedEditGen, qRevalidations, staleDelivery>>

EventLoopHandleQueryResult ==
    /\ qState = "ResultReady"
    /\ IF qKind = "render" THEN
           IF ~RenderStateValid(qProof) THEN
               /\ qState' = "Rejected"
               /\ UNCHANGED <<qSnapBuffers, qValidatedEditGen, qRevalidations, staleDelivery>>
           ELSE IF (~qDiskValidated \/ qValidatedEditGen # editGen) THEN
               IF qRevalidations >= 2 THEN
                   /\ qState' = "Rejected"
                   /\ UNCHANGED <<qSnapBuffers, qValidatedEditGen, qRevalidations, staleDelivery>>
               ELSE
                   \* Offload fresh diskValid to background goroutine without blocking main loop!
                   /\ qSnapBuffers'      = buffers
                   /\ qValidatedEditGen' = editGen
                   /\ qRevalidations'    = qRevalidations + 1
                   /\ qState'            = "RenderRevalidating"
                   /\ UNCHANGED staleDelivery
           ELSE
               /\ qState' = "Delivered"
               /\ staleDelivery' = [staleDelivery EXCEPT !.render = (staleDelivery.render \/ (\E f \in Files : qObservedDisk[f] # diskVal[f]))]
               /\ UNCHANGED <<qSnapBuffers, qValidatedEditGen, qRevalidations>>
       ELSE IF HandleQueryGateAccepts THEN
           /\ qState' = "Delivered"
           /\ LET wsStale ==
                      \/ (qKind \in {"references", "rename", "definition"} /\ \E f \in Files : qObservedDisk[f] # NotifiedTruthVal(f))
                      \/ (qKind = "symbol" /\ \E f \in qProof.files : qObservedDisk[f] # NotifiedTruthVal(f))
                  hoverStale ==
                      /\ qKind = "hover"
                      /\ qObservedDisk[qTargetFile] # NotifiedTruthVal(qTargetFile)
              IN staleDelivery' = [ws |-> staleDelivery.ws \/ wsStale, hover |-> staleDelivery.hover \/ hoverStale, render |-> staleDelivery.render]
           /\ UNCHANGED <<qSnapBuffers, qValidatedEditGen, qRevalidations>>
       ELSE
           /\ qState' = "Rejected"
           /\ UNCHANGED <<qSnapBuffers, qValidatedEditGen, qRevalidations, staleDelivery>>
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal,
                   epoch, editGen, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qKind, qTargetFile, qSnapEpoch, qSnapEditGen, qSnapDiskGen, qSnapOverride,
                   qObservedDisk, qObservedExists, qObservedCfg, qProof, qDiskValidated>>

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
    /\ UNCHANGED <<diskExists, configVal, editGen, override, buffers, resetPend,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapEditGen, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof,
                   qDiskValidated, qValidatedEditGen, qRevalidations, staleDelivery>>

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
    /\ UNCHANGED <<diskExists, configVal, editGen, override, buffers, reconcilePend, resetPend,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen,
                   wsFileHash, wsFileRev, wsFilePresent,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapEditGen, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof,
                   qDiskValidated, qValidatedEditGen, qRevalidations, staleDelivery>>

\* Silent disk mutation to closed chart file WHILE render is running (before off-loop Revalidate)!
DiskChangeSilentDuringRender(f, newVal) ==
    /\ qState \in {"Running", "RenderRevalidating"}
    /\ qKind = "render"
    /\ ~buffers[f].open
    /\ diskVal[f] # newVal
    /\ diskVal' = [diskVal EXCEPT ![f] = newVal]
    /\ UNCHANGED <<notifiedDisk, diskExists, configVal,
                   epoch, editGen, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapEditGen, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof,
                   qDiskValidated, qValidatedEditGen, qRevalidations, staleDelivery>>

ClientEditBuffer(f, newVal) ==
    /\ epoch < MaxGen
    /\ editGen < MaxGen
    /\ (~buffers[f].open \/ buffers[f].val # newVal)
    /\ buffers'       = [buffers EXCEPT ![f] = [open |-> TRUE, rev |-> buffers[f].rev + 1, val |-> newVal]]
    /\ epoch'         = epoch + 1
    /\ editGen'       = editGen + 1
    /\ debounceArmed' = TRUE
    /\ wsFileInvalid' = [wsFileInvalid EXCEPT ![f] = TRUE]
    /\ wsScopeComp'   = FALSE
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal, diskGen, override, reconcilePend, resetPend,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen,
                   wsFileHash, wsFileRev, wsFilePresent,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapEditGen, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof,
                   qDiskValidated, qValidatedEditGen, qRevalidations, staleDelivery>>

ClientChangeOverride ==
    /\ epoch < MaxGen
    /\ editGen < MaxGen
    /\ LET newOv == IF override = "auto" THEN "3.5.0" ELSE "auto"
       IN /\ override'      = newOv
          /\ resetPend'     = TRUE
          /\ epoch'         = epoch + 1
          /\ editGen'       = editGen + 1
          /\ debounceArmed' = TRUE
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal, diskGen, buffers, reconcilePend,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapEditGen, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof,
                   qDiskValidated, qValidatedEditGen, qRevalidations, staleDelivery>>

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
    /\ UNCHANGED <<diskVal, diskExists, configVal, epoch, editGen, diskGen, override, buffers, sConfigEvent, sRecEvent,
                   qState, qKind, qTargetFile, qSnapEpoch, qSnapEditGen, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, qProof,
                   qDiskValidated, qValidatedEditGen, qRevalidations, staleDelivery>>

ResetQuery ==
    /\ qState \in {"Delivered", "Rejected"}
    /\ qState'            = "Idle"
    /\ qProof'            = NoProof
    /\ qDiskValidated'    = FALSE
    /\ qValidatedEditGen' = 0
    /\ qRevalidations'    = 0
    /\ UNCHANGED <<diskVal, notifiedDisk, diskExists, configVal,
                   epoch, editGen, diskGen, override, buffers, reconcilePend, resetPend, debounceArmed,
                   wsCatalogVer, wsConfigEvent, sConfigEvent, wsRecEvent, sRecEvent, wsScopeGen, wsScopeComp,
                   wsFileHash, wsFileRev, wsFilePresent, wsFileInvalid,
                   qKind, qTargetFile, qSnapEpoch, qSnapEditGen, qSnapDiskGen, qSnapOverride,
                   qSnapBuffers, qObservedDisk, qObservedExists, qObservedCfg, staleDelivery>>

Next ==
    \/ \E k \in QueryKinds, f \in Files : DispatchQuery(k, f)
    \/ WorkerFinishQuery
    \/ RenderOffLoopRevalidate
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
\* SAFETY INVARIANTS

NoStaleWorkspaceQueryDelivered == ~staleDelivery.ws
NoStaleHoverDelivered          == ~staleDelivery.hover
NoStaleRenderDelivered         == ~staleDelivery.render

=============================================================================
