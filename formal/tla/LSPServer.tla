----------------------------- MODULE LSPServer ------------------------------
(*
 * Faithful TLA+ model of internal/lsp/server.go & internal/lsp/analyze_runner.go.
 *
 * @go: internal/lsp/server.go:33-1107
 *   - Server.Run event loop, acceptBuffer, refuseBuffer (monotonic revisions across
 *     multi-change refusal, Documents.Open ErrLimit, background BeginRead advancing
 *     Documents.serial, didClose, and didOpen via s.maxRev + Documents.serial sync)
 *   - Server.publish diagnostic lattice & hasInput stamping
 *   - Server.startAnalysis dual-track spawn & handleAnalysisResult (ALL URIs updated)
 *   - Split foreground request slot release: WorkerReleaseSlot (worker defer `<-slots`
 *     before sending on s.queries, server.go:1092) vs FinishReq (main-loop
 *     handleQueryResult, server.go:546)
 *   - Finite-op terminal QuiescentStutter so TLC runs with deadlock checking ENABLED.
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    URIs,           \* e.g. {"u1", "u2"}
    MaxClientOps,   \* Finite bound on client operations (at least 4 so didOpen->refuse->didClose->didOpen is reachable)
    MaxReadSlots,   \* Bounded foreground read slots
    MaxEditSlots    \* Bounded foreground heavy/edit slots

Contents == {"clean", "domErr", "partial", "oversize"}

DocDiagsFor(c) ==
    IF c = "oversize" THEN "budget"
    ELSE IF c = "partial" THEN "syntax"
    ELSE "ok"

WSDiagsFor(c) ==
    IF c = "oversize" THEN "budget"
    ELSE IF c = "partial" THEN "syntax+domErr"
    ELSE IF c = "domErr" THEN "domErr"
    ELSE "ok"

FileOKFor(c) == (c \in {"clean", "domErr", "partial"})

VARIABLES
    diskContent,    \* [URIs -> {"clean", "domErr", "partial"}]
    clientOps,      \* Nat (0..MaxClientOps)

    \* Documents store single monotonic serial counter (matches k8s-crd-toolkit Documents.serial)
    docsSerial,     \* Nat
    docsOpen,       \* [URIs -> [present: BOOLEAN, rev: Nat]]
    maxRev,         \* Server.maxRev
    lastAssignedRev,\* [URIs -> Nat] (cross-lifetime high-water mark per URI)

    \* Server main loop state
    epoch,
    rootOwned,
    buffers,        \* [URIs -> [open: BOOLEAN, version: Nat, rev: Nat, content: Contents, unavailable: BOOLEAN]]
    active,
    pending,
    docAct,
    docPd,
    debounceArmed,

    \* Diagnostic publication tracking
    published,
    docPublished,

    \* Background workers
    docWorker,
    wsWorker,

    \* Foreground query slots & pending requests (split worker slot release vs main-loop delivery)
    readSlotsUsed,
    editSlotsUsed,
    inFlightReqs,

    \* Safety latches (non-vacuous)
    downgradedWS,
    revRegressed

ReqIds == {"r1", "r2"}

vars == <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
          epoch, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
          published, docPublished, docWorker, wsWorker,
          readSlotsUsed, editSlotsUsed, inFlightReqs,
          downgradedWS, revRegressed>>

EmptyBuf    == [open |-> FALSE, version |-> 0, rev |-> 0, content |-> "clean", unavailable |-> FALSE]
EmptyPub    == [present |-> FALSE, diags |-> "none", scope |-> "none", ver |-> 0, hasVer |-> FALSE, hasInput |-> FALSE, rev |-> 0]
EmptyDocPub == [present |-> FALSE, diags |-> "none", ver |-> 0]
IdleDocW    == [running |-> FALSE, epoch |-> 0, snapBufs |-> [u \in URIs |-> EmptyBuf], snapRootOwned |-> TRUE]
IdleWSW     == [running |-> FALSE, epoch |-> 0, snapBufs |-> [u \in URIs |-> EmptyBuf],
                snapDisk |-> [u \in URIs |-> "clean"], snapRootOwned |-> TRUE, more |-> FALSE, beginReadDone |-> FALSE]
IdleReq     == [state |-> "Idle", lane |-> "read", slotHeld |-> FALSE, cancelled |-> FALSE]

Init ==
    /\ diskContent = [u \in URIs |-> "domErr"]
    /\ clientOps = 0
    /\ docsSerial = 0
    /\ docsOpen = [u \in URIs |-> [present |-> FALSE, rev |-> 0]]
    /\ maxRev = 0
    /\ lastAssignedRev = [u \in URIs |-> 0]
    /\ epoch = 1
    /\ rootOwned = TRUE
    /\ buffers = [u \in URIs |-> EmptyBuf]
    /\ active = FALSE
    /\ pending = TRUE
    /\ docAct = FALSE
    /\ docPd = TRUE
    /\ debounceArmed = TRUE
    /\ published = [u \in URIs |-> EmptyPub]
    /\ docPublished = [u \in URIs |-> EmptyDocPub]
    /\ docWorker = IdleDocW
    /\ wsWorker = IdleWSW
    /\ readSlotsUsed = 0
    /\ editSlotsUsed = 0
    /\ inFlightReqs = [r \in ReqIds |-> IdleReq]
    /\ downgradedWS = FALSE
    /\ revRegressed = FALSE

PublishEntry(cur, diags, scope, hasVer, ver, wsFileOK, wsFileRev) ==
    LET hasIn == /\ scope = "workspace"
                 /\ cur.open
                 /\ ~cur.unavailable
                 /\ wsFileOK
                 /\ (wsFileRev = cur.rev)
    IN [present  |-> TRUE,
        diags    |-> diags,
        scope    |-> scope,
        ver      |-> ver,
        hasVer   |-> hasVer,
        hasInput |-> hasIn,
        rev      |-> IF hasIn THEN cur.rev ELSE 0]

-----------------------------------------------------------------------------
\* Client LSP Actions (bounded by MaxClientOps)

\* Client didOpen or didChange when Documents.Open / Change succeeds (including oversize refuseBuffer where Open("") succeeds).
ClientOpenOrChange(u, c) ==
    /\ clientOps < MaxClientOps
    /\ LET old    == buffers[u]
           newVer == old.version + 1
           floor  == IF old.rev > maxRev THEN old.rev ELSE maxRev
           newRev == IF docsSerial + 1 > floor THEN docsSerial + 1 ELSE floor + 1
       IN IF c = "oversize" THEN
              \* refuseBuffer (server.go:415-447): Closes uri, opens "" and loops Change until > floor, closes "".
              LET nb    == [open |-> TRUE, version |-> newVer, rev |-> newRev, content |-> "oversize", unavailable |-> TRUE]
                  bufs1 == [buffers EXCEPT ![u] = nb]
              IN /\ clientOps'       = clientOps + 1
                 /\ docsSerial'      = newRev
                 /\ docsOpen'        = [docsOpen EXCEPT ![u] = [present |-> FALSE, rev |-> 0]]
                 /\ maxRev'          = IF newRev > maxRev THEN newRev ELSE maxRev
                 /\ lastAssignedRev' = [lastAssignedRev EXCEPT ![u] = newRev]
                 /\ buffers'         = bufs1
                 /\ epoch'           = epoch + 1
                 /\ docPd'           = TRUE
                 /\ pending'         = TRUE
                 /\ debounceArmed'   = TRUE
                 /\ published'       = IF rootOwned
                                       THEN [published EXCEPT ![u] = PublishEntry(nb, "budget", "workspace", TRUE, newVer, FALSE, 0)]
                                       ELSE published
                 /\ revRegressed'    = (revRegressed \/ (newRev <= lastAssignedRev[u]))
                 /\ UNCHANGED <<diskContent, rootOwned, active, docAct,
                                docPublished, docWorker, wsWorker,
                                readSlotsUsed, editSlotsUsed, inFlightReqs, downgradedWS>>
          ELSE
              \* acceptBuffer (server.go:373-389): floor = max(old.rev, s.maxRev), loops Change until > floor.
              LET nb == [open |-> TRUE, version |-> newVer, rev |-> newRev, content |-> c, unavailable |-> FALSE]
              IN /\ clientOps'       = clientOps + 1
                 /\ docsSerial'      = newRev
                 /\ docsOpen'        = [docsOpen EXCEPT ![u] = [present |-> TRUE, rev |-> newRev]]
                 /\ maxRev'          = IF newRev > maxRev THEN newRev ELSE maxRev
                 /\ lastAssignedRev' = [lastAssignedRev EXCEPT ![u] = newRev]
                 /\ buffers'         = [buffers EXCEPT ![u] = nb]
                 /\ epoch'           = epoch + 1
                 /\ docPd'           = TRUE
                 /\ pending'         = TRUE
                 /\ debounceArmed'   = TRUE
                 /\ revRegressed'    = (revRegressed \/ (newRev <= lastAssignedRev[u]))
                 /\ UNCHANGED <<diskContent, rootOwned, active, docAct,
                                published, docPublished, docWorker, wsWorker,
                                readSlotsUsed, editSlotsUsed, inFlightReqs, downgradedWS>>

\* Models Documents.Open returning ErrLimit inside acceptBuffer/refuseBuffer (server.go:419, 863):
\* docsSerial does NOT advance, while refuseBuffer assigns rev = floor + 1 and updates s.maxRev = rev.
\* Subsequent acceptBuffer after close/reopen must still advance docsSerial > maxRev without regression!
ClientRefuseDocsErrLimit(u) ==
    /\ clientOps < MaxClientOps
    /\ LET old    == buffers[u]
           newVer == old.version + 1
           floor  == IF old.rev > maxRev THEN old.rev ELSE maxRev
           newRev == floor + 1
           nb     == [open |-> TRUE, version |-> newVer, rev |-> newRev, content |-> "oversize", unavailable |-> TRUE]
       IN /\ clientOps'       = clientOps + 1
          /\ docsOpen'        = [docsOpen EXCEPT ![u] = [present |-> FALSE, rev |-> 0]]
          /\ maxRev'          = IF newRev > maxRev THEN newRev ELSE maxRev
          /\ lastAssignedRev' = [lastAssignedRev EXCEPT ![u] = newRev]
          /\ buffers'         = [buffers EXCEPT ![u] = nb]
          /\ epoch'           = epoch + 1
          /\ docPd'           = TRUE
          /\ pending'         = TRUE
          /\ debounceArmed'   = TRUE
          /\ published'       = IF rootOwned
                                THEN [published EXCEPT ![u] = PublishEntry(nb, "budget", "workspace", TRUE, newVer, FALSE, 0)]
                                ELSE published
          /\ revRegressed'    = (revRegressed \/ (newRev <= lastAssignedRev[u]))
          /\ UNCHANGED <<diskContent, docsSerial, rootOwned, active, docAct,
                         docPublished, docWorker, wsWorker,
                         readSlotsUsed, editSlotsUsed, inFlightReqs, downgradedWS>>

ClientClose(u) ==
    /\ clientOps < MaxClientOps
    /\ buffers[u].open
    /\ LET bufs1 == [buffers EXCEPT ![u] = EmptyBuf]
       IN /\ clientOps'     = clientOps + 1
          /\ docsOpen'      = [docsOpen EXCEPT ![u] = [present |-> FALSE, rev |-> 0]]
          /\ buffers'       = bufs1
          /\ docPublished'  = [docPublished EXCEPT ![u] = EmptyDocPub]
          /\ published'     = IF rootOwned
                              THEN [published EXCEPT ![u] = PublishEntry(EmptyBuf, "empty", "document", FALSE, 0, FALSE, 0)]
                              ELSE [published EXCEPT ![u] = EmptyPub]
          /\ epoch'         = epoch + 1
          /\ docPd'         = TRUE
          /\ pending'       = TRUE
          /\ debounceArmed' = TRUE
          /\ UNCHANGED <<diskContent, docsSerial, maxRev, lastAssignedRev, rootOwned, active, docAct,
                         docWorker, wsWorker, readSlotsUsed, editSlotsUsed, inFlightReqs,
                         downgradedWS, revRegressed>>

ClientToggleRoot ==
    /\ clientOps < MaxClientOps
    /\ LET nextOwned == ~rootOwned
           cleared   == IF ~nextOwned
                        THEN [u \in URIs |-> EmptyPub]
                        ELSE published
       IN /\ clientOps'     = clientOps + 1
          /\ rootOwned'     = nextOwned
          /\ published'     = cleared
          /\ epoch'         = epoch + 1
          /\ docPd'         = TRUE
          /\ pending'       = TRUE
          /\ debounceArmed' = TRUE
          /\ UNCHANGED <<diskContent, docsSerial, docsOpen, maxRev, lastAssignedRev, buffers, active, docAct,
                         docPublished, docWorker, wsWorker,
                         readSlotsUsed, editSlotsUsed, inFlightReqs,
                         downgradedWS, revRegressed>>

-----------------------------------------------------------------------------
\* Debounce Timer & Dual-Track Background Spawning

DebounceFireStartAnalysis ==
    /\ debounceArmed
    /\ debounceArmed' = FALSE
    /\ LET spawnDoc == docPd /\ ~docAct
           spawnWS  == pending /\ ~active
       IN /\ docPd'    = IF spawnDoc THEN FALSE ELSE docPd
          /\ docAct'   = IF spawnDoc THEN TRUE ELSE docAct
          /\ docWorker'= IF spawnDoc
                         THEN [running |-> TRUE, epoch |-> epoch, snapBufs |-> buffers, snapRootOwned |-> rootOwned]
                         ELSE docWorker
          /\ pending'  = IF spawnWS THEN FALSE ELSE pending
          /\ active'   = IF spawnWS THEN TRUE ELSE active
          /\ wsWorker' = IF spawnWS
                         THEN [running |-> TRUE, epoch |-> epoch, snapBufs |-> buffers,
                               snapDisk |-> diskContent, snapRootOwned |-> rootOwned, more |-> FALSE, beginReadDone |-> FALSE]
                         ELSE wsWorker
    /\ UNCHANGED <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
                   epoch, rootOwned, buffers, published, docPublished,
                   readSlotsUsed, editSlotsUsed, inFlightReqs,
                   downgradedWS, revRegressed>>

\* Background workspace worker calls Documents.BeginRead on a closed URI, advancing docsSerial
\* concurrently with the LSP event loop (index_coord.go:848).
WSWorkerBeginRead(u) ==
    /\ wsWorker.running
    /\ wsWorker.snapRootOwned
    /\ ~wsWorker.beginReadDone
    /\ ~docsOpen[u].present
    /\ docsSerial' = docsSerial + 1
    /\ wsWorker'   = [wsWorker EXCEPT !.beginReadDone = TRUE]
    /\ UNCHANGED <<diskContent, clientOps, docsOpen, maxRev, lastAssignedRev,
                   epoch, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
                   published, docPublished, docWorker,
                   readSlotsUsed, editSlotsUsed, inFlightReqs,
                   downgradedWS, revRegressed>>

\* document-background finishes and delivers to Server.handleAnalysisResult across ALL u \in URIs
DocWorkerDeliver ==
    /\ docWorker.running
    /\ docAct'    = FALSE
    /\ docWorker' = IdleDocW
    /\ LET rearm == (pending /\ ~active) \/ docPd
       IN /\ debounceArmed' = (debounceArmed \/ rearm)
          /\ IF docWorker.epoch # epoch THEN
                 UNCHANGED <<published, docPublished, downgradedWS>>
             ELSE
                 LET WillPub(u) ==
                         LET sb       == docWorker.snapBufs[u]
                             cur      == buffers[u]
                             stronger == published[u]
                             prev     == docPublished[u]
                             newD     == DocDiagsFor(sb.content)
                             suppr    == cur.open /\ stronger.hasInput /\ (stronger.rev = cur.rev)
                             samePrev == prev.present /\ (prev.diags = newD) /\ (prev.ver = sb.version)
                         IN docWorker.snapRootOwned /\ sb.open /\ (~samePrev) /\ (~suppr)
                     DidDown(u) ==
                         LET sb       == docWorker.snapBufs[u]
                             stronger == published[u]
                             newD     == DocDiagsFor(sb.content)
                         IN /\ WillPub(u)
                            /\ stronger.present
                            /\ stronger.scope = "workspace"
                            /\ stronger.hasVer /\ (stronger.ver = sb.version)
                            /\ (stronger.diags # newD)
                 IN /\ published' = [u \in URIs |->
                                        IF WillPub(u)
                                        THEN PublishEntry(buffers[u], DocDiagsFor(docWorker.snapBufs[u].content), "document", TRUE, docWorker.snapBufs[u].version, FALSE, 0)
                                        ELSE published[u]]
                    /\ docPublished' = [u \in URIs |->
                                           IF ~docWorker.snapRootOwned \/ ~docWorker.snapBufs[u].open
                                           THEN EmptyDocPub
                                           ELSE [present |-> TRUE, diags |-> DocDiagsFor(docWorker.snapBufs[u].content), ver |-> docWorker.snapBufs[u].version]]
                    /\ downgradedWS' = (downgradedWS \/ (\E u \in URIs : DidDown(u)))
    /\ UNCHANGED <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
                   epoch, rootOwned, buffers, active, pending, docPd, wsWorker,
                   readSlotsUsed, editSlotsUsed, inFlightReqs, revRegressed>>

\* workspace-background finishes and delivers to Server.handleAnalysisResult across ALL u \in URIs
WSWorkerDeliver ==
    /\ wsWorker.running
    /\ active'   = FALSE
    /\ wsWorker' = IdleWSW
    /\ IF wsWorker.epoch # epoch THEN
           /\ pending'       = TRUE
           /\ debounceArmed' = TRUE
           /\ UNCHANGED <<published, docPublished, downgradedWS>>
       ELSE
           /\ LET rearm == pending \/ (docPd /\ ~docAct)
              IN debounceArmed' = (debounceArmed \/ rearm)
           /\ published' = IF ~wsWorker.snapRootOwned THEN published
                           ELSE [u \in URIs |->
                                    LET sb  == wsWorker.snapBufs[u]
                                        cur == buffers[u]
                                    IN IF sb.open THEN
                                           PublishEntry(cur, WSDiagsFor(sb.content), "workspace", cur.open, cur.version, FileOKFor(sb.content), sb.rev)
                                       ELSE
                                           PublishEntry(cur, WSDiagsFor(wsWorker.snapDisk[u]), "workspace", cur.open, cur.version, FileOKFor(wsWorker.snapDisk[u]), 0)]
           /\ UNCHANGED <<pending, docPublished, downgradedWS>>
    /\ UNCHANGED <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
                   epoch, rootOwned, buffers, docAct, docPd, docWorker,
                   readSlotsUsed, editSlotsUsed, inFlightReqs, revRegressed>>

-----------------------------------------------------------------------------
\* Foreground Request Admission, Cancellation, Worker Slot Release & Delivery
\* Matches server.go:1044-1107 and server.go:546-590!

DispatchReq(r, lane) ==
    /\ clientOps < MaxClientOps
    /\ inFlightReqs[r].state = "Idle"
    /\ IF lane = "read" THEN readSlotsUsed < MaxReadSlots ELSE editSlotsUsed < MaxEditSlots
    /\ clientOps'     = clientOps + 1
    /\ inFlightReqs'  = [inFlightReqs EXCEPT ![r] = [state |-> "Running", lane |-> lane, slotHeld |-> TRUE, cancelled |-> FALSE]]
    /\ readSlotsUsed' = readSlotsUsed + (IF lane = "read" THEN 1 ELSE 0)
    /\ editSlotsUsed' = editSlotsUsed + (IF lane = "edit" THEN 1 ELSE 0)
    /\ UNCHANGED <<diskContent, docsSerial, docsOpen, maxRev, lastAssignedRev,
                   epoch, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
                   published, docPublished, docWorker, wsWorker,
                   downgradedWS, revRegressed>>

\* $/cancelRequest (server.go:1044-1055): cancels ctx and deletes from s.requests;
\* does NOT release <-slots (worker goroutine releases <-slots asynchronously in defer!).
CancelReq(r) ==
    /\ inFlightReqs[r].state \in {"Running", "ResultQueued"}
    /\ ~inFlightReqs[r].cancelled
    /\ inFlightReqs' = [inFlightReqs EXCEPT ![r].cancelled = TRUE]
    /\ UNCHANGED <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
                   epoch, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
                   published, docPublished, docWorker, wsWorker,
                   readSlotsUsed, editSlotsUsed, downgradedWS, revRegressed>>

\* Worker goroutine defer (server.go:1091-1097): releases <-slots BEFORE sending queryResult on s.queries!
WorkerReleaseSlot(r) ==
    /\ inFlightReqs[r].state = "Running"
    /\ inFlightReqs[r].slotHeld
    /\ LET lane == inFlightReqs[r].lane
       IN /\ inFlightReqs'  = [inFlightReqs EXCEPT ![r] = [@ EXCEPT !.state = "ResultQueued", !.slotHeld = FALSE]]
          /\ readSlotsUsed' = readSlotsUsed - (IF lane = "read" THEN 1 ELSE 0)
          /\ editSlotsUsed' = editSlotsUsed - (IF lane = "edit" THEN 1 ELSE 0)
    /\ UNCHANGED <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
                   epoch, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
                   published, docPublished, docWorker, wsWorker,
                   downgradedWS, revRegressed>>

\* Main event loop receives q := <-s.queries and calls handleQueryResult(q) (server.go:546-590).
FinishReq(r) ==
    /\ inFlightReqs[r].state = "ResultQueued"
    /\ inFlightReqs' = [inFlightReqs EXCEPT ![r] = IdleReq]
    /\ UNCHANGED <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
                   epoch, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
                   published, docPublished, docWorker, wsWorker,
                   readSlotsUsed, editSlotsUsed, downgradedWS, revRegressed>>

Quiescent ==
    /\ ~active /\ ~pending /\ ~docAct /\ ~docPd /\ ~debounceArmed
    /\ \A r \in ReqIds : inFlightReqs[r].state = "Idle"

\* Explicit finite-operation terminal stutter so TLC runs with deadlock checking ENABLED
QuiescentStutter ==
    /\ clientOps = MaxClientOps
    /\ Quiescent
    /\ UNCHANGED vars

Next ==
    \/ \E u \in URIs, c \in Contents : ClientOpenOrChange(u, c)
    \/ \E u \in URIs : ClientRefuseDocsErrLimit(u)
    \/ \E u \in URIs : ClientClose(u)
    \/ ClientToggleRoot
    \/ DebounceFireStartAnalysis
    \/ \E u \in URIs : WSWorkerBeginRead(u)
    \/ DocWorkerDeliver
    \/ WSWorkerDeliver
    \/ \E r \in ReqIds, l \in {"read", "edit"} : DispatchReq(r, l)
    \/ \E r \in ReqIds : CancelReq(r)
    \/ \E r \in ReqIds : WorkerReleaseSlot(r)
    \/ \E r \in ReqIds : FinishReq(r)
    \/ QuiescentStutter

Fairness ==
    /\ WF_vars(DebounceFireStartAnalysis)
    /\ WF_vars(DocWorkerDeliver)
    /\ WF_vars(WSWorkerDeliver)
    /\ \A r \in ReqIds : WF_vars(WorkerReleaseSlot(r))
    /\ \A r \in ReqIds : WF_vars(FinishReq(r))

\* CI action constraint (used in LSPServer.cfg, NOT in trace validation):
\* Keeps MaxClientOps = 4 exhaustive BFS + temporal liveness fast while preserving
\* full reachability of:
\*   - 4-op didOpen -> refuse (normal & ErrLimit) -> didClose -> didOpen on u1
\*   - unavailable -> full-replacement didChange recovery on u1
\*   - 2-URI concurrent workspace-first vs document-second non-downgrade (u1 & u2)
\*   - background WSWorkerBeginRead advancing docsSerial
\*   - root removal NoGhostDiagnosticWhenUnowned (both before and after opening a buffer)
\*   - foreground read/edit dispatch -> cancel -> WorkerReleaseSlot -> FinishReq
CIActionConstraint ==
    \/ clientOps' = clientOps
    \/ ( /\ (\A u \in URIs : (buffers'[u].open /\ buffers[u].open /\ buffers'[u] # buffers[u]) =>
                (buffers'[u].content # buffers[u].content))
         /\ (buffers'["u2"] # buffers["u2"] =>
                ~buffers["u2"].open /\ buffers'["u2"].open /\ buffers'["u2"].content = "partial" /\ ~buffers'["u2"].unavailable /\ clientOps = 0)
         /\ (buffers'["u1"] # buffers["u1"] =>
                \/ (~buffers["u1"].open /\ buffers'["u1"].open /\ buffers'["u1"].content \in {"clean", "partial"} /\ ~buffers'["u1"].unavailable)
                \/ (buffers["u1"].open /\ ~buffers["u1"].unavailable /\ buffers'["u1"].open /\ buffers'["u1"].unavailable)
                \/ (buffers["u1"].open /\ buffers["u1"].unavailable /\ buffers'["u1"].open /\ ~buffers'["u1"].unavailable /\ buffers'["u1"].content = "clean")
                \/ (buffers["u1"].open /\ ~buffers'["u1"].open))
         /\ (rootOwned' # rootOwned => rootOwned /\ clientOps \in {0, 1})
         /\ (inFlightReqs'["r1"] # inFlightReqs["r1"] => clientOps = 0)
         /\ (inFlightReqs'["r2"] # inFlightReqs["r2"] => inFlightReqs["r1"].state # "Idle" /\ inFlightReqs'["r2"].lane = "read" /\ clientOps = 1) )

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
\* SAFETY INVARIANTS

SlotsInBounds ==
    /\ readSlotsUsed \in 0..MaxReadSlots
    /\ editSlotsUsed \in 0..MaxEditSlots
    /\ readSlotsUsed = Cardinality({r \in ReqIds : inFlightReqs[r].slotHeld /\ inFlightReqs[r].lane = "read"})
    /\ editSlotsUsed = Cardinality({r \in ReqIds : inFlightReqs[r].slotHeld /\ inFlightReqs[r].lane = "edit"})

NoDocumentDowngradesWorkspace == ~downgradedWS

\* Non-trivial monotonicity and serial alignment across accept, refuse (normal & ErrLimit),
\* background BeginRead, close, and reopen.
BufferRevisionStrictlyMonotonic ==
    /\ ~revRegressed
    /\ \A u \in URIs :
        (buffers[u].open /\ ~buffers[u].unavailable) =>
            /\ docsOpen[u].present
            /\ buffers[u].rev = docsOpen[u].rev
            /\ buffers[u].rev <= docsSerial
    /\ \A u \in URIs : buffers[u].open => (buffers[u].rev <= maxRev)
    /\ \A u \in URIs : lastAssignedRev[u] <= maxRev

NoGhostDiagnosticWhenUnowned ==
    (~rootOwned /\ ~active /\ ~docAct /\ ~debounceArmed) =>
        \A u \in URIs : ~published[u].present

-----------------------------------------------------------------------------
\* TEMPORAL LIVENESS PROPERTIES

ExpectedDiags(u) ==
    IF ~rootOwned THEN "none"
    ELSE IF buffers[u].open THEN WSDiagsFor(buffers[u].content)
    ELSE WSDiagsFor(diskContent[u])

EventualDiagnosticConvergence ==
    []( (clientOps = MaxClientOps) =>
        <>( Quiescent /\ \A u \in URIs :
            IF ~rootOwned THEN ~published[u].present
            ELSE published[u].present /\ published[u].diags = ExpectedDiags(u) ) )

=============================================================================
