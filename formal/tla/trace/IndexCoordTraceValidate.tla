--------------------- MODULE IndexCoordTraceValidate -----------------------
(*
 * INSTANCE-bound NDJSON trace validation specification verifying real Go
 * `internal/lsp.workspaceIndex` lock-grain execution traces directly against
 * the authoritative `IndexCoord` behavioral specification.
 *
 * Enforces exact step-by-step parity on EVERY transition:
 *   - Every trace event executes the actual `IndexCoord` action (`IC!*`) via
 *     INSTANCE; illegal transitions deadlock immediately under TLC.
 *   - Every observable counter and per-file state from real Go
 *     `*lsp.workspaceIndex` (`pending`, `readPending`, `discovered`,
 *     `scanComplete`, `finalDomain`, `eventSeq`, `docsSerial`, per-scope
 *     `scopeReads`, `scopeInvalid`, `issues`, `projectGen`, `scopeComplete`,
 *     and per-URI `present`, `rev`, `hasProj`, `err`, `incomplete`,
 *     `invalidated`, `workRead`, `waiting`, `hasFacts`) MUST match the
 *     `IndexCoord` primed state (`TraceConformsInv`).
 *   - All `IndexCoord` invariants (`CountersNonNegative`, `SummaryBytesExact`,
 *     `ScopeInvalidExact`, `IssuesExact`, `PendingExact`, `ReadPendingExact`,
 *     `NoPrematureScopeComplete`, `IdleQueueConsistent`,
 *     `ProjectGenSoundness`) are re-verified at every trace state.
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets, TLC, Json, IOUtils,
        ToolkitDocuments, ToolkitIndex, ToolkitWorkQueue

Range(seq) == {seq[i] : i \in 1..Len(seq)}

Trace      == ndJsonDeserialize(IOEnv.TRACE_PATH)
InitEv     == Trace[1]
InitURIs   == Range(InitEv.uris)
InitScopes == Range(InitEv.scopes)
InitKeys   == Range(InitEv.keys)
InitWorkers == Range(InitEv.workers)

VARIABLES
    pc,
    mismatch,
    disk,
    diskOps,
    openBufs,
    docs,
    facts,
    queue,
    wsFiles,
    wsOpen,
    root,
    summaryBytes,
    eventSeq,
    configEvents,
    workers,
    projGenViolated

icVars == <<disk, diskOps, openBufs, docs, facts, queue, wsFiles, wsOpen, root,
            summaryBytes, eventSeq, configEvents, workers, projGenViolated>>

vars == <<pc, mismatch, icVars>>

IC == INSTANCE IndexCoord WITH
    URIs            <- InitURIs,
    Scopes          <- InitScopes,
    NoScope         <- "none",
    Keys            <- InitKeys,
    Workers         <- InitWorkers,
    MaxSummaryBytes <- InitEv.maxSummaryBytes,
    MaxEventSeq     <- InitEv.maxEventSeq,
    MaxRev          <- InitEv.maxRev,
    disk            <- disk,
    diskOps         <- diskOps,
    openBufs        <- openBufs,
    docs            <- docs,
    facts           <- facts,
    queue           <- queue,
    wsFiles         <- wsFiles,
    wsOpen          <- wsOpen,
    root            <- root,
    summaryBytes    <- summaryBytes,
    eventSeq        <- eventSeq,
    configEvents    <- configEvents,
    workers         <- workers,
    projGenViolated <- projGenViolated

PostMatch(ev) ==
    /\ ev.pending = root'.pending
    /\ ev.readPending = root'.readPending
    /\ ev.discovered = root'.discovered
    /\ ev.scanComplete = root'.scanComplete
    /\ ev.finalDomain = root'.finalDomain
    /\ ev.eventSeq = eventSeq'
    /\ ev.docsSerial = docs'.serial
    /\ ev.summaryBytesPositive = (summaryBytes' > 0)
    /\ \A sc \in InitScopes :
        /\ ev.scopeReads[sc] = root'.scopeReads[sc]
        /\ ev.scopeInvalid[sc] = root'.scopeInvalid[sc]
        /\ ev.issues[sc] = root'.issues[sc]
        /\ ev.projectGen[sc] = root'.projectGen[sc]
        /\ ev.scopeComplete[sc] = IC!ScopeComplete(root', configEvents', sc)
    /\ \A u \in InitURIs :
        /\ ev.files[u].present = wsFiles'[u].present
        /\ ev.files[u].rev = wsFiles'[u].rev
        /\ ev.files[u].hasProj = wsFiles'[u].hasProj
        /\ ev.files[u].err = wsFiles'[u].err
        /\ ev.files[u].incomplete = wsFiles'[u].incomplete
        /\ ev.files[u].invalidated = wsFiles'[u].invalidated
        /\ ev.files[u].workRead = wsFiles'[u].workRead
        /\ ev.files[u].waiting = WQWaiting(queue', u)
        /\ ev.files[u].hasFacts = facts'.entries[u].present

Init ==
    /\ pc = 1
    /\ mismatch = FALSE
    /\ IC!Init

Step ==
    /\ pc <= Len(Trace)
    /\ LET ev == Trace[pc]
           op == ev.op
       IN IF op = "init" THEN
              /\ pc' = pc + 1
              /\ UNCHANGED <<mismatch, icVars>>
          ELSE IF op = "diskMutate" THEN
              /\ IC!DiskMutate(ev.uri, ev.content)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "diskDelete" THEN
              /\ IC!DiskDelete(ev.uri)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "openOrChangeBuffer" THEN
              /\ IC!OpenOrChangeBuffer(ev.uri, ev.content)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "closeBuffer" THEN
              /\ IC!CloseBuffer(ev.uri)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "watchedFileEvent" THEN
              /\ IC!WatchedFileEvent(ev.uri)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "applySyncOpen" THEN
              /\ IC!ApplySyncOpen
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "scannerDiscover" THEN
              /\ IC!ScannerDiscover(ev.uri)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "scannerFinish" THEN
              /\ IC!ScannerFinish
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "workerPop" THEN
              /\ IC!WorkerPop(ev.worker, ev.uri)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "workerReadMeta" THEN
              /\ IC!WorkerReadMeta(ev.worker)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "workerDiskBegin" THEN
              /\ IC!WorkerDiskBegin(ev.worker)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "workerDiskRead" THEN
              /\ IC!WorkerDiskRead(ev.worker)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "workerCommitFacts" THEN
              /\ IC!WorkerCommitFacts(ev.worker)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "workerDomainRead" THEN
              /\ IC!WorkerDomainRead(ev.worker)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "workerCommitDiag" THEN
              /\ IC!WorkerCommitDiag(ev.worker)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "workerComplete" THEN
              /\ IC!WorkerComplete(ev.worker)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "enqueueReadyDomain" THEN
              /\ IC!EnqueueReadyDomain
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE
              /\ mismatch' = TRUE
              /\ pc' = pc + 1
              /\ UNCHANGED icVars

Done == pc > Len(Trace) /\ UNCHANGED vars
Next == Step \/ Done
Spec == Init /\ [][Next]_vars

TraceConformsInv == ~mismatch

ModelInvariantsInv ==
    /\ IC!CountersNonNegative
    /\ IC!SummaryBytesExact
    /\ IC!ScopeInvalidExact
    /\ IC!IssuesExact
    /\ IC!PendingExact
    /\ IC!ReadPendingExact
    /\ IC!NoPrematureScopeComplete
    /\ IC!IdleQueueConsistent
    /\ IC!ProjectGenSoundness

=============================================================================
