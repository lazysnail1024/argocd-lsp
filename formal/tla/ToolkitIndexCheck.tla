------------------------- MODULE ToolkitIndexCheck --------------------------
(*
 * Standalone TLC verification harness for ToolkitIndex.tla.
 * Verifies:
 *   - 3-scope migration (s1 -> Begin(s2) -> Begin(s3)) updates intermediate s2 generation
 *   - IndexRemove always includes removed URI u in Affected and sets semanticChanged iff hadData
 *   - IndexCommitWithLimit enforces ErrLimit without consuming pending ticket or mutating index
 *   - Empty scopes return global idx.gen via IndexScopeState
 *)
EXTENDS Naturals, FiniteSets, ToolkitIndex

CONSTANTS
    URIs,
    Scopes,
    NoScope,
    Keys,
    MaxFiles,
    MaxSymbols,
    MaxGen

VARIABLES
    idx,
    contractOK

vars == <<idx, contractOK>>

FactChoices ==
    { EmptyFacts,
      [digest |-> 1, defs |-> Keys, refs |-> {}, deps |-> {}],
      [digest |-> 2, defs |-> {}, refs |-> Keys, deps |-> {}] }

Init ==
    /\ idx = IndexInit(URIs, Scopes, NoScope)
    /\ contractOK = TRUE

OpBegin(u, sc) ==
    /\ idx.gen < MaxGen
    /\ LET curRev == idx.entries[u].rev
           rev    == IF curRev = 0 THEN 1 ELSE curRev + 1
           prevE  == idx.entries[u]
           r      == IndexBegin(idx, URIs, u, sc, rev, MaxFiles)
           \* 3-scope migration check: if u was pending in intermediate scope prevE.scope # sc
           \* with retainedScope # prevE.scope, intermediate scope generation must advance to newGen!
           midCheck ==
               (r.ok /\ prevE.present /\ prevE.scope # sc /\ (~prevE.hasRetained \/ prevE.retainedScope # prevE.scope))
               => (r.idx.scopeGen[prevE.scope] = r.idx.gen)
       IN /\ idx' = r.idx
          /\ contractOK' = (contractOK /\ midCheck)

OpCommit(u, f) ==
    /\ idx.gen < MaxGen
    /\ idx.entries[u].present /\ ~idx.entries[u].fresh
    /\ LET tkt == idx.entries[u].ticket
           r   == IndexCommitWithLimit(idx, URIs, NoScope, u, tkt, f, MaxSymbols)
           \* ErrLimit must leave state & pending ticket untouched; OK commits fresh facts.
           limCheck == (r.err = "ErrLimit") => (r.idx = idx /\ r.idx.entries[u].ticket = tkt)
           okCheck  == r.ok => (u \in r.affected /\ r.idx.entries[u].fresh)
       IN /\ idx' = r.idx
          /\ contractOK' = (contractOK /\ limCheck /\ okCheck)

OpReuse(u) ==
    /\ idx.gen < MaxGen
    /\ idx.entries[u].present /\ ~idx.entries[u].fresh
    /\ LET r == IndexReuse(idx, NoScope, u, idx.entries[u].ticket)
       IN /\ idx' = r.idx
          /\ contractOK' = (contractOK /\ (r.ok => (r.affected = {u} /\ r.idx.entries[u].fresh)))

OpRemove(u) ==
    /\ idx.gen < MaxGen
    /\ LET prevE == idx.entries[u]
           r     == IndexRemove(idx, URIs, NoScope, u)
           \* Upstream contract: Remove(u) ALWAYS includes u in affected when u existed,
           \* and sets semanticChanged iff u had committed (fresh or retained) facts.
           remCheck ==
               IF ~prevE.present THEN (r.affected = {} /\ ~r.semanticChanged /\ r.gen = idx.gen)
               ELSE (u \in r.affected /\ (r.semanticChanged <=> (prevE.fresh \/ prevE.hasRetained)))
       IN /\ idx' = r.idx
          /\ contractOK' = (contractOK /\ remCheck)

DoneStutter ==
    /\ idx.gen = MaxGen
    /\ UNCHANGED vars

Next ==
    \/ \E u \in URIs, sc \in Scopes : OpBegin(u, sc)
    \/ \E u \in URIs, f \in FactChoices : OpCommit(u, f)
    \/ \E u \in URIs : OpReuse(u)
    \/ \E u \in URIs : OpRemove(u)
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

\* INVARIANTS
FilesAndSymbolsBounded ==
    /\ IndexFileCount(idx, URIs) <= MaxFiles
    /\ IndexSymbolCount(idx, URIs) <= MaxSymbols

EmptyScopeReturnsGlobalGen ==
    \A sc \in Scopes :
        (IndexScopeMembers(idx, URIs, sc) = {}) =>
            (IndexScopeState(idx, URIs, sc) = [gen |-> idx.gen, pending |-> 0])

UpstreamIndexContract == contractOK

=============================================================================
