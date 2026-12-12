----------------------- MODULE ToolkitDocumentsCheck ------------------------
(*
 * Standalone TLC verification harness for ToolkitDocuments.tla.
 * Verifies single-serial allocation across Open/Change/BeginRead, admit(Entries)
 * precedence over ErrOverlay, unconditional ticket consumption in PublishRead,
 * and strict openBytes / entries capacity bounds.
 *)
EXTENDS Naturals, FiniteSets, ToolkitDocuments

CONSTANTS
    URIs,
    MaxEntries,
    MaxFileBytes,
    MaxOpenBytes,
    MaxSerial

VARIABLES
    docs,
    heldTickets,    \* [URIs -> SUBSET (1..MaxSerial)] (includes stale tickets)
    lastErr,
    checkedPrecedence

vars == <<docs, heldTickets, lastErr, checkedPrecedence>>

Init ==
    /\ docs = DocsInit(URIs, "none")
    /\ heldTickets = [u \in URIs |-> {}]
    /\ lastErr = "OK"
    /\ checkedPrecedence = TRUE

OpOpen(u, sz) ==
    /\ docs.serial < MaxSerial
    /\ sz \in {1, MaxFileBytes + 1}
    /\ LET r == DocsOpen(docs, URIs, u, "txt", sz, MaxEntries, MaxFileBytes, MaxOpenBytes)
           \* Verify Entries limit is checked BEFORE ErrOverlay when u is untracked and table full.
           precOK == (~docs.open[u].present /\ ~docs.pending[u].active /\ DocsEntriesCount(docs, URIs) >= MaxEntries)
                     => (r.err = "ErrLimit")
       IN /\ docs' = r.docs
          /\ lastErr' = r.err
          /\ checkedPrecedence' = (checkedPrecedence /\ precOK)
          /\ UNCHANGED heldTickets

OpChange(u, baseRev, sz) ==
    /\ docs.serial < MaxSerial
    /\ baseRev \in {docs.open[u].rev, 0}
    /\ sz \in {1, MaxFileBytes + 1}
    /\ LET r == DocsChange(docs, u, baseRev, "txt2", sz, MaxFileBytes, MaxOpenBytes)
       IN /\ docs' = r.docs
          /\ lastErr' = r.err
          /\ UNCHANGED <<heldTickets, checkedPrecedence>>

OpBeginRead(u) ==
    /\ docs.serial < MaxSerial
    /\ LET r == DocsBeginRead(docs, URIs, u, MaxEntries)
           precOK == (~docs.open[u].present /\ ~docs.pending[u].active /\ DocsEntriesCount(docs, URIs) >= MaxEntries)
                     => (r.err = "ErrLimit")
       IN /\ docs' = r.docs
          /\ heldTickets' = IF r.ok THEN [heldTickets EXCEPT ![u] = @ \cup {r.ticket}] ELSE heldTickets
          /\ lastErr' = r.err
          /\ checkedPrecedence' = (checkedPrecedence /\ precOK)

OpPublishRead(u, tkt, sz) ==
    /\ tkt \in heldTickets[u]
    /\ sz \in {1, MaxFileBytes + 1}
    /\ LET r == DocsPublishRead(docs, u, tkt, sz, MaxFileBytes)
           \* PublishRead must NEVER advance serial; on matching ticket it always clears pending[u].
           serialUnchanged == r.docs.serial = docs.serial
           revMatchesTkt   == r.ok => (r.rev = tkt)
           consumedOnLimit == (r.err = "ErrLimit") => ~r.docs.pending[u].active
       IN /\ docs' = r.docs
          /\ heldTickets' = [heldTickets EXCEPT ![u] = @ \ {tkt}]
          /\ lastErr' = r.err
          /\ checkedPrecedence' = (checkedPrecedence /\ serialUnchanged /\ revMatchesTkt /\ consumedOnLimit)

OpDiscardRead(u, tkt) ==
    /\ tkt \in heldTickets[u]
    /\ LET r == DocsDiscardRead(docs, u, tkt)
       IN /\ docs' = r.docs
          /\ heldTickets' = [heldTickets EXCEPT ![u] = @ \ {tkt}]
          /\ lastErr' = "OK"
          /\ UNCHANGED checkedPrecedence

OpInvalidate(u) ==
    /\ docs' = DocsInvalidate(docs, u)
    /\ lastErr' = "OK"
    /\ UNCHANGED <<heldTickets, checkedPrecedence>>

OpClose(u) ==
    /\ LET r == DocsClose(docs, u, "none")
       IN /\ docs' = r.docs
          /\ lastErr' = "OK"
          /\ UNCHANGED <<heldTickets, checkedPrecedence>>

DoneStutter ==
    /\ docs.serial = MaxSerial
    /\ UNCHANGED vars

Next ==
    \/ \E u \in URIs, sz \in {1, MaxFileBytes + 1} : OpOpen(u, sz)
    \/ \E u \in URIs : \E b \in {0, docs.open[u].rev}, sz \in {1, MaxFileBytes + 1} : OpChange(u, b, sz)
    \/ \E u \in URIs : OpBeginRead(u)
    \/ \E u \in URIs : \E t \in heldTickets[u], sz \in {1, MaxFileBytes + 1} : OpPublishRead(u, t, sz)
    \/ \E u \in URIs : \E t \in heldTickets[u] : OpDiscardRead(u, t)
    \/ \E u \in URIs : OpInvalidate(u)
    \/ \E u \in URIs : OpClose(u)
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

\* INVARIANTS
EntriesBounded == DocsEntriesCount(docs, URIs) <= MaxEntries

OpenBytesExact ==
    LET RECURSIVE SumOpen(_)
        SumOpen(S) ==
            IF S = {} THEN 0
            ELSE LET u == CHOOSE x \in S : TRUE
                 IN (IF docs.open[u].present THEN docs.open[u].size ELSE 0) + SumOpen(S \ {u})
    IN /\ docs.openBytes = SumOpen(URIs)
       /\ docs.openBytes <= MaxOpenBytes

OverlayExcludesPending ==
    \A u \in URIs : ~(docs.open[u].present /\ docs.pending[u].active)

RevisionsBoundedBySerial ==
    \A u \in URIs :
        /\ (docs.open[u].present => (docs.open[u].rev >= 1 /\ docs.open[u].rev <= docs.serial))
        /\ (docs.pending[u].active => (docs.pending[u].ticket >= 1 /\ docs.pending[u].ticket <= docs.serial))

UpstreamContractChecks == checkedPrecedence

=============================================================================
