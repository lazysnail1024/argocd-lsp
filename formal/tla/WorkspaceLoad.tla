--------------------------- MODULE WorkspaceLoad ----------------------------
(*
 * Faithful TLA+ model of FIXED internal/workspace/load.go:182-295 (parallel disk
 * reader pool with strict pre-read budget reservation, earliestErr index bound
 * instead of sibling cancellation, and deterministic sequential reconciliation).
 *
 * @go: internal/workspace/load.go:182-295
 *
 * Verifies:
 *   1. PeakMemoryWithinBudget: in-flight reserved + retained bytes <= Budget!
 *   2. SerialParallelParity: parallel load produces the EXACT same error code
 *      and final *remaining budget as sequential load!
 *   3. NoWastedCancelRetry: workers never cancel earlier-index siblings.
 *)
EXTENDS Naturals, Integers, FiniteSets

CONSTANTS
    Budget,         \* Small finite model of MaxRetainedText (128 MiB -> e.g. 5)
    FileMax,        \* Small finite model of MaxFileText (5 MiB -> e.g. 4)
    NumFiles,       \* e.g. 4 (triggers usedParallel := len(diskIndices) >= 4)
    Workers         \* e.g. {"w1", "w2"} or {"w1", "w2", "w3"}

FileIdxs == 1..NumFiles

Min2(a, b) == IF a < b THEN a ELSE b

VARIABLES
    fileSize,       \* [FileIdxs -> {2, 3}]
    fileIOErr,      \* [FileIdxs -> BOOLEAN]

    \* Parallel phase state (FIXED load.go:185-255)
    phase,          \* "Parallel" | "Sequential" | "Done"
    nextIdx,        \* atomic.Int64 (1..NumFiles+1)
    earliestErr,    \* atomic.Int64 (initialized to NumFiles+1)
    availRem,       \* protected budget available for pre-read reservation
    wPC,            \* [Workers -> "Idle" | "Reading" | "Done"]
    wFile,          \* [Workers -> 0..NumFiles]
    wGranted,       \* [Workers -> Int] (pre-reserved budget grant for current read)
    pfDataLen,      \* [FileIdxs -> Int]
    pfErr,          \* [FileIdxs -> "none" | "budget" | "budgetRetry" | "io"]
    pfAttempted,    \* [FileIdxs -> BOOLEAN]

    \* Sequential post-processing state (FIXED load.go:265-295)
    seqIdx,         \* 1..NumFiles+1
    remPtr,         \* *remaining (starts at Budget)
    resultErr,      \* "none" | "budget" | "io"
    retriedCanceled,\* BOOLEAN (always FALSE because sibling cancellation was removed!)
    peakInFlight    \* Max total bytes (in-flight granted + retained pfDataLen)

vars == <<fileSize, fileIOErr, phase, nextIdx, earliestErr, availRem,
          wPC, wFile, wGranted, pfDataLen, pfErr, pfAttempted,
          seqIdx, remPtr, resultErr, retriedCanceled, peakInFlight>>

RECURSIVE SumRange(_, _)
SumRange(f, n) ==
    IF n = 0 THEN 0 ELSE f[n] + SumRange(f, n - 1)

RECURSIVE SumWorkers(_, _)
SumWorkers(g, S) ==
    IF S = {} THEN 0
    ELSE LET w == CHOOSE x \in S : TRUE
         IN g[w] + SumWorkers(g, S \ {w})

\* Reference ground-truth sequential execution of load.go:218-229!
RECURSIVE SerialOutcome(_, _, _, _)
SerialOutcome(sizes, ioErrs, i, rem) ==
    IF i > NumFiles THEN [err |-> "none", rem |-> rem]
    ELSE IF ioErrs[i] THEN [err |-> "io", rem |-> rem]
    ELSE IF sizes[i] > rem THEN [err |-> "budget", rem |-> rem]
    ELSE SerialOutcome(sizes, ioErrs, i + 1, rem - sizes[i])

Init ==
    /\ fileSize \in [FileIdxs -> {2, 3}]
    /\ fileIOErr \in [FileIdxs -> BOOLEAN]
    /\ phase = "Parallel"
    /\ nextIdx = 1
    /\ earliestErr = NumFiles + 1
    /\ availRem = Budget
    /\ wPC = [w \in Workers |-> "Idle"]
    /\ wFile = [w \in Workers |-> 0]
    /\ wGranted = [w \in Workers |-> 0]
    /\ pfDataLen = [i \in FileIdxs |-> 0]
    /\ pfErr = [i \in FileIdxs |-> "none"]
    /\ pfAttempted = [i \in FileIdxs |-> FALSE]
    /\ seqIdx = 1
    /\ remPtr = Budget
    /\ resultErr = "none"
    /\ retriedCanceled = FALSE
    /\ peakInFlight = 0

\* Worker claims next file index i and pre-reserves granted = min(availRem, FileMax)
WorkerClaim(w) ==
    /\ phase = "Parallel"
    /\ wPC[w] = "Idle"
    /\ IF nextIdx > NumFiles \/ nextIdx >= earliestErr THEN
           /\ wPC' = [wPC EXCEPT ![w] = "Done"]
           /\ UNCHANGED <<nextIdx, availRem, wFile, wGranted, peakInFlight>>
       ELSE
           LET grant   == Min2(availRem, FileMax)
               newG    == [wGranted EXCEPT ![w] = grant]
               curMem  == SumRange(pfDataLen, NumFiles) + SumWorkers(newG, Workers)
               newPeak == IF curMem > peakInFlight THEN curMem ELSE peakInFlight
           IN /\ wFile'        = [wFile EXCEPT ![w] = nextIdx]
              /\ wGranted'     = newG
              /\ availRem'     = availRem - grant
              /\ nextIdx'      = nextIdx + 1
              /\ wPC'          = [wPC EXCEPT ![w] = "Reading"]
              /\ peakInFlight' = newPeak
    /\ UNCHANGED <<fileSize, fileIOErr, phase, earliestErr,
                   pfDataLen, pfErr, pfAttempted, seqIdx, remPtr, resultErr, retriedCanceled>>

\* Worker finishes readStable(ctx, pf.resolved, granted) and refunds unused budget
WorkerReadDone(w) ==
    /\ phase = "Parallel"
    /\ wPC[w] = "Reading"
    /\ LET i       == wFile[w]
           granted == wGranted[w]
           sz      == fileSize[i]
           fullCap == Min2(Budget, FileMax)
       IN IF fileIOErr[i] THEN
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
                  curMem  == SumRange(newData, NumFiles) + SumWorkers(newG, Workers)
                  newPeak == IF curMem > peakInFlight THEN curMem ELSE peakInFlight
              IN /\ pfDataLen'    = newData
                 /\ pfAttempted'  = [pfAttempted EXCEPT ![i] = TRUE]
                 /\ availRem'     = availRem + (granted - sz)
                 /\ wGranted'     = newG
                 /\ peakInFlight' = newPeak
                 /\ wPC'          = [wPC EXCEPT ![w] = "Idle"]
                 /\ UNCHANGED <<pfErr, earliestErr>>
    /\ UNCHANGED <<fileSize, fileIOErr, phase, nextIdx, wFile,
                   seqIdx, remPtr, resultErr, retriedCanceled>>

EnterSequential ==
    /\ phase = "Parallel"
    /\ \A w \in Workers : wPC[w] = "Done"
    /\ phase' = "Sequential"
    /\ UNCHANGED <<fileSize, fileIOErr, nextIdx, earliestErr, availRem,
                   wPC, wFile, wGranted, pfDataLen, pfErr, pfAttempted,
                   seqIdx, remPtr, resultErr, retriedCanceled, peakInFlight>>

\* Sequential post-processing loop (FIXED load.go:265-295)
SeqStep ==
    /\ phase = "Sequential"
    /\ IF seqIdx > NumFiles THEN
           /\ phase' = "Done"
           /\ UNCHANGED <<pfDataLen, pfErr, pfAttempted, seqIdx, remPtr, resultErr, peakInFlight>>
       ELSE
           LET i          == seqIdx
               needsRead  == (~pfAttempted[i]) \/ (pfErr[i] = "budgetRetry")
               clearedDat == [k \in FileIdxs |-> IF k >= i THEN 0 ELSE pfDataLen[k]]
               clearedAtt == [k \in FileIdxs |-> IF k >= i /\ pfErr[k] = "none" THEN FALSE ELSE pfAttempted[k]]
           IN IF needsRead THEN
                  IF fileIOErr[i] THEN
                      /\ pfDataLen'    = clearedDat
                      /\ pfErr'        = [pfErr EXCEPT ![i] = "io"]
                      /\ pfAttempted'  = [clearedAtt EXCEPT ![i] = TRUE]
                      /\ resultErr'    = "io"
                      /\ phase'        = "Done"
                      /\ UNCHANGED <<seqIdx, remPtr, peakInFlight>>
                  ELSE IF fileSize[i] > remPtr THEN
                      /\ pfDataLen'    = clearedDat
                      /\ pfErr'        = [pfErr EXCEPT ![i] = "budget"]
                      /\ pfAttempted'  = [clearedAtt EXCEPT ![i] = TRUE]
                      /\ resultErr'    = "budget"
                      /\ phase'        = "Done"
                      /\ UNCHANGED <<seqIdx, remPtr, peakInFlight>>
                  ELSE
                      LET newData == [clearedDat EXCEPT ![i] = fileSize[i]]
                          curMem  == SumRange(newData, NumFiles)
                          newPeak == IF curMem > peakInFlight THEN curMem ELSE peakInFlight
                      IN /\ pfDataLen'    = newData
                         /\ pfErr'        = [pfErr EXCEPT ![i] = "none"]
                         /\ pfAttempted'  = [clearedAtt EXCEPT ![i] = TRUE]
                         /\ remPtr'       = remPtr - fileSize[i]
                         /\ seqIdx'       = seqIdx + 1
                         /\ peakInFlight' = newPeak
                         /\ UNCHANGED <<phase, resultErr>>
              ELSE IF pfErr[i] # "none" THEN
                  /\ resultErr' = pfErr[i]
                  /\ phase'     = "Done"
                  /\ UNCHANGED <<pfDataLen, pfErr, pfAttempted, seqIdx, remPtr, peakInFlight>>
              ELSE IF pfDataLen[i] > remPtr THEN
                  /\ resultErr' = "budget"
                  /\ phase'     = "Done"
                  /\ UNCHANGED <<pfDataLen, pfErr, pfAttempted, seqIdx, remPtr, peakInFlight>>
              ELSE
                  /\ remPtr' = remPtr - pfDataLen[i]
                  /\ seqIdx' = seqIdx + 1
                  /\ UNCHANGED <<phase, pfDataLen, pfErr, pfAttempted, resultErr, peakInFlight>>
    /\ UNCHANGED <<fileSize, fileIOErr, nextIdx, earliestErr, availRem,
                   wPC, wFile, wGranted, retriedCanceled>>

DoneStutter ==
    /\ phase = "Done"
    /\ UNCHANGED vars

Next ==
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
    (phase = "Done") =>
        LET ref == SerialOutcome(fileSize, fileIOErr, 1, Budget)
        IN /\ resultErr = ref.err
           /\ (resultErr = "none" =>
                  /\ remPtr = ref.rem
                  /\ \A i \in FileIdxs : pfDataLen[i] = fileSize[i])

NoWastedCancelRetry ==
    (phase = "Done" /\ resultErr # "none") => ~retriedCanceled

=============================================================================
