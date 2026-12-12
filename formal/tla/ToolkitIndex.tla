---------------------------- MODULE ToolkitIndex ----------------------------
(*
 * Foundation contract model for k8s-crd-toolkit/index.Index
 * aligned to k8s-crd-toolkit v0.0.1-alpha.7 (index/index.go, index/query.go).
 *
 * Authoritative upstream semantics:
 *   - Begin/Commit/Reuse/Remove tickets, Fresh vs Pending visibility, privately
 *     retained old facts during Pending, reverse dependency Affected set.
 *   - IndexRemove ALWAYS includes the removed URI `u` itself in Affected
 *     whenever `u` exists in the index, and sets semanticChanged iff `u` had
 *     committed facts (fresh or retained).
 *   - 3-scope migration (s1 -> Begin(s2) -> Begin(s3)) detaches intermediate
 *     scope s2 and updates its generation before attaching s3 and retained s1.
 *   - IndexCommitWithLimit enforces symbol/capacity ErrLimit without mutating
 *     state or consuming the pending ticket.
 *   - Empty scopes have no scopeState entry and return global `idx.gen` via
 *     IndexScopeState(idx, URIs, sc).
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

\* Total stored symbols across committed (fresh or retained) entries.
IndexSymbolCount(idx, URIs) ==
    LET RECURSIVE SumSym(_)
        SumSym(S) ==
            IF S = {} THEN 0
            ELSE LET u == CHOOSE x \in S : TRUE
                     e == idx.entries[u]
                     n == IF e.fresh THEN Cardinality(e.facts.defs)
                          ELSE IF e.hasRetained THEN Cardinality(e.retainedFacts.defs)
                          ELSE 0
                 IN n + SumSym(S \ {u})
    IN SumSym({u \in URIs : idx.entries[u].present})

\* All keys that a file depends on (refs \cup deps) from fresh OR retained old facts.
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

\* Members attached to scope sc (either target scope or retained migration scope).
IndexScopeMembers(idx, URIs, sc) ==
    {u \in URIs :
        /\ idx.entries[u].present
        /\ (idx.entries[u].scope = sc \/ (idx.entries[u].hasRetained /\ idx.entries[u].retainedScope = sc))}

\* Pending file count in scope sc (includes files migrating from or to sc).
IndexScopePending(idx, URIs, sc) ==
    Cardinality({u \in URIs :
        /\ idx.entries[u].present
        /\ ~idx.entries[u].fresh
        /\ (idx.entries[u].scope = sc \/ (idx.entries[u].hasRetained /\ idx.entries[u].retainedScope = sc))})

\* Exact index/query.go:12-17 state(scope): absent/empty scope returns global idx.gen.
IndexScopeState(idx, URIs, sc) ==
    IF IndexScopeMembers(idx, URIs, sc) = {}
    THEN [gen |-> idx.gen, pending |-> 0]
    ELSE [gen |-> idx.scopeGen[sc], pending |-> IndexScopePending(idx, URIs, sc)]

\* Begin announces a new input revision in target scope sc.
\* On 3-scope migration (e.data.scope = s1, e.scope = s2, new sc = s3),
\* detaches intermediate s2 (updating s2's generation) before attaching s3 and s1.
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
               \* Detach intermediate scope e.scope when changing scopes and not equal to retained scope.
               detachMid == e.present /\ (e.scope # sc) /\ (~hadRet \/ retSc # e.scope)
               sGen0   == IF detachMid THEN [idx.scopeGen EXCEPT ![e.scope] = newGen] ELSE idx.scopeGen
               sGen1   == [sGen0 EXCEPT ![sc] = newGen]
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

\* Commit atomically replaces file facts for a matching pending ticket, enforcing maxSymbols.
\* Returns Change = [ok, err, gen, semanticChanged, affected, idx].
IndexCommitWithLimit(idx, URIs, NoScope, u, ticket, newFacts, maxSymbols) ==
    LET e == idx.entries[u]
    IN IF ~e.present \/ e.fresh \/ e.ticket # ticket \/ ticket = 0 THEN
           [ok |-> FALSE, err |-> "ErrStaleTicket", gen |-> idx.gen, affected |-> {}, semanticChanged |-> FALSE, idx |-> idx]
       ELSE
           LET oldSymCnt == IF e.hasRetained THEN Cardinality(e.retainedFacts.defs) ELSE 0
               nextSyms  == IndexSymbolCount(idx, URIs) - oldSymCnt + Cardinality(newFacts.defs)
           IN IF nextSyms > maxSymbols THEN
                  [ok |-> FALSE, err |-> "ErrLimit", gen |-> idx.gen, affected |-> {}, semanticChanged |-> FALSE, idx |-> idx]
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
                  IN [ok |-> TRUE, err |-> "OK", gen |-> newGen, affected |-> affected, semanticChanged |-> semChg, idx |-> nIdx]

IndexCommit(idx, URIs, NoScope, u, ticket, newFacts) ==
    IndexCommitWithLimit(idx, URIs, NoScope, u, ticket, newFacts, 1000000)

\* Reuse consumes a current ticket and restores same-scope retained facts.
IndexReuse(idx, NoScope, u, ticket) ==
    LET e == idx.entries[u]
    IN IF ~e.present \/ e.fresh \/ e.ticket # ticket \/ ticket = 0 THEN
           [ok |-> FALSE, err |-> "ErrStaleTicket", gen |-> idx.gen, affected |-> {}, idx |-> idx]
       ELSE IF (~e.hasRetained) \/ (e.retainedScope # e.scope) THEN
           [ok |-> FALSE, err |-> "ErrNoPrevious", gen |-> idx.gen, affected |-> {}, idx |-> idx]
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
           IN [ok |-> TRUE, err |-> "OK", gen |-> newGen, affected |-> {u}, idx |-> nIdx]

\* Remove withdraws all facts/dependencies and revokes pending tickets.
\* Upstream contract (index/index.go:159): always includes removed `u` in Affected;
\* semanticChanged is TRUE iff `u` had committed facts (fresh or retained).
IndexRemove(idx, URIs, NoScope, u) ==
    LET e == idx.entries[u]
    IN IF ~e.present THEN
           [gen |-> idx.gen, semanticChanged |-> FALSE, affected |-> {}, idx |-> idx]
       ELSE
           LET hadData  == e.fresh \/ e.hasRetained
               oldScope == IF e.fresh THEN e.scope ELSE IF e.hasRetained THEN e.retainedScope ELSE e.scope
               oldDefs  == IF e.fresh THEN e.facts.defs ELSE IF e.hasRetained THEN e.retainedFacts.defs ELSE {}
               newGen   == idx.gen + 1
               sGen1    == [idx.scopeGen EXCEPT ![e.scope] = newGen]
               sGen2    == IF e.hasRetained /\ e.retainedScope # e.scope
                           THEN [sGen1 EXCEPT ![e.retainedScope] = newGen]
                           ELSE sGen1
               aff      == {u} \cup IndexDependentsForKeys(idx, URIs, oldScope, oldDefs)
               nIdx     == [idx EXCEPT
                               !.entries[u] = EmptyFileEntry(NoScope),
                               !.gen        = newGen,
                               !.scopeGen   = sGen2]
           IN [gen |-> newGen, semanticChanged |-> hadData, affected |-> aff, idx |-> nIdx]

=============================================================================
