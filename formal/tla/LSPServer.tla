----------------------------- MODULE LSPServer ------------------------------
(*
 * Faithful TLA+ model of internal/lsp/server.go & internal/lsp/analyze_runner.go.
 *
 * @go: internal/lsp/server.go:33-1048
 *   - Server.Run event loop (L233-281)
 *   - Server.publish diagnostic lattice & hasInput stamping (L331-350)
 *   - Server.launch / arm debounce (L353-369)
 *   - Server.refuseBuffer (L401-416)
 *   - Server.startAnalysis dual-track spawn (L425-463)
 *   - Server.handleAnalysisResult (L540-616)
 *   - Server.handleDidOpen / handleDidChange / handleDidClose (L790-915)
 *   - Server.handleWorkspaceFoldersChanged (L939-968)
 *   - Server.Shutdown / handleCancelRequest / dispatchQuery (L171-190, L985-1048)
 *
 * Models BOTH Safety invariants and Temporal Liveness (Eventual Diagnostic
 * Convergence & Request Termination) under weak fairness.
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    URIs,           \* e.g. {"u1"}
    MaxClientOps,   \* Finite bound on client edit operations (enables liveness checking!)
    MaxReadSlots,   \* Bounded foreground read slots (4 in Go; 2 in model)
    MaxEditSlots    \* Bounded foreground heavy/edit slots (1 in Go)

\* Document content states:
\*   "clean"    : complete YAML, schema OK, domain OK -> docDiags="ok", wsDiags="ok"
\*   "domErr"   : complete YAML, schema OK, cross-file domain error -> docDiags="ok", wsDiags="domErr"
\*   "partial"  : partial syntax damage (doc.Incomplete=TRUE) + valid 2nd doc with cross-file domain error!
\*                -> docDiags="syntax", wsDiags="syntax+domErr", fileOK=FALSE!
\*   "oversize" : exceeds 5 MiB / 128 MiB budget -> refuseBuffer (unavailable=TRUE)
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

\* FIXED server.go:344: hasInput is TRUE whenever file != nil && file.err == nil && !invalidated
FileOKFor(c) == (c \in {"clean", "domErr", "partial"})

VARIABLES
    \* Ground truth disk & client operation budget
    diskContent,    \* [URIs -> {"clean", "domErr", "partial"}]
    clientOps,      \* Nat (0..MaxClientOps)

    \* Documents store monotonic revision counter (mirrors shared.Documents.nextRev)
    docsNextRev,    \* Nat
    docsOpen,       \* [URIs -> [present: BOOLEAN, rev: Nat]]

    \* Server main loop state (internal/lsp/server.go:33-86)
    epoch,          \* Nat: s.epoch
    editGen,        \* Nat: s.editGeneration
    rootOwned,      \* BOOLEAN: whether URIs belong to an active workspace folder
    buffers,        \* [URIs -> [open: BOOLEAN, version: Nat, rev: Nat, content: Contents, unavailable: BOOLEAN]]
    active,         \* BOOLEAN: workspace-background running
    pending,        \* BOOLEAN: workspace-background pending
    docAct,         \* BOOLEAN: document-background running
    docPd,          \* BOOLEAN: document-background pending
    debounceArmed,  \* BOOLEAN: s.ready != nil

    \* Diagnostic publication tracking
    \* published[u]: Server's s.published[u] + actual last payload delivered to client
    published,      \* [URIs -> [present: BOOLEAN, diags: String, scope: String, ver: Nat, hasVer: BOOLEAN, hasInput: BOOLEAN, rev: Nat]]
    docPublished,   \* [URIs -> [present: BOOLEAN, diags: String, ver: Nat]]

    \* Background worker states (at most 1 docWorker and 1 wsWorker active)
    docWorker,      \* [running: BOOLEAN, epoch: Nat, snapBufs: ...]
    wsWorker,       \* [running: BOOLEAN, epoch: Nat, snapBufs: ..., snapDisk: ..., snapRootOwned: BOOLEAN, more: BOOLEAN]

    \* Foreground query slots & pending requests
    readSlotsUsed,  \* 0..MaxReadSlots
    editSlotsUsed,  \* 0..MaxEditSlots
    inFlightReqs,   \* [ReqIds -> [active: BOOLEAN, lane: {"read","edit"}, cancelled: BOOLEAN]]

    \* Violation latches (checked atomically on state transitions)
    downgradedWS,   \* BOOLEAN: TRUE if a weaker "document" diag overwrote a fresher/same-rev "workspace" diag!
    revRegressed    \* BOOLEAN: TRUE if buffers[u].rev decreased while buffer stayed continuously open!

ReqIds == {"r1", "r2"}

vars == <<diskContent, clientOps, docsNextRev, docsOpen,
          epoch, editGen, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
          published, docPublished, docWorker, wsWorker,
          readSlotsUsed, editSlotsUsed, inFlightReqs, downgradedWS, revRegressed>>

EmptyBuf == [open |-> FALSE, version |-> 0, rev |-> 0, content |-> "clean", unavailable |-> FALSE]
EmptyPub == [present |-> FALSE, diags |-> "none", scope |-> "none", ver |-> 0, hasVer |-> FALSE, hasInput |-> FALSE, rev |-> 0]
EmptyDocPub == [present |-> FALSE, diags |-> "none", ver |-> 0]
IdleDocW == [running |-> FALSE, epoch |-> 0, snapBufs |-> [u \in URIs |-> EmptyBuf], snapRootOwned |-> TRUE]
IdleWSW  == [running |-> FALSE, epoch |-> 0, snapBufs |-> [u \in URIs |-> EmptyBuf],
             snapDisk |-> [u \in URIs |-> "clean"], snapRootOwned |-> TRUE, more |-> FALSE]

Init ==
    /\ diskContent = [u \in URIs |-> "domErr"]
    /\ clientOps = 0
    /\ docsNextRev = 1
    /\ docsOpen = [u \in URIs |-> [present |-> FALSE, rev |-> 0]]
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

-----------------------------------------------------------------------------
\* Exact Go Server.publish helper (internal/lsp/server.go:331-350)
\* Note L343-347:
\*   next.hasInput = TRUE ONLY when scope="workspace" /\ opened /\ ~unavailable
\*                        /\ fileOK(file) /\ file.rev == cur.rev!
\*   When c = "partial", file.incomplete = TRUE => fileOK(file) = FALSE => hasInput = FALSE!
PublishDiag(pubMap, bufs, u, diags, scope, hasVer, ver, wsFileOK, wsFileRev) ==
    LET cur      == bufs[u]
        hasIn    == /\ scope = "workspace"
                    /\ cur.open
                    /\ ~cur.unavailable
                    /\ wsFileOK
                    /\ (wsFileRev = cur.rev)
        newEntry == [present  |-> TRUE,
                     diags    |-> diags,
                     scope    |-> scope,
                     ver      |-> ver,
                     hasVer   |-> hasVer,
                     hasInput |-> hasIn,
                     rev      |-> IF hasIn THEN cur.rev ELSE 0]
    IN [pubMap EXCEPT ![u] = newEntry]

-----------------------------------------------------------------------------
\* Client LSP Actions (bounded by MaxClientOps so liveness checks terminate)

\* Client didOpen or didChange (server.go:790-894)
ClientOpenOrChange(u, c) ==
    /\ clientOps < MaxClientOps
    /\ LET old == buffers[u]
           newVer == old.version + 1
       IN IF c = "oversize" THEN
              \* FIXED refuseBuffer (server.go:401-425): advances docsNextRev via Open("")+Close()
              \* and skips publishing INPUT_BUDGET_EXCEEDED when ~rootOwned!
              LET synthRev == IF old.open THEN old.rev + 1 ELSE 1
                  allocRev == docsNextRev
                  useRev   == IF allocRev > synthRev THEN allocRev ELSE synthRev
                  nb       == [open |-> TRUE, version |-> newVer, rev |-> useRev, content |-> "oversize", unavailable |-> TRUE]
                  bufs1    == [buffers EXCEPT ![u] = nb]
              IN /\ clientOps'     = clientOps + 1
                 /\ docsNextRev'   = docsNextRev + 1
                 /\ docsOpen'      = [docsOpen EXCEPT ![u] = [present |-> FALSE, rev |-> 0]]
                 /\ buffers'       = bufs1
                 /\ editGen'       = editGen + 1
                 /\ epoch'         = epoch + 1
                 /\ docPd'         = TRUE
                 /\ pending'       = TRUE
                 /\ debounceArmed' = TRUE
                 /\ published'     = IF rootOwned
                                     THEN PublishDiag(published, bufs1, u, "budget", "workspace", TRUE, newVer, FALSE, 0)
                                     ELSE published
                 /\ revRegressed'  = (revRegressed \/ (old.open /\ useRev <= old.rev))
                 /\ UNCHANGED <<diskContent, rootOwned, active, docAct,
                                docPublished, docWorker, wsWorker,
                                readSlotsUsed, editSlotsUsed, inFlightReqs, downgradedWS>>
          ELSE
              \* FIXED acceptBuffer (server.go:371-383): ensures snap.Revision() > old.rev!
              LET minRev   == IF old.open THEN old.rev ELSE 0
                  newRev   == IF docsNextRev > minRev THEN docsNextRev ELSE minRev + 1
                  nb       == [open |-> TRUE, version |-> newVer, rev |-> newRev, content |-> c, unavailable |-> FALSE]
              IN /\ clientOps'     = clientOps + 1
                 /\ docsNextRev'   = newRev + 1
                 /\ docsOpen'      = [docsOpen EXCEPT ![u] = [present |-> TRUE, rev |-> newRev]]
                 /\ buffers'       = [buffers EXCEPT ![u] = nb]
                 /\ editGen'       = editGen + 1
                 /\ epoch'         = epoch + 1
                 /\ docPd'         = TRUE
                 /\ pending'       = TRUE
                 /\ debounceArmed' = TRUE
                 \* Check monotonic revision across continuous open buffer lifetime!
                 /\ revRegressed'  = (revRegressed \/ (old.open /\ newRev <= old.rev))
                 /\ UNCHANGED <<diskContent, rootOwned, active, docAct,
                                published, docPublished, docWorker, wsWorker,
                                readSlotsUsed, editSlotsUsed, inFlightReqs, downgradedWS>>

\* Client didClose (server.go:896-915)
ClientClose(u) ==
    /\ clientOps < MaxClientOps
    /\ buffers[u].open
    /\ LET bufs1 == [buffers EXCEPT ![u] = EmptyBuf]
       IN /\ clientOps'     = clientOps + 1
          /\ docsOpen'      = [docsOpen EXCEPT ![u] = [present |-> FALSE, rev |-> 0]]
          /\ buffers'       = bufs1
          /\ docPublished'  = [docPublished EXCEPT ![u] = EmptyDocPub]
          \* FIXED handleDidClose (server.go:902-920): clears doc diagnostics if owned, deletes published if unowned
          /\ published'     = IF rootOwned
                              THEN PublishDiag(published, bufs1, u, "empty", "document", FALSE, 0, FALSE, 0)
                              ELSE [published EXCEPT ![u] = EmptyPub]
          /\ editGen'       = editGen + 1
          /\ epoch'         = epoch + 1
          /\ docPd'         = TRUE
          /\ pending'       = TRUE
          /\ debounceArmed' = TRUE
          /\ UNCHANGED <<diskContent, docsNextRev, rootOwned, active, docAct,
                         docWorker, wsWorker, readSlotsUsed, editSlotsUsed, inFlightReqs,
                         downgradedWS, revRegressed>>

\* Client removes or re-adds workspace root folder (server.go:939-968)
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
          /\ UNCHANGED <<diskContent, docsNextRev, docsOpen, buffers, active, docAct,
                         docPublished, docWorker, wsWorker,
                         readSlotsUsed, editSlotsUsed, inFlightReqs, downgradedWS, revRegressed>>

-----------------------------------------------------------------------------
\* Debounce Timer & Dual-Track Background Spawning (server.go:425-463)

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
    /\ UNCHANGED <<diskContent, clientOps, docsNextRev, docsOpen,
                   epoch, editGen, rootOwned, buffers, published, docPublished,
                   readSlotsUsed, editSlotsUsed, inFlightReqs, downgradedWS, revRegressed>>

\* document-background finishes and delivers to Server.handleAnalysisResult (server.go:540-591)
DocWorkerDeliver ==
    /\ docWorker.running
    /\ docAct'    = FALSE
    /\ docWorker' = IdleDocW
    /\ LET rearm == (pending /\ ~active) \/ docPd
       IN /\ debounceArmed' = (debounceArmed \/ rearm)
          /\ IF docWorker.epoch # epoch THEN
                 \* Stale epoch -> discarded (L553-565)
                 UNCHANGED <<published, docPublished, downgradedWS>>
             ELSE
                 \* Accepted document-only pass (L567-590)!
                 LET u == CHOOSE x \in URIs : TRUE
                     sb == docWorker.snapBufs[u]
                     cur == buffers[u]
                     stronger == published[u]
                     prev == docPublished[u]
                 IN IF ~docWorker.snapRootOwned \/ ~sb.open THEN
                        /\ docPublished' = [docPublished EXCEPT ![u] = EmptyDocPub]
                        /\ UNCHANGED <<published, downgradedWS>>
                    ELSE
                        LET newD == DocDiagsFor(sb.content)
                            \* Exact suppression check at server.go:579:
                            \* (!ok || prev != p) && !(opened && stronger.hasInput && stronger.revision == cur.revision)
                            suppressed == cur.open /\ stronger.hasInput /\ (stronger.rev = cur.rev)
                            sameAsPrev == prev.present /\ (prev.diags = newD) /\ (prev.ver = sb.version)
                            willPublish == (~sameAsPrev) /\ (~suppressed)
                            \* Detect if weaker "document" diag overwrote a same-version "workspace" diag
                            \* that contained richer diagnostics!
                            didDowngrade ==
                                /\ willPublish
                                /\ stronger.present
                                /\ stronger.scope = "workspace"
                                /\ stronger.hasVer /\ (stronger.ver = sb.version)
                                /\ (stronger.diags # newD)
                        IN /\ published'    = IF willPublish
                                              THEN PublishDiag(published, buffers, u, newD, "document", TRUE, sb.version, FALSE, 0)
                                              ELSE published
                           /\ docPublished' = [docPublished EXCEPT ![u] = [present |-> TRUE, diags |-> newD, ver |-> sb.version]]
                           /\ downgradedWS' = (downgradedWS \/ didDowngrade)
    /\ UNCHANGED <<diskContent, clientOps, docsNextRev, docsOpen,
                   epoch, editGen, rootOwned, buffers, active, pending, docPd, wsWorker,
                   readSlotsUsed, editSlotsUsed, inFlightReqs, revRegressed>>

\* workspace-background finishes and delivers to Server.handleAnalysisResult (server.go:540-616)
WSWorkerDeliver ==
    /\ wsWorker.running
    /\ active'   = FALSE
    /\ wsWorker' = IdleWSW
    /\ editGen'  = editGen + 1
    /\ IF wsWorker.epoch # epoch THEN
           \* Stale epoch -> retryPublications sets pending=TRUE and rearms (L555-562)
           /\ pending'       = TRUE
           /\ debounceArmed' = TRUE
           /\ UNCHANGED <<published, docPublished, downgradedWS>>
       ELSE
           /\ LET rearm == pending \/ (docPd /\ ~docAct)
              IN debounceArmed' = (debounceArmed \/ rearm)
           /\ LET u == CHOOSE x \in URIs : TRUE
                  sb == wsWorker.snapBufs[u]
                  cur == buffers[u]
              IN IF ~wsWorker.snapRootOwned THEN
                     UNCHANGED <<published, docPublished, downgradedWS>>
                 ELSE IF sb.open THEN
                     LET newD == WSDiagsFor(sb.content)
                         fOK  == FileOKFor(sb.content)
                     IN /\ published' = PublishDiag(published, buffers, u, newD, "workspace", cur.open, cur.version, fOK, sb.rev)
                        /\ UNCHANGED <<docPublished, downgradedWS>>
                 ELSE
                     LET newD == WSDiagsFor(wsWorker.snapDisk[u])
                         fOK  == FileOKFor(wsWorker.snapDisk[u])
                     IN /\ published' = PublishDiag(published, buffers, u, newD, "workspace", cur.open, cur.version, fOK, 0)
                        /\ UNCHANGED <<docPublished, downgradedWS>>
           /\ UNCHANGED pending
    /\ UNCHANGED <<diskContent, clientOps, docsNextRev, docsOpen,
                   epoch, rootOwned, buffers, docAct, docPd, docWorker,
                   readSlotsUsed, editSlotsUsed, inFlightReqs, revRegressed>>

-----------------------------------------------------------------------------
\* Foreground Request Admission, Cancellation & Completion (server.go:985-1048)

DispatchReq(r, lane) ==
    /\ clientOps < MaxClientOps
    /\ ~inFlightReqs[r].active
    /\ IF lane = "read" THEN readSlotsUsed < MaxReadSlots ELSE editSlotsUsed < MaxEditSlots
    /\ clientOps'     = clientOps + 1
    /\ inFlightReqs'  = [inFlightReqs EXCEPT ![r] = [active |-> TRUE, lane |-> lane, cancelled |-> FALSE]]
    /\ readSlotsUsed' = readSlotsUsed + (IF lane = "read" THEN 1 ELSE 0)
    /\ editSlotsUsed' = editSlotsUsed + (IF lane = "edit" THEN 1 ELSE 0)
    /\ UNCHANGED <<diskContent, docsNextRev, docsOpen,
                   epoch, editGen, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
                   published, docPublished, docWorker, wsWorker, downgradedWS, revRegressed>>

CancelReq(r) ==
    /\ inFlightReqs[r].active
    /\ ~inFlightReqs[r].cancelled
    /\ inFlightReqs' = [inFlightReqs EXCEPT ![r].cancelled = TRUE]
    /\ UNCHANGED <<diskContent, clientOps, docsNextRev, docsOpen,
                   epoch, editGen, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
                   published, docPublished, docWorker, wsWorker,
                   readSlotsUsed, editSlotsUsed, downgradedWS, revRegressed>>

FinishReq(r) ==
    /\ inFlightReqs[r].active
    /\ LET lane == inFlightReqs[r].lane
       IN /\ inFlightReqs'  = [inFlightReqs EXCEPT ![r] = [active |-> FALSE, lane |-> "read", cancelled |-> FALSE]]
          /\ readSlotsUsed' = readSlotsUsed - (IF lane = "read" THEN 1 ELSE 0)
          /\ editSlotsUsed' = editSlotsUsed - (IF lane = "edit" THEN 1 ELSE 0)
    /\ UNCHANGED <<diskContent, clientOps, docsNextRev, docsOpen,
                   epoch, editGen, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
                   published, docPublished, docWorker, wsWorker, downgradedWS, revRegressed>>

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

\* Weak fairness on all server-side progress actions (debounce, workers, request release)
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

\* Inv1 (BUG HUNT TARGET H3a):
\*   A slower document-background pass MUST NEVER overwrite an already-published
\*   workspace-scope diagnostic for the same buffer version with weaker document-only diagnostics!
NoDocumentDowngradesWorkspace ==
    ~downgradedWS

\* Inv2 (BUG HUNT TARGET H3b):
\*   A continuously open buffer's revision MUST strictly increase across didChange events
\*   (even across refuseBuffer -> full replacement recovery).
BufferRevisionStrictlyMonotonic ==
    ~revRegressed

\* Inv3: When root is removed, no published diagnostics remain for unowned URIs.
NoGhostDiagnosticWhenUnowned ==
    (~rootOwned /\ ~active /\ ~docAct /\ ~debounceArmed) =>
        \A u \in URIs : ~published[u].present

-----------------------------------------------------------------------------
\* TEMPORAL LIVENESS PROPERTIES

ExpectedDiags(u) ==
    IF ~rootOwned THEN "none"
    ELSE IF buffers[u].open THEN WSDiagsFor(buffers[u].content)
    ELSE WSDiagsFor(diskContent[u])

Quiescent ==
    /\ ~active /\ ~pending /\ ~docAct /\ ~docPd /\ ~debounceArmed
    /\ \A r \in ReqIds : ~inFlightReqs[r].active

\* Liveness1: Once client operations finish (clientOps reaches a steady state / MaxClientOps),
\* the server eventually reaches quiescence with zero hung workers or requests, AND every
\* URI's client-visible diagnostics match the ground-truth workspace diagnostics!
EventualDiagnosticConvergence ==
    []( (clientOps = MaxClientOps) =>
        <>( Quiescent /\ \A u \in URIs :
            IF ~rootOwned THEN ~published[u].present
            ELSE published[u].present /\ published[u].diags = ExpectedDiags(u) ) )

=============================================================================
