----------------------- MODULE ToolkitWorkQueueCheck ------------------------
(*
 * Standalone TLC verification harness for ToolkitWorkQueue.tla (WorkQueue + Membership).
 * Verifies priority coalescing, single-run URI exclusion, retired execution release
 * without discarding newer reruns, outstanding capacity bounds, and Membership missing sweep.
 *)
EXTENDS Naturals, FiniteSets, ToolkitWorkQueue

CONSTANTS
    URIs,
    OutstandingCap,
    MaxTickets,
    MaxPass

VARIABLES
    q,
    mem,
    seen,           \* [URIs -> Nat]
    activePass,
    contractOK

vars == <<q, mem, seen, activePass, contractOK>>

Init ==
    /\ q = WQInit(URIs)
    /\ mem = MembershipInit
    /\ seen = [u \in URIs |-> 0]
    /\ activePass = 0
    /\ contractOK = TRUE

OpPut(u, prio) ==
    /\ prio \in {PrioCurrent, PrioRelated, PrioBackground}
    /\ LET r == WQPut(q, URIs, u, prio, OutstandingCap)
           \* Coalescing must never downgrade an already-waiting URI's priority.
           prioCheck == (r.ok /\ q.waiting[u].active) => (r.q.waiting[u].prio <= q.waiting[u].prio)
       IN /\ q' = r.q
          /\ contractOK' = (contractOK /\ prioCheck)
          /\ UNCHANGED <<mem, seen, activePass>>

OpPop(u) ==
    /\ q.nextTkt <= MaxTickets
    /\ u \in WQPoppable(q, URIs)
    /\ LET r == WQPop(q, u)
       IN /\ q' = r.q
          /\ UNCHANGED <<mem, seen, activePass, contractOK>>

OpComplete(u) ==
    /\ q.running[u].active
    /\ LET wasWaiting == q.waiting[u].active
           wasRetired == q.running[u].retired
           r          == WQComplete(q, u, q.running[u].ticket)
           \* Retired execution returns ok=FALSE; any newer waiting rerun is preserved!
           compCheck  == (r.ok <=> ~wasRetired) /\ (r.q.waiting[u].active <=> wasWaiting)
       IN /\ q' = r.q
          /\ contractOK' = (contractOK /\ compCheck)
          /\ UNCHANGED <<mem, seen, activePass>>

OpRemove(u) ==
    /\ q' = WQRemove(q, u)
    /\ UNCHANGED <<mem, seen, activePass, contractOK>>

OpMemStart ==
    /\ mem.currentPass < MaxPass
    /\ LET st == MembershipStart(mem)
       IN /\ mem' = st.m
          /\ activePass' = st.pass
          /\ UNCHANGED <<q, seen, contractOK>>

OpMemObserve(u) ==
    /\ mem.currentPass > 0
    /\ seen' = [seen EXCEPT ![u] = MembershipObserve(mem)]
    /\ UNCHANGED <<q, mem, activePass, contractOK>>

OpMemFinish(complete) ==
    /\ mem.active
    /\ complete \in BOOLEAN
    /\ LET fin == MembershipFinish(mem, activePass, complete)
           missCheck == \A u \in URIs :
                            MembershipMissing(fin.m, activePass, seen[u]) =>
                                (complete /\ seen[u] < activePass)
       IN /\ mem' = fin.m
          /\ contractOK' = (contractOK /\ missCheck)
          /\ UNCHANGED <<q, seen, activePass>>

DoneStutter ==
    /\ q.nextTkt > MaxTickets
    /\ mem.currentPass = MaxPass
    /\ ~mem.active
    /\ \A u \in URIs : ~q.running[u].active
    /\ UNCHANGED vars

Next ==
    \/ \E u \in URIs, p \in {PrioCurrent, PrioRelated, PrioBackground} : OpPut(u, p)
    \/ \E u \in URIs : OpPop(u)
    \/ \E u \in URIs : OpComplete(u)
    \/ \E u \in URIs : OpRemove(u)
    \/ OpMemStart
    \/ \E u \in URIs : OpMemObserve(u)
    \/ \E c \in BOOLEAN : OpMemFinish(c)
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

\* INVARIANTS
OutstandingBounded ==
    WQOutstandingCount(q, URIs) <= OutstandingCap

RetiredRequiresRunning ==
    \A u \in URIs : q.running[u].retired => q.running[u].active

UpstreamWQContract == contractOK

=============================================================================
