---------------------- MODULE LSPServerTraceValidate -----------------------
(*
 * INSTANCE-bound NDJSON trace validation specification verifying real Go
 * `internal/lsp.Server` execution traces directly against the authoritative
 * `LSPServer` behavioral specification.
 *
 * Enforces exact step-by-step parity on EVERY transition:
 *   - Every trace event executes the actual `LSPServer` action (`LS!*`) via
 *     INSTANCE; illegal transitions deadlock immediately under TLC.
 *   - Every post-state field observed from real Go `*lsp.Server` (`epoch`,
 *     `docsSerial`, `maxRev`, `rootOwned`, `active`, `pending`, `docAct`,
 *     `docPd`, `debounceArmed`, `readSlotsUsed`, `editSlotsUsed`, per-URI
 *     `buffers`, `docsOpen`, and `published` diagnostic lattice entries) MUST
 *     exactly match the `LSPServer` primed state (`TraceConformsInv`).
 *   - All `LSPServer` safety invariants (`SlotsInBounds`,
 *     `NoDocumentDowngradesWorkspace`, `BufferRevisionStrictlyMonotonic`,
 *     `NoGhostDiagnosticWhenUnowned`) are re-verified at every trace state.
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets, Json, IOUtils

Range(seq) == {seq[i] : i \in 1..Len(seq)}

Trace  == ndJsonDeserialize(IOEnv.TRACE_PATH)
InitEv == Trace[1]
InitURIs == Range(InitEv.uris)

VARIABLES
    pc,
    mismatch,
    diskContent,
    clientOps,
    docsSerial,
    docsOpen,
    maxRev,
    lastAssignedRev,
    epoch,
    editGen,
    rootOwned,
    buffers,
    active,
    pending,
    docAct,
    docPd,
    debounceArmed,
    published,
    docPublished,
    docWorker,
    wsWorker,
    readSlotsUsed,
    editSlotsUsed,
    inFlightReqs,
    downgradedWS,
    revRegressed,
    serialBehindBuf

lsVars == <<diskContent, clientOps, docsSerial, docsOpen, maxRev, lastAssignedRev,
            epoch, editGen, rootOwned, buffers, active, pending, docAct, docPd, debounceArmed,
            published, docPublished, docWorker, wsWorker,
            readSlotsUsed, editSlotsUsed, inFlightReqs,
            downgradedWS, revRegressed, serialBehindBuf>>

vars == <<pc, mismatch, lsVars>>

LS == INSTANCE LSPServer WITH
    URIs            <- InitURIs,
    MaxClientOps    <- InitEv.maxClientOps,
    MaxReadSlots    <- InitEv.maxReadSlots,
    MaxEditSlots    <- InitEv.maxEditSlots,
    diskContent     <- diskContent,
    clientOps       <- clientOps,
    docsSerial      <- docsSerial,
    docsOpen        <- docsOpen,
    maxRev          <- maxRev,
    lastAssignedRev <- lastAssignedRev,
    epoch           <- epoch,
    editGen         <- editGen,
    rootOwned       <- rootOwned,
    buffers         <- buffers,
    active          <- active,
    pending         <- pending,
    docAct          <- docAct,
    docPd           <- docPd,
    debounceArmed   <- debounceArmed,
    published       <- published,
    docPublished    <- docPublished,
    docWorker       <- docWorker,
    wsWorker        <- wsWorker,
    readSlotsUsed   <- readSlotsUsed,
    editSlotsUsed   <- editSlotsUsed,
    inFlightReqs    <- inFlightReqs,
    downgradedWS    <- downgradedWS,
    revRegressed    <- revRegressed,
    serialBehindBuf <- serialBehindBuf

PostMatch(ev) ==
    /\ ev.epoch = epoch'
    /\ ev.docsSerial = docsSerial'
    /\ ev.maxRev = maxRev'
    /\ ev.rootOwned = rootOwned'
    /\ ev.active = active'
    /\ ev.pending = pending'
    /\ ev.docAct = docAct'
    /\ ev.docPd = docPd'
    /\ ev.debounceArmed = debounceArmed'
    /\ ev.readSlotsUsed = readSlotsUsed'
    /\ ev.editSlotsUsed = editSlotsUsed'
    /\ \A u \in InitURIs :
        /\ ev.buffers[u].open = buffers'[u].open
        /\ ev.buffers[u].version = buffers'[u].version
        /\ ev.buffers[u].rev = buffers'[u].rev
        /\ ev.buffers[u].unavailable = buffers'[u].unavailable
        /\ ev.docsOpen[u].present = docsOpen'[u].present
        /\ ev.docsOpen[u].rev = docsOpen'[u].rev
        /\ ev.published[u].present = published'[u].present
        /\ ev.published[u].scope = published'[u].scope
        /\ ev.published[u].hasInput = published'[u].hasInput
        /\ ev.published[u].rev = published'[u].rev
        /\ ev.published[u].diags = published'[u].diags

Init ==
    /\ pc = 1
    /\ mismatch = FALSE
    /\ LS!Init

Step ==
    /\ pc <= Len(Trace)
    /\ LET ev == Trace[pc]
           op == ev.op
       IN IF op = "init" THEN
              /\ pc' = pc + 1
              /\ UNCHANGED <<mismatch, lsVars>>
          ELSE IF op = "clientOpenOrChange" THEN
              /\ LS!ClientOpenOrChange(ev.uri, ev.content)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "clientClose" THEN
              /\ LS!ClientClose(ev.uri)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "clientToggleRoot" THEN
              /\ LS!ClientToggleRoot
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "debounceFire" THEN
              /\ LS!DebounceFireStartAnalysis
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "docWorkerDeliver" THEN
              /\ LS!DocWorkerDeliver
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "wsWorkerDeliver" THEN
              /\ LS!WSWorkerDeliver
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "dispatchReq" THEN
              /\ LS!DispatchReq(ev.req, ev.lane)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "cancelReq" THEN
              /\ LS!CancelReq(ev.req)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "finishReq" THEN
              /\ LS!FinishReq(ev.req)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE
              /\ mismatch' = TRUE
              /\ pc' = pc + 1
              /\ UNCHANGED lsVars

Done == pc > Len(Trace) /\ UNCHANGED vars
Next == Step \/ Done
Spec == Init /\ [][Next]_vars

TraceConformsInv == ~mismatch

ModelInvariantsInv ==
    /\ LS!SlotsInBounds
    /\ LS!NoDocumentDowngradesWorkspace
    /\ LS!BufferRevisionStrictlyMonotonic
    /\ LS!NoGhostDiagnosticWhenUnowned

=============================================================================
