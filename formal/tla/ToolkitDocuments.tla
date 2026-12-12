-------------------------- MODULE ToolkitDocuments --------------------------
(*
 * Foundation contract model for k8s-crd-toolkit/workspace.Documents.
 *
 * @go-contract: contracts/toolkit-design-8.md (Authoritative input lifecycle)
 * Models open overlays, monotonic cross-lifetime revisions, disk ReadTickets
 * (BeginRead / PublishRead / DiscardRead), Invalidate vs DiscardRead separation,
 * Close, and FileBytes / OpenBytes / Entries limits.
 *)
EXTENDS Naturals, FiniteSets

\* State shape (record):
\*   open      : [URI -> [present: BOOLEAN, rev: Nat, content: Content, size: Nat]]
\*   pending   : [URI -> [active: BOOLEAN, ticket: Nat]]
\*   nextRev   : Nat
\*   nextTkt   : Nat
\*   openBytes : Nat

DocsInit(URIs, EmptyContent) ==
    [ open      |-> [u \in URIs |-> [present |-> FALSE, rev |-> 0, content |-> EmptyContent, size |-> 0]],
      pending   |-> [u \in URIs |-> [active |-> FALSE, ticket |-> 0]],
      nextRev   |-> 1,
      nextTkt   |-> 1,
      openBytes |-> 0 ]

DocsEntriesCount(d, URIs) ==
    Cardinality({u \in URIs : d.open[u].present \/ d.pending[u].active})

\* Open establishes an authoritative overlay and revokes earlier disk reads.
\* Returns [ok: BOOLEAN, err: String, rev: Nat, docs: State]
DocsOpen(d, URIs, u, content, sz, maxEntries, maxFileBytes, maxOpenBytes) ==
    IF d.open[u].present THEN
        [ok |-> FALSE, err |-> "ErrOverlay", rev |-> 0, docs |-> d]
    ELSE IF sz > maxFileBytes \/ d.openBytes + sz > maxOpenBytes THEN
        [ok |-> FALSE, err |-> "ErrLimit", rev |-> 0, docs |-> d]
    ELSE IF (~d.pending[u].active) /\ (DocsEntriesCount(d, URIs) >= maxEntries) THEN
        [ok |-> FALSE, err |-> "ErrLimit", rev |-> 0, docs |-> d]
    ELSE
        LET rev == d.nextRev
            nd  == [d EXCEPT
                        !.open[u]    = [present |-> TRUE, rev |-> rev, content |-> content, size |-> sz],
                        !.pending[u] = [active |-> FALSE, ticket |-> 0],
                        !.nextRev    = rev + 1,
                        !.openBytes  = d.openBytes + sz]
        IN [ok |-> TRUE, err |-> "OK", rev |-> rev, docs |-> nd]

\* Change atomically replaces an open buffer if baseRev matches and fits budgets.
DocsChange(d, u, baseRev, content, sz, maxFileBytes, maxOpenBytes) ==
    IF ~d.open[u].present \/ d.open[u].rev # baseRev THEN
        [ok |-> FALSE, err |-> "ErrStale", rev |-> 0, docs |-> d]
    ELSE IF sz > maxFileBytes \/ (d.openBytes - d.open[u].size + sz) > maxOpenBytes THEN
        [ok |-> FALSE, err |-> "ErrLimit", rev |-> 0, docs |-> d]
    ELSE
        LET rev == d.nextRev
            nd  == [d EXCEPT
                        !.open[u]   = [present |-> TRUE, rev |-> rev, content |-> content, size |-> sz],
                        !.nextRev   = rev + 1,
                        !.openBytes = d.openBytes - d.open[u].size + sz]
        IN [ok |-> TRUE, err |-> "OK", rev |-> rev, docs |-> nd]

\* BeginRead reserves the newest disk read unless a buffer is open.
\* Supersedes any earlier pending read for the same URI.
DocsBeginRead(d, URIs, u, maxEntries) ==
    IF d.open[u].present THEN
        [ok |-> FALSE, err |-> "ErrOverlay", ticket |-> 0, docs |-> d]
    ELSE IF (~d.pending[u].active) /\ (DocsEntriesCount(d, URIs) >= maxEntries) THEN
        [ok |-> FALSE, err |-> "ErrLimit", ticket |-> 0, docs |-> d]
    ELSE
        LET tkt == d.nextTkt
            nd  == [d EXCEPT
                        !.pending[u] = [active |-> TRUE, ticket |-> tkt],
                        !.nextTkt    = tkt + 1]
        IN [ok |-> TRUE, err |-> "OK", ticket |-> tkt, docs |-> nd]

\* PublishRead consumes a matching ticket and allocates a monotonic revision.
\* Note: even on FileBytes error, a valid ticket is consumed (contract line 425).
DocsPublishRead(d, u, ticket, sz, maxFileBytes) ==
    IF d.open[u].present \/ ~d.pending[u].active \/ d.pending[u].ticket # ticket THEN
        [ok |-> FALSE, err |-> "ErrStale", rev |-> 0, docs |-> d]
    ELSE IF sz > maxFileBytes THEN
        LET nd == [d EXCEPT !.pending[u] = [active |-> FALSE, ticket |-> 0]]
        IN [ok |-> FALSE, err |-> "ErrLimit", rev |-> 0, docs |-> nd]
    ELSE
        LET rev == d.nextRev
            nd  == [d EXCEPT
                        !.pending[u] = [active |-> FALSE, ticket |-> 0],
                        !.nextRev    = rev + 1]
        IN [ok |-> TRUE, err |-> "OK", rev |-> rev, docs |-> nd]

\* DiscardRead releases ONLY a still-matching pending read; stale tickets do nothing.
DocsDiscardRead(d, u, ticket) ==
    IF d.pending[u].active /\ d.pending[u].ticket = ticket THEN
        [released |-> TRUE,
         docs     |-> [d EXCEPT !.pending[u] = [active |-> FALSE, ticket |-> 0]]]
    ELSE
        [released |-> FALSE, docs |-> d]

\* Invalidate revokes any pending disk read; open overlay remains authoritative.
DocsInvalidate(d, u) ==
    [d EXCEPT !.pending[u] = [active |-> FALSE, ticket |-> 0]]

\* Close releases the open overlay and revokes pending reads.
DocsClose(d, u, EmptyContent) ==
    IF d.open[u].present THEN
        [existed |-> TRUE,
         docs    |-> [d EXCEPT
                         !.open[u]    = [present |-> FALSE, rev |-> 0, content |-> EmptyContent, size |-> 0],
                         !.pending[u] = [active |-> FALSE, ticket |-> 0],
                         !.openBytes  = d.openBytes - d.open[u].size]]
    ELSE
        [existed |-> FALSE,
         docs    |-> [d EXCEPT !.pending[u] = [active |-> FALSE, ticket |-> 0]]]

=============================================================================
