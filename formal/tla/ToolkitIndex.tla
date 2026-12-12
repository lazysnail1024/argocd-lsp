---------------------------- MODULE ToolkitIndex ----------------------------
(*
 * Foundation contract model for k8s-crd-toolkit/index.Index.
 *
 * @go-contract: contracts/toolkit-design-8.md (index: incremental summaries)
 * Models Begin/Commit/Reuse/Remove tickets, Fresh vs Pending visibility,
 * privately retained old facts during Pending, reverse dependency Affected set,
 * per-scope Generation counters, and capacity limits.
 *)
EXTENDS Naturals, FiniteSets

\* Empty facts record:
\*   digest : Nat (semantic digest)
\*   defs   : SUBSET Key (defined symbol keys)
\*   refs   : SUBSET Key (referenced keys)
\*   deps   : SUBSET Key (non-navigable dependency keys)
EmptyFacts == [digest |-> 0, defs |-> {}, refs |-> {}, deps |-> {}]

EmptyFileEntry(NoScope) ==
    [ present        |-> FALSE,
      fresh          |-> FALSE,
      scope          |-> NoScope,
      rev            |-> 0,
      ticket         |-> 0,
      facts          |-> EmptyFacts,
      hasRetained    |-> FALSE,
      retainedScope  |-> NoScope,
      retainedFacts  |-> EmptyFacts ]

\* State shape:
\*   entries   : [URI -> FileEntry]
\*   gen       : Nat (index-wide generation)
\*   scopeGen  : [Scope -> Nat]
\*   nextTkt   : Nat
IndexInit(URIs, Scopes, NoScope) ==
    [ entries  |-> [u \in URIs |-> EmptyFileEntry(NoScope)],
      gen      |-> 0,
      scopeGen |-> [sc \in Scopes |-> 0],
      nextTkt  |-> 1 ]

IndexFileCount(idx, URIs) ==
    Cardinality({u \in URIs : idx.entries[u].present})

\* All keys that a file depends on (refs \cup deps) from fresh OR retained old facts.
\* Contract line 327: Dependents intentionally includes old pending summaries.
FileDepKeys(e) ==
    IF ~e.present THEN {}
    ELSE IF e.fresh THEN (e.facts.refs \cup e.facts.deps)
    ELSE IF e.hasRetained THEN (e.retainedFacts.refs \cup e.retainedFacts.deps)
    ELSE {}

FileDepScope(e) ==
    IF e.fresh THEN e.scope ELSE e.retainedScope

\* Direct dependents in scope sc of any key in keySet.
IndexDependentsForKeys(idx, URIs, sc, keySet) ==
    {u \in URIs :
        /\ idx.entries[u].present
        /\ FileDepScope(idx.entries[u]) = sc
        /\ (FileDepKeys(idx.entries[u]) \cap keySet) # {}}

\* Fresh definitions in scope sc for key k.
IndexDefinitions(idx, URIs, sc, k) ==
    {u \in URIs :
        /\ idx.entries[u].present
        /\ idx.entries[u].fresh
        /\ idx.entries[u].scope = sc
        /\ k \in idx.entries[u].facts.defs}

\* Fresh references in scope sc for key k.
IndexReferences(idx, URIs, sc, k) ==
    {u \in URIs :
        /\ idx.entries[u].present
        /\ idx.entries[u].fresh
        /\ idx.entries[u].scope = sc
        /\ k \in idx.entries[u].facts.refs}

\* Pending file count in scope sc (includes files migrating from or to sc).
IndexScopePending(idx, URIs, sc) ==
    Cardinality({u \in URIs :
        /\ idx.entries[u].present
        /\ ~idx.entries[u].fresh
        /\ (idx.entries[u].scope = sc \/ (idx.entries[u].hasRetained /\ idx.entries[u].retainedScope = sc))})

\* Begin announces a new input revision in target scope sc.
\* Old fresh locations immediately become hidden; old facts retained privately.
IndexBegin(idx, URIs, u, sc, rev, maxFiles) ==
    LET e == idx.entries[u]
    IN IF e.present /\ rev < e.rev THEN
           [ok |-> FALSE, err |-> "ErrStale", ticket |-> 0, idx |-> idx]
       ELSE IF (~e.present) /\ (IndexFileCount(idx, URIs) >= maxFiles) THEN
           [ok |-> FALSE, err |-> "ErrLimit", ticket |-> 0, idx |-> idx]
       ELSE
           LET tkt     == idx.nextTkt
               hadRet  == IF e.present /\ e.fresh THEN TRUE ELSE e.hasRetained
               retSc   == IF e.present /\ e.fresh THEN e.scope ELSE e.retainedScope
               retF    == IF e.present /\ e.fresh THEN e.facts ELSE e.retainedFacts
               newGen  == idx.gen + 1
               sGen1   == [idx.scopeGen EXCEPT ![sc] = newGen]
               sGen2   == IF hadRet /\ retSc # sc THEN [sGen1 EXCEPT ![retSc] = newGen] ELSE sGen1
               ne      == [ present       |-> TRUE,
                            fresh         |-> FALSE,
                            scope         |-> sc,
                            rev           |-> rev,
                            ticket        |-> tkt,
                            facts         |-> EmptyFacts,
                            hasRetained   |-> hadRet,
                            retainedScope |-> retSc,
                            retainedFacts |-> retF ]
               nIdx    == [idx EXCEPT
                               !.entries[u] = ne,
                               !.gen        = newGen,
                               !.scopeGen   = sGen2,
                               !.nextTkt    = tkt + 1]
           IN [ok |-> TRUE, err |-> "OK", ticket |-> tkt, idx |-> nIdx]

\* Commit atomically replaces file facts for a matching pending ticket.
\* Returns Change = [gen, semanticChanged, affected].
IndexCommit(idx, URIs, NoScope, u, ticket, newFacts) ==
    LET e == idx.entries[u]
    IN IF ~e.present \/ e.fresh \/ e.ticket # ticket \/ ticket = 0 THEN
           [ok |-> FALSE, err |-> "ErrStaleTicket", affected |-> {}, semanticChanged |-> FALSE, idx |-> idx]
       ELSE
           LET oldScope  == IF e.hasRetained THEN e.retainedScope ELSE e.scope
               oldFacts  == IF e.hasRetained THEN e.retainedFacts ELSE EmptyFacts
               scopeChg  == e.hasRetained /\ (oldScope # e.scope)
               semChg    == (~e.hasRetained) \/ scopeChg \/ (oldFacts # newFacts)
               newGen    == idx.gen + 1
               sGen1     == [idx.scopeGen EXCEPT ![e.scope] = newGen]
               sGen2     == IF scopeChg THEN [sGen1 EXCEPT ![oldScope] = newGen] ELSE sGen1
               affOld    == IF semChg /\ e.hasRetained
                            THEN IndexDependentsForKeys(idx, URIs, oldScope, oldFacts.defs)
                            ELSE {}
               affNew    == IF semChg
                            THEN IndexDependentsForKeys(idx, URIs, e.scope, newFacts.defs)
                            ELSE {}
               affected  == {u} \cup affOld \cup affNew
               ne        == [ present       |-> TRUE,
                              fresh         |-> TRUE,
                              scope         |-> e.scope,
                              rev           |-> e.rev,
                              ticket        |-> 0,
                              facts         |-> newFacts,
                              hasRetained   |-> FALSE,
                              retainedScope |-> NoScope,
                              retainedFacts |-> EmptyFacts ]
               nIdx      == [idx EXCEPT
                                 !.entries[u] = ne,
                                 !.gen        = newGen,
                                 !.scopeGen   = sGen2]
           IN [ok |-> TRUE, err |-> "OK", affected |-> affected, semanticChanged |-> semChg, idx |-> nIdx]

\* Reuse consumes a current ticket and restores same-scope retained facts.
IndexReuse(idx, NoScope, u, ticket) ==
    LET e == idx.entries[u]
    IN IF ~e.present \/ e.fresh \/ e.ticket # ticket \/ ticket = 0 THEN
           [ok |-> FALSE, err |-> "ErrStaleTicket", affected |-> {}, idx |-> idx]
       ELSE IF (~e.hasRetained) \/ (e.retainedScope # e.scope) THEN
           [ok |-> FALSE, err |-> "ErrNoPrevious", affected |-> {}, idx |-> idx]
       ELSE
           LET newGen == idx.gen + 1
               ne     == [ present       |-> TRUE,
                           fresh         |-> TRUE,
                           scope         |-> e.scope,
                           rev           |-> e.rev,
                           ticket        |-> 0,
                           facts         |-> e.retainedFacts,
                           hasRetained   |-> FALSE,
                           retainedScope |-> NoScope,
                           retainedFacts |-> EmptyFacts ]
               nIdx   == [idx EXCEPT
                             !.entries[u]        = ne,
                             !.gen               = newGen,
                             !.scopeGen[e.scope] = newGen]
           IN [ok |-> TRUE, err |-> "OK", affected |-> {u}, idx |-> nIdx]

\* Remove withdraws all facts/dependencies and revokes pending tickets.
IndexRemove(idx, URIs, NoScope, u) ==
    LET e == idx.entries[u]
    IN IF ~e.present THEN
           [affected |-> {}, idx |-> idx]
       ELSE
           LET oldScope == IF e.fresh THEN e.scope ELSE IF e.hasRetained THEN e.retainedScope ELSE e.scope
               oldDefs  == IF e.fresh THEN e.facts.defs ELSE IF e.hasRetained THEN e.retainedFacts.defs ELSE {}
               newGen   == idx.gen + 1
               sGen1    == [idx.scopeGen EXCEPT ![e.scope] = newGen]
               sGen2    == IF e.hasRetained /\ e.retainedScope # e.scope
                           THEN [sGen1 EXCEPT ![e.retainedScope] = newGen]
                           ELSE sGen1
               aff      == IndexDependentsForKeys(idx, URIs, oldScope, oldDefs) \ {u}
               nIdx     == [idx EXCEPT
                               !.entries[u] = EmptyFileEntry(NoScope),
                               !.gen        = newGen,
                               !.scopeGen   = sGen2]
           IN [affected |-> aff, idx |-> nIdx]

=============================================================================
