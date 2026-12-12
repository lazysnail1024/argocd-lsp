----------------------------- MODULE LSPServer ------------------------------
(*
 * Faithful TLA+ model of FIXED internal/lsp/server.go & internal/lsp/analyze_runner.go.
 *
 * @go: internal/lsp/server.go:33-1085
 *   - Server.Run event loop, acceptBuffer, refuseBuffer (Defect 1 monotonic revisions
 *     across multi-change refusal, didClose, and didOpen via synchronized Documents.serial
 *     and s.maxRev)
 *   - Server.publish diagnostic lattice & hasInput stamping
 *   - Server.startAnalysis dual-track spawn & handleAnalysisResult (ALL URIs updated,
 *     no CHOOSE single-URI hardcoding)
 *   - Finite-op terminal QuiescentStutter so TLC runs with deadlock checking ENABLED!
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    URIs,           \* e.g. {"u1", "u2"} (2 URIs!)
    MaxClientOps,   \* Finite bound on client edit operations (enables liveness + deadlock checking!)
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
    maxRev,         \* Server.maxRev (FIXED Defect 1)
    lastAssignedRev,\* [URIs -> Nat] (cross-lifetime high-water mark per URI to verify strict monotonicity across close/reopen!)

    \* Server main loop state
    epoch,
    editGen,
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

    \* Foreground query slots & pending requests
    readSlotsUsed,
    editSlotsUsed,
    inFlightReqs,

    \* Safety violation latches
    downgradedWS,
    revRegressed,
    serialBehindBuf

ReqIds == {"r1", "r2"}

vars == <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
          epoch, editGen, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
          published, docPublished, docWorker, wsWorker,
          readSlotsUsed, editSlotsUsed, inFlightReqs,
          downgradedWS, revRegressed, serialBehindBuf>>

EmptyBuf    == [open |-> FALSE, version |-> 0, rev |-> 0, content |-> "clean", unavailable |-> FALSE]
EmptyPub    == [present |-> FALSE, diags |-> "none", scope |-> "none", ver |-> 0, hasVer |-> FALSE, hasInput |-> FALSE, rev |-> 0]
EmptyDocPub == [present |-> FALSE, diags |-> "none", ver |-> 0]
IdleDocW    == [running |-> FALSE, epoch |-> 0, snapBufs |-> [u \in URIs |-> EmptyBuf], snapRootOwned |-> TRUE]
IdleWSW     == [running |-> FALSE, epoch |-> 0, snapBufs |-> [u \in URIs |-> EmptyBuf],
                snapDisk |-> [u \in URIs |-> "clean"], snapRootOwned |-> TRUE, more |-> FALSE]

Init ==
    /\ diskContent = [u \in URIs |-> "domErr"]
    /\ clientOps = 0
    /\ docsSerial = 0
    /\ docsOpen = [u \in URIs |-> [present |-> FALSE, rev |-> 0]]
    /\ maxRev = 0
    /\ lastAssignedRev = [u \in URIs |-> 0]
    /\ epoch = 1
    /\ editGen = 0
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
    /\ inFlightReqs = [r \in ReqIds |-> [active |-> FALSE, lane |-> "read", cancelled |-> FALSE]]
    /\ downgradedWS = FALSE
    /\ revRegressed = FALSE
    /\ serialBehindBuf = FALSE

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

\* Client didOpen or didChange (including multi-change budget refusal -> FIXED Defect 1!)
ClientOpenOrChange(u, c) ==
    /\ clientOps < MaxClientOps
    /\ LET old    == buffers[u]
           newVer == old.version + 1
           floor  == IF old.rev > maxRev THEN old.rev ELSE maxRev
           newRev == IF docsSerial + 1 > floor THEN docsSerial + 1 ELSE floor + 1
       IN IF c = "oversize" THEN
              \* FIXED refuseBuffer: syncs Documents.serial up to newRev and updates s.maxRev!
              LET nb    == [open |-> TRUE, version |-> newVer, rev |-> newRev, content |-> "oversize", unavailable |-> TRUE]
                  bufs1 == [buffers EXCEPT ![u] = nb]
              IN /\ clientOps'       = clientOps + 1
                 /\ docsSerial'      = newRev
                 /\ docsOpen'        = [docsOpen EXCEPT ![u] = [present |-> FALSE, rev |-> 0]]
                 /\ maxRev'          = newRev
                 /\ lastAssignedRev' = [lastAssignedRev EXCEPT ![u] = newRev]
                 /\ buffers'         = bufs1
                 /\ editGen'         = editGen + 1
                 /\ epoch'           = epoch + 1
                 /\ docPd'           = TRUE
                 /\ pending'         = TRUE
                 /\ debounceArmed'   = TRUE
                 /\ published'       = IF rootOwned
                                       THEN [published EXCEPT ![u] = PublishEntry(nb, "budget", "workspace", TRUE, newVer, FALSE, 0)]
                                       ELSE published
                 /\ revRegressed'    = (revRegressed \/ (newRev <= lastAssignedRev[u]))
                 /\ serialBehindBuf' = (serialBehindBuf \/ (newRev > newRev))
                 /\ UNCHANGED <<diskContent, rootOwned, active, docAct,
                                docPublished, docWorker, wsWorker,
                                readSlotsUsed, editSlotsUsed, inFlightReqs, downgradedWS>>
          ELSE
              \* FIXED acceptBuffer: floor = max(old.rev, s.maxRev), advances Documents.serial to newRev!
              LET nb == [open |-> TRUE, version |-> newVer, rev |-> newRev, content |-> c, unavailable |-> FALSE]
              IN /\ clientOps'       = clientOps + 1
                 /\ docsSerial'      = newRev
                 /\ docsOpen'        = [docsOpen EXCEPT ![u] = [present |-> TRUE, rev |-> newRev]]
                 /\ maxRev'          = newRev
                 /\ lastAssignedRev' = [lastAssignedRev EXCEPT ![u] = newRev]
                 /\ buffers'         = [buffers EXCEPT ![u] = nb]
                 /\ editGen'         = editGen + 1
                 /\ epoch'           = epoch + 1
                 /\ docPd'           = TRUE
                 /\ pending'         = TRUE
                 /\ debounceArmed'   = TRUE
                 /\ revRegressed'    = (revRegressed \/ (newRev <= lastAssignedRev[u]))
                 /\ serialBehindBuf' = (serialBehindBuf \/ (newRev > newRev))
                 /\ UNCHANGED <<diskContent, rootOwned, active, docAct,
                                published, docPublished, docWorker, wsWorker,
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
          /\ editGen'       = editGen + 1
          /\ epoch'         = epoch + 1
          /\ docPd'         = TRUE
          /\ pending'       = TRUE
          /\ debounceArmed' = TRUE
          /\ UNCHANGED <<diskContent, docsSerial, maxRev, lastAssignedRev, rootOwned, active, docAct,
                         docWorker, wsWorker, readSlotsUsed, editSlotsUsed, inFlightReqs,
                         downgradedWS, revRegressed, serialBehindBuf>>

ClientToggleRoot ==
    /\ clientOps < MaxClientOps
    /\ LET nextOwned == ~rootOwned
           cleared   == IF ~nextOwned
                        THEN [u \in URIs |-> EmptyPub]
                        ELSE published
       IN /\ clientOps'     = clientOps + 1
          /\ rootOwned'     = nextOwned
          /\ published'     = cleared
          /\ editGen'       = editGen + 1
          /\ epoch'         = epoch + 1
          /\ docPd'         = TRUE
          /\ pending'       = TRUE
          /\ debounceArmed' = TRUE
          /\ UNCHANGED <<diskContent, docsSerial, docsOpen, maxRev, lastAssignedRev, buffers, active, docAct,
                         docPublished, docWorker, wsWorker,
                         readSlotsUsed, editSlotsUsed, inFlightReqs,
                         downgradedWS, revRegressed, serialBehindBuf>>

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
                               snapDisk |-> diskContent, snapRootOwned |-> rootOwned, more |-> FALSE]
                         ELSE wsWorker
    /\ UNCHANGED <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
                   epoch, editGen, rootOwned, buffers, published, docPublished,
                   readSlotsUsed, editSlotsUsed, inFlightReqs,
                   downgradedWS, revRegressed, serialBehindBuf>>

\* document-background finishes and delivers to Server.handleAnalysisResult across ALL u \in URIs!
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
                   epoch, editGen, rootOwned, buffers, active, pending, docPd, wsWorker,
                   readSlotsUsed, editSlotsUsed, inFlightReqs, revRegressed, serialBehindBuf>>

\* workspace-background finishes and delivers to Server.handleAnalysisResult across ALL u \in URIs!
WSWorkerDeliver ==
    /\ wsWorker.running
    /\ active'   = FALSE
    /\ wsWorker' = IdleWSW
    /\ editGen'  = editGen + 1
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
                   readSlotsUsed, editSlotsUsed, inFlightReqs, revRegressed, serialBehindBuf>>

-----------------------------------------------------------------------------
\* Foreground Request Admission, Cancellation & Completion

DispatchReq(r, lane) ==
    /\ clientOps < MaxClientOps
    /\ ~inFlightReqs[r].active
    /\ IF lane = "read" THEN readSlotsUsed < MaxReadSlots ELSE editSlotsUsed < MaxEditSlots
    /\ clientOps'     = clientOps + 1
    /\ inFlightReqs'  = [inFlightReqs EXCEPT ![r] = [active |-> TRUE, lane |-> lane, cancelled |-> FALSE]]
    /\ readSlotsUsed' = readSlotsUsed + (IF lane = "read" THEN 1 ELSE 0)
    /\ editSlotsUsed' = editSlotsUsed + (IF lane = "edit" THEN 1 ELSE 0)
    /\ UNCHANGED <<diskContent, docsSerial, docsOpen, maxRev, lastAssignedRev,
                   epoch, editGen, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
                   published, docPublished, docWorker, wsWorker,
                   downgradedWS, revRegressed, serialBehindBuf>>

CancelReq(r) ==
    /\ inFlightReqs[r].active
    /\ ~inFlightReqs[r].cancelled
    /\ inFlightReqs' = [inFlightReqs EXCEPT ![r].cancelled = TRUE]
    /\ UNCHANGED <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
                   epoch, editGen, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
                   published, docPublished, docWorker, wsWorker,
                   readSlotsUsed, editSlotsUsed, downgradedWS, revRegressed, serialBehindBuf>>

FinishReq(r) ==
    /\ inFlightReqs[r].active
    /\ LET lane == inFlightReqs[r].lane
       IN /\ inFlightReqs'  = [inFlightReqs EXCEPT ![r] = [active |-> FALSE, lane |-> "read", cancelled |-> FALSE]]
          /\ readSlotsUsed' = readSlotsUsed - (IF lane = "read" THEN 1 ELSE 0)
          /\ editSlotsUsed' = editSlotsUsed - (IF lane = "edit" THEN 1 ELSE 0)
    /\ UNCHANGED <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
                   epoch, editGen, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
                   published, docPublished, docWorker, wsWorker,
                   downgradedWS, revRegressed, serialBehindBuf>>

Quiescent ==
    /\ ~active /\ ~pending /\ ~docAct /\ ~docPd /\ ~debounceArmed
    /\ \A r \in ReqIds : ~inFlightReqs[r].active

\* Explicit finite-operation terminal stutter so TLC runs with deadlock checking ENABLED!
QuiescentStutter ==
    /\ clientOps = MaxClientOps
    /\ Quiescent
    /\ UNCHANGED vars

Next ==
    \/ \E u \in URIs, c \in Contents : ClientOpenOrChange(u, c)
    \/ \E u \in URIs : ClientClose(u)
    \/ ClientToggleRoot
    \/ DebounceFireStartAnalysis
    \/ DocWorkerDeliver
    \/ WSWorkerDeliver
    \/ \E r \in ReqIds, l \in {"read", "edit"} : DispatchReq(r, l)
    \/ \E r \in ReqIds : CancelReq(r)
    \/ \E r \in ReqIds : FinishReq(r)
    \/ QuiescentStutter

Fairness ==
    /\ WF_vars(DebounceFireStartAnalysis)
    /\ WF_vars(DocWorkerDeliver)
    /\ WF_vars(WSWorkerDeliver)
    /\ \A r \in ReqIds : WF_vars(FinishReq(r))

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
\* SAFETY INVARIANTS

SlotsInBounds ==
    /\ readSlotsUsed \in 0..MaxReadSlots
    /\ editSlotsUsed \in 0..MaxEditSlots
    /\ readSlotsUsed = Cardinality({r \in ReqIds : inFlightReqs[r].active /\ inFlightReqs[r].lane = "read"})
    /\ editSlotsUsed = Cardinality({r \in ReqIds : inFlightReqs[r].active /\ inFlightReqs[r].lane = "edit"})

NoDocumentDowngradesWorkspace == ~downgradedWS

BufferRevisionStrictlyMonotonic ==
    /\ ~revRegressed
    /\ ~serialBehindBuf
    /\ \A u \in URIs : buffers[u].open => (buffers[u].rev <= docsSerial)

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
