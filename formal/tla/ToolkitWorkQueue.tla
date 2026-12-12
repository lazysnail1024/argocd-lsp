-------------------------- MODULE ToolkitWorkQueue --------------------------
(*
 * Foundation contract model for k8s-crd-toolkit/workspace.WorkQueue and
 * workspace.Membership.
 *
 * @go-contract: contracts/toolkit-design-8.md (Work lifecycle and overflow,
 *               Scan observations)
 * Models Waiting (ready + overflow + requested rerun), Running (active +
 * retired executions), Pending = Waiting \/ Running, Pop reservation uniqueness,
 * Complete releasing exact ticket, Remove preserving retired execution until
 * Complete, and Membership scan pass / observation epochs.
 *)
EXTENDS Naturals, FiniteSets

\* Priorities: 0 = Current, 1 = Related, 2 = Background (lower value = higher priority).
PrioCurrent    == 0
PrioRelated    == 1
PrioBackground == 2

\* WorkQueue state shape:
\*   waiting     : [URI -> [active: BOOLEAN, prio: 0..2]]
\*   running     : [URI -> [active: BOOLEAN, ticket: Nat, retired: BOOLEAN]]
\*   nextTkt     : Nat
WQInit(URIs) ==
    [ waiting |-> [u \in URIs |-> [active |-> FALSE, prio |-> PrioBackground]],
      running |-> [u \in URIs |-> [active |-> FALSE, ticket |-> 0, retired |-> FALSE]],
      nextTkt |-> 1 ]

WQWaiting(q, u) == q.waiting[u].active
WQRunning(q, u) == q.running[u].active
WQPending(q, u) == WQWaiting(q, u) \/ WQRunning(q, u)

WQOutstandingCount(q, URIs) ==
    Cardinality({u \in URIs : WQPending(q, u)})

\* Ready set: waiting URIs that are NOT currently running (running URIs defer rerun until Complete).
WQPoppable(q, URIs) ==
    {u \in URIs : q.waiting[u].active /\ ~q.running[u].active}

\* Backlog includes deferred reruns for running URIs (contract line 439).
WQHasBacklog(q, URIs, readyCap) ==
    \/ Cardinality({u \in URIs : q.waiting[u].active /\ q.running[u].active}) > 0
    \/ Cardinality(WQPoppable(q, URIs)) > readyCap

\* Put coalesces waiting notifications, preserving highest priority (min numeric value).
\* Only distinct outstanding capacity exhaustion returns ErrLimit.
WQPut(q, URIs, u, prio, outstandingCap) ==
    IF (~WQPending(q, u)) /\ (WQOutstandingCount(q, URIs) >= outstandingCap) THEN
        [ok |-> FALSE, err |-> "ErrLimit", q |-> q]
    ELSE
        LET newPrio == IF q.waiting[u].active /\ q.waiting[u].prio < prio
                       THEN q.waiting[u].prio
                       ELSE prio
            nq      == [q EXCEPT !.waiting[u] = [active |-> TRUE, prio |-> newPrio]]
        IN [ok |-> TRUE, err |-> "OK", q |-> nq]

\* Pop takes a single execution reservation for u \in WQPoppable(q, URIs).
\* Non-determinism over poppable URIs is controlled by the caller action (over-approximates 8:4:1 WRR).
WQPop(q, u) ==
    LET tkt == q.nextTkt
        nq  == [q EXCEPT
                    !.waiting[u] = [active |-> FALSE, prio |-> PrioBackground],
                    !.running[u] = [active |-> TRUE, ticket |-> tkt, retired |-> FALSE],
                    !.nextTkt    = tkt + 1]
    IN [ticket |-> tkt, q |-> nq]

\* Complete consumes the exact reservation ticket.
\* If retired by Remove, returns ok=FALSE while releasing the slot; never discards newer waiting rerun.
WQComplete(q, u, ticket) ==
    IF q.running[u].active /\ q.running[u].ticket = ticket THEN
        LET wasRetired == q.running[u].retired
            nq         == [q EXCEPT !.running[u] = [active |-> FALSE, ticket |-> 0, retired |-> FALSE]]
        IN [ok |-> ~wasRetired, q |-> nq]
    ELSE
        [ok |-> FALSE, q |-> q]

\* Remove discards unstarted notifications; active execution becomes retired until Complete.
WQRemove(q, u) ==
    [q EXCEPT
        !.waiting[u] = [active |-> FALSE, prio |-> PrioBackground],
        !.running[u] = IF q.running[u].active
                       THEN [q.running[u] EXCEPT !.retired = TRUE]
                       ELSE q.running[u]]

-----------------------------------------------------------------------------
\* Membership scan pass observation model (contract lines 443-449).
\*   currentPass  : Nat (0 means no pass started)
\*   finishedPass : Nat (last pass that finished with complete=TRUE)
\*   passActive   : BOOLEAN

MembershipInit ==
    [currentPass |-> 0, finishedPass |-> 0, active |-> FALSE]

MembershipStart(m) ==
    LET p == m.currentPass + 1
    IN [pass |-> p, m |-> [currentPass |-> p, finishedPass |-> 0, active |-> TRUE]]

MembershipObserve(m) == m.currentPass

MembershipSeen(m, obs) ==
    (m.currentPass > 0) /\ (obs = m.currentPass)

MembershipFinish(m, pass, complete) ==
    IF m.active /\ (m.currentPass = pass) /\ complete THEN
        [ok |-> TRUE, m |-> [currentPass |-> m.currentPass, finishedPass |-> pass, active |-> FALSE]]
    ELSE IF m.active /\ (m.currentPass = pass) THEN
        [ok |-> FALSE, m |-> [m EXCEPT !.active = FALSE]]
    ELSE
        [ok |-> FALSE, m |-> m]

MembershipMissing(m, pass, obs) ==
    (m.finishedPass = pass) /\ (pass > 0) /\ (obs < pass)

=============================================================================
