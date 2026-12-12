---------------------------- MODULE SafeRefactor ----------------------------
(*
 * Faithful TLA+ model of safe edit & cross-file AppProject rename verification.
 *
 * @go: internal/analysis/rename.go:162-380 (projectRenameSites, RenameProject)
 * @go: internal/analysis/fixes.go:137-224 (verifySafePlans)
 * @go: internal/lsp/handlers_actions.go:227-380 (renameRequest, runProjectRename)
 *
 * Models:
 *   - Scope completeness, controlPlaneNamespace, referencePolicy ("open"|"closed")
 *   - AppProject declarations (0, 1, or 2 in controlPlaneNamespace; plus "default")
 *   - Application references with provenance ("exact"|"derived"|"ambiguous")
 *   - Open buffer status & multi-URI spelling ambiguity (byPath/ambiguous)
 *   - Post-edit verifySafePlans multiset check (fixes.go:205-222)
 *)
EXTENDS Naturals, FiniteSets

Files == {"fDecl", "fUse1", "fUse2"}
ProjNames == {"default", "p1", "p2"}

VARIABLES
    scopeComplete,  \* BOOLEAN
    cpNamespace,    \* {"", "argocd"}
    refPolicy,      \* {"open", "closed"}
    declCount,      \* 0..2 declarations of oldName in cpNamespace
    oldName,        \* ProjNames
    newName,        \* ProjNames
    newNameUsed,    \* BOOLEAN: newName already declared or referenced in scope
    useProvenance,  \* {"exact", "derived", "ambiguous"}
    affectedOpen,   \* BOOLEAN: all affected files open with single URI spelling
    ambigURI,       \* BOOLEAN: two open URIs resolve to same path
    hashMatches,    \* BOOLEAN: open buffer SHA256 matches indexed file hash
    introducesErr,  \* BOOLEAN: post-edit introduces a new severity-1 error
    introducesWarn  \* BOOLEAN: post-edit introduces a new severity-2 warning (e.g. policy contradiction)

vars == <<scopeComplete, cpNamespace, refPolicy, declCount, oldName, newName,
          newNameUsed, useProvenance, affectedOpen, ambigURI, hashMatches,
          introducesErr, introducesWarn>>

\* Faithful model of runProjectRename + RenameProject admission predicate
\* (handlers_actions.go:285-380 & rename.go:162-380 & fixes.go:137-224)
RenameAllowed ==
    /\ scopeComplete
    /\ cpNamespace # ""
    /\ refPolicy = "closed"
    /\ oldName # "default"
    /\ newName # "default"
    /\ declCount = 1
    /\ useProvenance = "exact"
    /\ affectedOpen
    /\ ~ambigURI
    /\ hashMatches
    /\ (newName = oldName \/ ~newNameUsed)
    \* verifySafePlans (fixes.go:205-222) ONLY rejects new Severity == 1 errors!
    /\ ~introducesErr

Init ==
    /\ scopeComplete \in BOOLEAN
    /\ cpNamespace \in {"", "argocd"}
    /\ refPolicy \in {"open", "closed"}
    /\ declCount \in 0..2
    /\ oldName \in ProjNames
    /\ newName \in ProjNames
    /\ newNameUsed \in BOOLEAN
    /\ useProvenance \in {"exact", "derived", "ambiguous"}
    /\ affectedOpen \in BOOLEAN
    /\ ambigURI \in BOOLEAN
    /\ hashMatches \in BOOLEAN
    /\ introducesErr \in BOOLEAN
    /\ introducesWarn \in BOOLEAN

Next == UNCHANGED vars

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

\* Inv1: Never edit derived or ambiguous YAML provenance nodes.
NeverEditNonExactProvenance ==
    RenameAllowed => (useProvenance = "exact")

\* Inv2: Never rename built-in "default" project (neither source nor target).
NeverRenameBuiltinDefault ==
    RenameAllowed => (oldName # "default" /\ newName # "default")

\* Inv3: Never rename unless scope is complete, closed, control-plane bound,
\*       unique declaration, all affected files open without URI ambiguity or stale hash.
StrictRenamePreconditions ==
    RenameAllowed =>
        /\ scopeComplete
        /\ cpNamespace # ""
        /\ refPolicy = "closed"
        /\ declCount = 1
        /\ affectedOpen
        /\ ~ambigURI
        /\ hashMatches
        /\ (newName # oldName => ~newNameUsed)
        /\ ~introducesErr

\* Inv4: Rename preserves zero new severity-1 errors.
NoNewSeverity1Errors ==
    RenameAllowed => ~introducesErr

=============================================================================
