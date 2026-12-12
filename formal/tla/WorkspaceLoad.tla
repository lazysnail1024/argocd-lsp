--------------------------- MODULE WorkspaceLoad ----------------------------
(*
 * Faithful TLA+ model of FIXED internal/workspace/load.go:188-310 (parallel disk
 * reader pool with strict pre-read budget reservation, earliestErr index bound,
 * asynchronous context cancellation, single-file FileMax limit -> INPUT_INCOMPLETE,
 * deterministic sequential reconciliation, and pending[i].data release after copy).
 *
 * @go: internal/workspace/load.go:188-310, 436-457
 *
 * Verifies:
 *   1. PeakMemoryWithinBudget: in-flight reserved + retained bytes <= Budget!
 *   2. SerialParallelParity: when not canceled, parallel load produces the EXACT
 *      same error code (including FileMax -> INPUT_INCOMPLETE vs Budget ->
 *      INPUT_BUDGET_EXCEEDED) and final *remaining budget as sequential load!
 *   3. NoWastedCancelRetry: when ctx is canceled before a file is attempted,
 *      the sequential reconciliation loop NEVER calls readStable (retriedCanceled = FALSE).
 *      Setting CheckCancelBeforeSeqRead = FALSE reproduces Defect 6 immediately!
 *)
EXTENDS Naturals, Integers, FiniteSets

CONSTANTS
    Budget,                   \* Small finite model of MaxRetainedText (e.g. 5)
    FileMax,                  \* Small finite model of MaxFileText (e.g. 3)
    NumFiles,                 \* e.g. 4 (triggers usedParallel := len(diskIndices) >= 4)
    Workers,                  \* e.g. {"w1", "w2"} or {"w1", "w2", "w3"}
    AllowCancel,              \* BOOLEAN: TRUE to model asynchronous ctx cancellation
    CheckCancelBeforeSeqRead  \* BOOLEAN: TRUE (FIXED load.go:276); FALSE reproduces Defect 6!

FileIdxs == 1..NumFiles

Min2(a, b) == IF a < b THEN a ELSE b

VARIABLES
    fileSize,       \* [FileIdxs -> {2, 3, FileMax + 1}] (includes > FileMax -> INPUT_INCOMPLETE!)
    fileIOErr,      \* [FileIdxs -> BOOLEAN]
    ctxCanceled,    \* BOOLEAN (asynchronous caller ctx cancellation)

    \* Parallel phase state (load.go:190-256)
    phase,          \* "Parallel" | "Sequential" | "Done"
    nextIdx,        \* atomic.Int64 (1..NumFiles+1)
    earliestErr,    \* atomic.Int64 (initialized to NumFiles+1)
    availRem,       \* protected budget available for pre-read reservation
    wPC,            \* [Workers -> "Idle" | "Reading" | "Done"]
    wFile,          \* [Workers -> 0..NumFiles]
    wGranted,       \* [Workers -> Int]
    pfDataLen,      \* [FileIdxs -> Int] (cleared to 0 once copied to snapLen!)
    snapLen,        \* [FileIdxs -> Int] (final retained source.Snapshot sizes)
    pfErr,          \* [FileIdxs -> "none" | "budget" | "budgetRetry" | "io" | "cancel"]
    pfAttempted,    \* [FileIdxs -> BOOLEAN]

    \* Sequential post-processing state (load.go:271-310)
    seqIdx,         \* 1..NumFiles+1
    remPtr,         \* *remaining (starts at Budget)
    resultErr,      \* "none" | "budget" | "io" | "cancel"
    retriedCanceled,\* BOOLEAN: TRUE if SeqStep called readStable when ctxCanceled = TRUE!
    peakInFlight    \* Max total live bytes (pfDataLen + snapLen + in-flight wGranted)

vars == <<fileSize, fileIOErr, ctxCanceled, phase, nextIdx, earliestErr, availRem,
          wPC, wFile, wGranted, pfDataLen, snapLen, pfErr, pfAttempted,
          seqIdx, remPtr, resultErr, retriedCanceled, peakInFlight>>

RECURSIVE SumRange(_, _)
SumRange(f, n) ==
    IF n = 0 THEN 0 ELSE f[n] + SumRange(f, n - 1)

RECURSIVE SumWorkers(_, _)
SumWorkers(g, S) ==
    IF S = {} THEN 0
    ELSE LET w == CHOOSE x \in S : TRUE
         IN g[w] + SumWorkers(g, S \ {w})

\* Reference ground-truth sequential execution of load.go:258-269 + checkFileSize (L436-447):
\*   - I/O error -> "io" (INPUT_INCOMPLETE)
\*   - fileSize[i] > FileMax -> "io" (plain fmt.Errorf wrapped as INPUT_INCOMPLETE!)
\*   - fileSize[i] > rem -> "budget" (INPUT_BUDGET_EXCEEDED)
RECURSIVE SerialOutcome(_, _, _, _)
SerialOutcome(sizes, ioErrs, i, rem) ==
    IF i > NumFiles THEN [err |-> "none", rem |-> rem]
    ELSE IF ioErrs[i] \/ sizes[i] > FileMax THEN [err |-> "io", rem |-> rem]
    ELSE IF sizes[i] > rem THEN [err |-> "budget", rem |-> rem]
    ELSE SerialOutcome(sizes, ioErrs, i + 1, rem - sizes[i])

Init ==
    /\ fileSize \in [FileIdxs -> {2, 3, FileMax + 1}]
    /\ fileIOErr \in [FileIdxs -> BOOLEAN]
    /\ ctxCanceled = FALSE
    /\ phase = "Parallel"
    /\ nextIdx = 1
    /\ earliestErr = NumFiles + 1
    /\ availRem = Budget
    /\ wPC = [w \in Workers |-> "Idle"]
    /\ wFile = [w \in Workers |-> 0]
    /\ wGranted = [w \in Workers |-> 0]
    /\ pfDataLen = [i \in FileIdxs |-> 0]
    /\ snapLen = [i \in FileIdxs |-> 0]
    /\ pfErr = [i \in FileIdxs |-> "none"]
    /\ pfAttempted = [i \in FileIdxs |-> FALSE]
    /\ seqIdx = 1
    /\ remPtr = Budget
    /\ resultErr = "none"
    /\ retriedCanceled = FALSE
    /\ peakInFlight = 0

\* Asynchronous context cancellation while load is in progress
CancelContext ==
    /\ AllowCancel
    /\ ~ctxCanceled
    /\ phase # "Done"
    /\ ctxCanceled' = TRUE
    /\ UNCHANGED <<fileSize, fileIOErr, phase, nextIdx, earliestErr, availRem,
                   wPC, wFile, wGranted, pfDataLen, snapLen, pfErr, pfAttempted,
                   seqIdx, remPtr, resultErr, retriedCanceled, peakInFlight>>

\* Worker claims next file index i and pre-reserves granted = min(availRem, FileMax)
WorkerClaim(w) ==
    /\ phase = "Parallel"
    /\ wPC[w] = "Idle"
    /\ IF nextIdx > NumFiles \/ nextIdx >= earliestErr \/ ctxCanceled THEN
           /\ wPC' = [wPC EXCEPT ![w] = "Done"]
           /\ UNCHANGED <<nextIdx, availRem, wFile, wGranted, peakInFlight>>
       ELSE
           LET grant   == Min2(availRem, FileMax)
               newG    == [wGranted EXCEPT ![w] = grant]
               curMem  == SumRange(pfDataLen, NumFiles) + SumRange(snapLen, NumFiles) + SumWorkers(newG, Workers)
               newPeak == IF curMem > peakInFlight THEN curMem ELSE peakInFlight
           IN /\ wFile'        = [wFile EXCEPT ![w] = nextIdx]
              /\ wGranted'     = newG
              /\ availRem'     = availRem - grant
              /\ nextIdx'      = nextIdx + 1
              /\ wPC'          = [wPC EXCEPT ![w] = "Reading"]
              /\ peakInFlight' = newPeak
    /\ UNCHANGED <<fileSize, fileIOErr, ctxCanceled, phase, earliestErr,
                   pfDataLen, snapLen, pfErr, pfAttempted, seqIdx, remPtr, resultErr, retriedCanceled>>

\* Worker finishes readStable(ctx, pf.resolved, granted) and refunds unused budget
WorkerReadDone(w) ==
    /\ phase = "Parallel"
    /\ wPC[w] = "Reading"
    /\ LET i       == wFile[w]
           granted == wGranted[w]
           sz      == fileSize[i]
           fullCap == Min2(Budget, FileMax)
       IN IF ctxCanceled THEN
              /\ pfErr'       = [pfErr EXCEPT ![i] = "cancel"]
              /\ pfAttempted' = [pfAttempted EXCEPT ![i] = TRUE]
              /\ availRem'    = availRem + granted
              /\ wGranted'    = [wGranted EXCEPT ![w] = 0]
              /\ earliestErr' = Min2(earliestErr, i)
              /\ wPC'         = [wPC EXCEPT ![w] = "Done"]
              /\ UNCHANGED <<pfDataLen, peakInFlight>>
          ELSE IF fileIOErr[i] \/ sz > FileMax THEN
              \* checkFileSize: n > MaxFileText -> plain error wrapped as INPUT_INCOMPLETE ("io")!
              /\ pfErr'       = [pfErr EXCEPT ![i] = "io"]
              /\ pfAttempted' = [pfAttempted EXCEPT ![i] = TRUE]
              /\ availRem'    = availRem + granted
              /\ wGranted'    = [wGranted EXCEPT ![w] = 0]
              /\ earliestErr' = Min2(earliestErr, i)
              /\ wPC'         = [wPC EXCEPT ![w] = "Done"]
              /\ UNCHANGED <<pfDataLen, peakInFlight>>
          ELSE IF sz > granted THEN
              /\ pfErr'       = [pfErr EXCEPT ![i] = IF granted < fullCap THEN "budgetRetry" ELSE "budget"]
              /\ pfAttempted' = [pfAttempted EXCEPT ![i] = TRUE]
              /\ availRem'    = availRem + granted
              /\ wGranted'    = [wGranted EXCEPT ![w] = 0]
              /\ earliestErr' = Min2(earliestErr, i)
              /\ wPC'         = [wPC EXCEPT ![w] = "Done"]
              /\ UNCHANGED <<pfDataLen, peakInFlight>>
          ELSE
              LET newData == [pfDataLen EXCEPT ![i] = sz]
                  newG    == [wGranted EXCEPT ![w] = 0]
                  curMem  == SumRange(newData, NumFiles) + SumRange(snapLen, NumFiles) + SumWorkers(newG, Workers)
                  newPeak == IF curMem > peakInFlight THEN curMem ELSE peakInFlight
              IN /\ pfDataLen'    = newData
                 /\ pfAttempted'  = [pfAttempted EXCEPT ![i] = TRUE]
                 /\ availRem'     = availRem + (granted - sz)
                 /\ wGranted'     = newG
                 /\ peakInFlight' = newPeak
                 /\ wPC'          = [wPC EXCEPT ![w] = "Idle"]
                 /\ UNCHANGED <<pfErr, earliestErr>>
    /\ UNCHANGED <<fileSize, fileIOErr, ctxCanceled, phase, nextIdx, wFile,
                   snapLen, seqIdx, remPtr, resultErr, retriedCanceled>>

EnterSequential ==
    /\ phase = "Parallel"
    /\ \A w \in Workers : wPC[w] = "Done"
    /\ phase' = "Sequential"
    /\ UNCHANGED <<fileSize, fileIOErr, ctxCanceled, nextIdx, earliestErr, availRem,
                   wPC, wFile, wGranted, pfDataLen, snapLen, pfErr, pfAttempted,
                   seqIdx, remPtr, resultErr, retriedCanceled, peakInFlight>>

\* Sequential post-processing loop (FIXED load.go:271-310)
SeqStep ==
    /\ phase = "Sequential"
    /\ IF seqIdx > NumFiles THEN
           /\ phase' = "Done"
           /\ UNCHANGED <<pfDataLen, snapLen, pfErr, pfAttempted, seqIdx, remPtr, resultErr, retriedCanceled, peakInFlight>>
       ELSE
           LET i          == seqIdx
               needsRead  == (~pfAttempted[i]) \/ (pfErr[i] = "budgetRetry")
               clearedDat == [k \in FileIdxs |-> IF k >= i THEN 0 ELSE pfDataLen[k]]
               clearedAtt == [k \in FileIdxs |-> IF k >= i /\ pfErr[k] = "none" THEN FALSE ELSE pfAttempted[k]]
           IN IF needsRead THEN
                  IF CheckCancelBeforeSeqRead /\ ctxCanceled THEN
                      \* FIXED load.go:276: return ctx.Err() immediately without calling readStable!
                      /\ resultErr' = "cancel"
                      /\ phase'     = "Done"
                      /\ UNCHANGED <<pfDataLen, snapLen, pfErr, pfAttempted, seqIdx, remPtr, retriedCanceled, peakInFlight>>
                  ELSE IF ctxCanceled THEN
                      \* PRE-FIX Defect 6: entered !pf.readAttempted and called readStable after ctx canceled!
                      /\ pfDataLen'       = clearedDat
                      /\ pfErr'           = [pfErr EXCEPT ![i] = "cancel"]
                      /\ pfAttempted'     = [clearedAtt EXCEPT ![i] = TRUE]
                      /\ resultErr'       = "cancel"
                      /\ retriedCanceled' = TRUE
                      /\ phase'           = "Done"
                      /\ UNCHANGED <<snapLen, seqIdx, remPtr, peakInFlight>>
                  ELSE IF fileIOErr[i] \/ fileSize[i] > FileMax THEN
                      /\ pfDataLen'    = clearedDat
                      /\ pfErr'        = [pfErr EXCEPT ![i] = "io"]
                      /\ pfAttempted'  = [clearedAtt EXCEPT ![i] = TRUE]
                      /\ resultErr'    = "io"
                      /\ phase'        = "Done"
                      /\ UNCHANGED <<snapLen, seqIdx, remPtr, retriedCanceled, peakInFlight>>
                  ELSE IF fileSize[i] > remPtr THEN
                      /\ pfDataLen'    = clearedDat
                      /\ pfErr'        = [pfErr EXCEPT ![i] = "budget"]
                      /\ pfAttempted'  = [clearedAtt EXCEPT ![i] = TRUE]
                      /\ resultErr'    = "budget"
                      /\ phase'        = "Done"
                      /\ UNCHANGED <<snapLen, seqIdx, remPtr, retriedCanceled, peakInFlight>>
                  ELSE
                      \* Copy to source.New snapshot AND clear pending[i].data = nil!
                      LET newSnap == [snapLen EXCEPT ![i] = fileSize[i]]
                          curMem  == SumRange(clearedDat, NumFiles) + SumRange(newSnap, NumFiles)
                          newPeak == IF curMem > peakInFlight THEN curMem ELSE peakInFlight
                      IN /\ pfDataLen'    = clearedDat
                         /\ snapLen'      = newSnap
                         /\ pfErr'        = [pfErr EXCEPT ![i] = "none"]
                         /\ pfAttempted'  = [clearedAtt EXCEPT ![i] = TRUE]
                         /\ remPtr'       = remPtr - fileSize[i]
                         /\ seqIdx'       = seqIdx + 1
                         /\ peakInFlight' = newPeak
                         /\ UNCHANGED <<phase, resultErr, retriedCanceled>>
              ELSE IF pfErr[i] # "none" THEN
                  /\ resultErr' = IF ctxCanceled THEN "cancel" ELSE pfErr[i]
                  /\ phase'     = "Done"
                  /\ UNCHANGED <<pfDataLen, snapLen, pfErr, pfAttempted, seqIdx, remPtr, retriedCanceled, peakInFlight>>
              ELSE IF pfDataLen[i] > remPtr THEN
                  /\ resultErr' = "budget"
                  /\ phase'     = "Done"
                  /\ UNCHANGED <<pfDataLen, snapLen, pfErr, pfAttempted, seqIdx, remPtr, retriedCanceled, peakInFlight>>
              ELSE
                  \* Copy pf.data -> source.New snapshot and clear pending[i].data = nil
                  LET newDat  == [pfDataLen EXCEPT ![i] = 0]
                      newSnap == [snapLen EXCEPT ![i] = pfDataLen[i]]
                      curMem  == SumRange(newDat, NumFiles) + SumRange(newSnap, NumFiles)
                      newPeak == IF curMem > peakInFlight THEN curMem ELSE peakInFlight
                  IN /\ pfDataLen'    = newDat
                     /\ snapLen'      = newSnap
                     /\ remPtr'       = remPtr - pfDataLen[i]
                     /\ seqIdx'       = seqIdx + 1
                     /\ peakInFlight' = newPeak
                     /\ UNCHANGED <<phase, pfErr, pfAttempted, resultErr, retriedCanceled>>
    /\ UNCHANGED <<fileSize, fileIOErr, ctxCanceled, nextIdx, earliestErr, availRem,
                   wPC, wFile, wGranted>>

DoneStutter ==
    /\ phase = "Done"
    /\ UNCHANGED vars

Next ==
    \/ CancelContext
    \/ \E w \in Workers : WorkerClaim(w)
    \/ \E w \in Workers : WorkerReadDone(w)
    \/ EnterSequential
    \/ SeqStep
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

PeakMemoryWithinBudget ==
    peakInFlight <= Budget

SerialParallelParity ==
    (phase = "Done" /\ ~ctxCanceled) =>
        LET ref == SerialOutcome(fileSize, fileIOErr, 1, Budget)
        IN /\ resultErr = ref.err
           /\ (resultErr = "none" =>
                  /\ remPtr = ref.rem
                  /\ \A i \in FileIdxs : snapLen[i] = fileSize[i] /\ pfDataLen[i] = 0)

NoWastedCancelRetry ==
    ~retriedCanceled

=============================================================================
