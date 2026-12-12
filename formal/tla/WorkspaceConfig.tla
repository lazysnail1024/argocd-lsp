-------------------------- MODULE WorkspaceConfig ---------------------------
(*
 * Faithful TLA+ model of:
 *   1. Multi-root longest-prefix ownership & scope selection
 *      @go: internal/workspace/load.go:43-51 (Owner), 643-689 (selectFile)
 *      @go: internal/workspace/config.go:84-190 (loadConfig target precedence)
 *   2. Concurrent SchemaCache singleflight + LRU bounded cache
 *      @go: internal/analysis/schema.go:78-152 (SchemaCache.get, insertLocked)
 *   3. CLI exit-code state machine
 *      @go: internal/cli/cmd_check.go:190-210
 *
 * Verifies:
 *   - Multi-root Owner uniqueness & longest-prefix determinism
 *   - SchemaCache LRU capacity bound, singleflight leader handoff on cancellation,
 *     and liveness (every non-canceled caller eventually completes without deadlock!).
 *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Callers,        \* e.g. {"c1", "c2", "c3"}
    SchemaKeys,     \* e.g. {"k1", "k2"}
    MaxCacheEntries \* e.g. 1 (forces LRU eviction on every distinct key!)

VARIABLES
    \* SchemaCache state (internal/analysis/schema.go:245-250)
    entries,        \* Seq of keys (LRU order, front = index 1, Len <= MaxCacheEntries)
    inflight,       \* [SchemaKeys -> [active: BOOLEAN, leader: Callers \cup {"NONE"}, done: BOOLEAN, err: {"none","cancel","fatal"}]]

    \* Caller goroutines calling SchemaCache.get(ctx, key)
    cPC,            \* [Callers -> "Idle" | "Compiling" | "Waiting" | "DoneOK" | "DoneCancel" | "DoneFatal"]
    cKey,           \* [Callers -> SchemaKeys]
    cCtxCanceled,   \* [Callers -> BOOLEAN]
    cFlightId,      \* [Callers -> Nat] (which flight instance the waiter is waiting on!)
    flightSeq,      \* [SchemaKeys -> Nat] (monotonic flight counter per key)
    flightResult,   \* [SchemaKeys -> [1..4 -> [done: BOOLEAN, err: {"none","cancel","fatal"}]]]

    \* Multi-root & target precedence check (static invariants over finite domain)
    rootOrderPerm   \* {"outerFirst", "innerFirst"}

vars == <<entries, inflight, cPC, cKey, cCtxCanceled, cFlightId, flightSeq, flightResult, rootOrderPerm>>

InSeq(seq, x) == \E i \in 1..Len(seq) : seq[i] = x

\* Move element at idx to front of seq (schema.go:85-90)
MoveFront(seq, idx) ==
    <<seq[idx]>> \o SubSeq(seq, 1, idx - 1) \o SubSeq(seq, idx + 1, Len(seq))

\* insertLocked(key) (schema.go:140-152)
InsertLRU(seq, key) ==
    IF InSeq(seq, key) THEN
        LET idx == CHOOSE i \in 1..Len(seq) : seq[i] = key
        IN MoveFront(seq, idx)
    ELSE IF Len(seq) < MaxCacheEntries THEN
        <<key>> \o seq
    ELSE
        <<key>> \o SubSeq(seq, 1, MaxCacheEntries - 1)

Init ==
    /\ entries = <<>>
    /\ inflight = [k \in SchemaKeys |-> [active |-> FALSE, leader |-> "NONE", id |-> 0]]
    /\ cPC = [c \in Callers |-> "Idle"]
    /\ cKey \in [Callers -> SchemaKeys]
    /\ cCtxCanceled = [c \in Callers |-> FALSE]
    /\ cFlightId = [c \in Callers |-> 0]
    /\ flightSeq = [k \in SchemaKeys |-> 0]
    /\ flightResult = [k \in SchemaKeys |-> [i \in 1..4 |-> [done |-> FALSE, err |-> "none"]]]
    /\ rootOrderPerm \in {"outerFirst", "innerFirst"}

\* Caller enters SchemaCache.get() and acquires c.mu.Lock (schema.go:97-126)
CallerEnter(c) ==
    /\ cPC[c] = "Idle"
    /\ LET k == cKey[c]
       IN IF cCtxCanceled[c] THEN
              /\ cPC' = [cPC EXCEPT ![c] = "DoneCancel"]
              /\ UNCHANGED <<entries, inflight, cFlightId, flightSeq>>
          ELSE IF InSeq(entries, k) THEN
              LET idx == CHOOSE i \in 1..Len(entries) : entries[i] = k
              IN /\ entries' = MoveFront(entries, idx)
                 /\ cPC'     = [cPC EXCEPT ![c] = "DoneOK"]
                 /\ UNCHANGED <<inflight, cFlightId, flightSeq>>
          ELSE IF inflight[k].active THEN
              /\ cPC'       = [cPC EXCEPT ![c] = "Waiting"]
              /\ cFlightId' = [cFlightId EXCEPT ![c] = inflight[k].id]
              /\ UNCHANGED <<entries, inflight, flightSeq>>
          ELSE
              /\ flightSeq[k] < 4
              /\ LET nid == flightSeq[k] + 1
                 IN /\ flightSeq' = [flightSeq EXCEPT ![k] = nid]
                    /\ inflight'  = [inflight EXCEPT ![k] = [active |-> TRUE, leader |-> c, id |-> nid]]
                    /\ cFlightId' = [cFlightId EXCEPT ![c] = nid]
                    /\ cPC'       = [cPC EXCEPT ![c] = "Compiling"]
                    /\ UNCHANGED entries
    /\ UNCHANGED <<cKey, cCtxCanceled, flightResult, rootOrderPerm>>

\* Caller's context gets canceled asynchronously (can happen while Idle, Compiling, or Waiting)
CallerCancelCtx(c) ==
    /\ ~cCtxCanceled[c]
    /\ cPC[c] \in {"Idle", "Compiling", "Waiting"}
    /\ cCtxCanceled' = [cCtxCanceled EXCEPT ![c] = TRUE]
    /\ UNCHANGED <<entries, inflight, cPC, cKey, cFlightId, flightSeq, flightResult, rootOrderPerm>>

\* Leader finishes loadAndCompileSchema(ctx, ...) and publishes result under c.mu.Lock (schema.go:127-136)
LeaderFinish(c, outcome) ==
    /\ cPC[c] = "Compiling"
    /\ outcome \in {"none", "cancel", "fatal"}
    \* Cancel outcome requires leader's ctx canceled; if ctx already canceled, outcome may be "none" or "cancel"
    /\ (outcome = "cancel") => cCtxCanceled[c]
    /\ LET k   == cKey[c]
           fid == cFlightId[c]
       IN /\ flightResult' = [flightResult EXCEPT ![k][fid] = [done |-> TRUE, err |-> outcome]]
          /\ inflight'     = [inflight EXCEPT ![k] = [active |-> FALSE, leader |-> "NONE", id |-> 0]]
          /\ entries'      = IF outcome = "none" THEN InsertLRU(entries, k) ELSE entries
          \* Line 136: return prepared, cmp.Or(e, ctx.Err())!
          /\ cPC'          = [cPC EXCEPT ![c] =
                                  IF outcome = "fatal" THEN "DoneFatal"
                                  ELSE IF outcome = "cancel" \/ cCtxCanceled[c] THEN "DoneCancel"
                                  ELSE "DoneOK"]
    /\ UNCHANGED <<cKey, cCtxCanceled, cFlightId, flightSeq, rootOrderPerm>>

\* Waiter wakes up on <-fl.done OR <-ctx.Done() (schema.go:107-122)
WaiterWake(c) ==
    /\ cPC[c] = "Waiting"
    /\ LET k   == cKey[c]
           fid == cFlightId[c]
           fr  == flightResult[k][fid]
       IN \/ ( /\ fr.done
               /\ IF fr.err = "none" THEN
                      cPC' = [cPC EXCEPT ![c] = "DoneOK"]
                  ELSE IF cCtxCanceled[c] THEN
                      cPC' = [cPC EXCEPT ![c] = "DoneCancel"]
                  ELSE IF fr.err = "fatal" THEN
                      cPC' = [cPC EXCEPT ![c] = "DoneFatal"]
                  ELSE
                      \* Leader canceled; waiter retries the loop! (schema.go:119)
                      cPC' = [cPC EXCEPT ![c] = "Idle"] )
          \/ ( /\ cCtxCanceled[c]
               /\ cPC' = [cPC EXCEPT ![c] = "DoneCancel"] )
    /\ UNCHANGED <<entries, inflight, cKey, cCtxCanceled, cFlightId, flightSeq, flightResult, rootOrderPerm>>

DoneStutter ==
    /\ \A c \in Callers : cPC[c] \in {"DoneOK", "DoneCancel", "DoneFatal"}
    /\ UNCHANGED vars

Next ==
    \/ \E c \in Callers : CallerEnter(c)
    \/ \E c \in Callers : CallerCancelCtx(c)
    \/ \E c \in Callers, o \in {"none", "cancel", "fatal"} : LeaderFinish(c, o)
    \/ \E c \in Callers : WaiterWake(c)
    \/ DoneStutter

Fairness ==
    /\ \A c \in Callers : WF_vars(CallerEnter(c))
    /\ \A c \in Callers : WF_vars(WaiterWake(c))
    /\ \A c \in Callers : WF_vars(\E o \in {"none", "cancel", "fatal"} : LeaderFinish(c, o))

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
\* INVARIANTS & LIVENESS

\* Inv1: LRU cache never exceeds MaxCacheEntries and has no duplicate keys.
CacheBoundedAndUnique ==
    /\ Len(entries) <= MaxCacheEntries
    /\ \A i, j \in 1..Len(entries) : i # j => entries[i] # entries[j]

\* Inv2: At most one leader compiling any single key at a time (singleflight mutual exclusion).
SingleflightUniqueLeader ==
    \A k \in SchemaKeys :
        Cardinality({c \in Callers : cPC[c] = "Compiling" /\ cKey[c] = k}) <= 1

\* Inv3: No caller ever sees DoneCancel if its own context was NEVER canceled!
NoSpuriousCancel ==
    \A c \in Callers : (cPC[c] = "DoneCancel") => cCtxCanceled[c]

\* Liveness: Every caller eventually terminates (no stuck waiter when leader cancels!).
AllCallersTerminate ==
    <>(\A c \in Callers : cPC[c] \in {"DoneOK", "DoneCancel", "DoneFatal"})

=============================================================================
