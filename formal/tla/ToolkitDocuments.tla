-------------------------- MODULE ToolkitDocuments --------------------------
(*
 * Foundation contract model for k8s-crd-toolkit/workspace.Documents
 * aligned to k8s-crd-toolkit v0.0.1-alpha.7 (workspace/documents.go).
 *
 * Authoritative upstream semantics:
 *   - Single monotonic `serial` counter serves Open, Change, and BeginRead.
 *   - `admit(uri)` (Entries capacity check) runs BEFORE `ErrOverlay`.
 *   - BeginRead allocates its candidate snapshot revision `serial + 1` at
 *     read start and embeds it in the ReadTicket.
 *   - PublishRead consumes a matching ticket unconditionally (even on
 *     FileBytes ErrLimit) and publishes with the pre-allocated ticket serial.
 *)
EXTENDS Naturals, FiniteSets

\* State shape (record):
\*   open      : [URI -> [present: BOOLEAN, rev: Nat, content: Content, size: Nat]]
\*   pending   : [URI -> [active: BOOLEAN, ticket: Nat]]
\*   serial    : Nat (single monotonic counter; starts at 0, first allocated rev is 1)
\*   openBytes : Nat

DocsInit(URIs, EmptyContent) ==
    [ open      |-> [u \in URIs |-> [present |-> FALSE, rev |-> 0, content |-> EmptyContent, size |-> 0]],
      pending   |-> [u \in URIs |-> [active |-> FALSE, ticket |-> 0]],
      serial    |-> 0,
      openBytes |-> 0 ]

DocsEntriesCount(d, URIs) ==
    Cardinality({u \in URIs : d.open[u].present \/ d.pending[u].active})

\* admit(uri): returns TRUE iff uri is already tracked or entries < maxEntries.
DocsAdmit(d, URIs, u, maxEntries) ==
    d.open[u].present \/ d.pending[u].active \/ (DocsEntriesCount(d, URIs) < maxEntries)

\* Open establishes an authoritative overlay and revokes earlier disk reads.
\* Error priority matches workspace/documents.go:63-75: admit (Entries) -> ErrOverlay -> FileBytes/OpenBytes.
DocsOpen(d, URIs, u, content, sz, maxEntries, maxFileBytes, maxOpenBytes) ==
    IF ~DocsAdmit(d, URIs, u, maxEntries) THEN
        [ok |-> FALSE, err |-> "ErrLimit", rev |-> 0, docs |-> d]
    ELSE IF d.open[u].present THEN
        [ok |-> FALSE, err |-> "ErrOverlay", rev |-> 0, docs |-> d]
    ELSE IF sz > maxFileBytes \/ d.openBytes + sz > maxOpenBytes THEN
        [ok |-> FALSE, err |-> "ErrLimit", rev |-> 0, docs |-> d]
    ELSE
        LET rev == d.serial + 1
            nd  == [d EXCEPT
                        !.open[u]    = [present |-> TRUE, rev |-> rev, content |-> content, size |-> sz],
                        !.pending[u] = [active |-> FALSE, ticket |-> 0],
                        !.serial     = rev,
                        !.openBytes  = d.openBytes + sz]
        IN [ok |-> TRUE, err |-> "OK", rev |-> rev, docs |-> nd]

\* Change atomically replaces an open buffer if baseRev matches and fits budgets.
DocsChange(d, u, baseRev, content, sz, maxFileBytes, maxOpenBytes) ==
    IF ~d.open[u].present \/ d.open[u].rev # baseRev THEN
        [ok |-> FALSE, err |-> "ErrStale", rev |-> 0, docs |-> d]
    ELSE IF sz > maxFileBytes \/ (d.openBytes - d.open[u].size + sz) > maxOpenBytes THEN
        [ok |-> FALSE, err |-> "ErrLimit", rev |-> 0, docs |-> d]
    ELSE
        LET rev == d.serial + 1
            nd  == [d EXCEPT
                        !.open[u]   = [present |-> TRUE, rev |-> rev, content |-> content, size |-> sz],
                        !.serial    = rev,
                        !.openBytes = d.openBytes - d.open[u].size + sz]
        IN [ok |-> TRUE, err |-> "OK", rev |-> rev, docs |-> nd]

\* BeginRead reserves the newest disk read and allocates its candidate revision
\* from the single `serial` counter. Error priority: admit (Entries) -> ErrOverlay.
DocsBeginRead(d, URIs, u, maxEntries) ==
    IF ~DocsAdmit(d, URIs, u, maxEntries) THEN
        [ok |-> FALSE, err |-> "ErrLimit", ticket |-> 0, docs |-> d]
    ELSE IF d.open[u].present THEN
        [ok |-> FALSE, err |-> "ErrOverlay", ticket |-> 0, docs |-> d]
    ELSE
        LET tkt == d.serial + 1
            nd  == [d EXCEPT
                        !.pending[u] = [active |-> TRUE, ticket |-> tkt],
                        !.serial     = tkt]
        IN [ok |-> TRUE, err |-> "OK", ticket |-> tkt, docs |-> nd]

\* PublishRead consumes a matching ticket unconditionally and publishes with
\* the pre-allocated ticket serial (does NOT allocate a second serial).
DocsPublishRead(d, u, ticket, sz, maxFileBytes) ==
    IF d.open[u].present \/ ~d.pending[u].active \/ ticket = 0 \/ d.pending[u].ticket # ticket THEN
        [ok |-> FALSE, err |-> "ErrStale", rev |-> 0, docs |-> d]
    ELSE
        LET nd == [d EXCEPT !.pending[u] = [active |-> FALSE, ticket |-> 0]]
        IN IF sz > maxFileBytes THEN
               [ok |-> FALSE, err |-> "ErrLimit", rev |-> 0, docs |-> nd]
           ELSE
               [ok |-> TRUE, err |-> "OK", rev |-> ticket, docs |-> nd]

\* DiscardRead releases ONLY a still-matching pending read; stale tickets do nothing.
DocsDiscardRead(d, u, ticket) ==
    IF ~d.open[u].present /\ d.pending[u].active /\ ticket # 0 /\ d.pending[u].ticket = ticket THEN
        [released |-> TRUE,
         docs     |-> [d EXCEPT !.pending[u] = [active |-> FALSE, ticket |-> 0]]]
    ELSE
        [released |-> FALSE, docs |-> d]

\* Invalidate revokes any pending disk read; open overlay remains authoritative.
DocsInvalidate(d, u) ==
    IF d.open[u].present THEN d
    ELSE [d EXCEPT !.pending[u] = [active |-> FALSE, ticket |-> 0]]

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
