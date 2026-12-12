--------------------------- MODULE AnalyzeRunner ----------------------------
(*
 * Faithful TLA+ model of internal/lsp/analyze_runner.go (analyze & failRoot &
 * recoverDocumentPublications).
 *
 * @go: internal/lsp/analyze_runner.go:18-300
 *   - Pre-loop buffer accounting & unavailable marking (L86-118)
 *   - rootLoop: skip failed roots (L122), Load/Analyze, failRoot rollback (L125-277)
 *   - Post-loop empty-diagnostic fill for open buffers not in pubURIs (L278-287)
 *
 * Checks whether a root failure (broken .argocd-ls.yaml, sibling buffer unavailable,
 * or sibling Analyze error) erroneously publishes empty "clean" diagnostics [] for
 * another open buffer in that failed root whose analysis never succeeded!
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Roots,          \* e.g. {"r1", "r2"}
    Files           \* e.g. {"f1", "f2"}

\* File state in open buffers:
\*   "ok"          : valid file, no errors
\*   "err"         : valid YAML with schema error
\*   "unavailable" : b.unavailable != "" (exceeded budget)
\*   "parseFail"   : analyzer.Analyze returns infrastructure/budget error
FileStates == {"ok", "err", "unavailable", "parseFail"}

VARIABLES
    fileRoot,       \* [Files -> Roots \cup {"OUTSIDE"}]
    fileState,      \* [Files -> FileStates]
    configBad,      \* [Roots -> BOOLEAN] (LoadOpenBuffers / LoadBuffers fails on root)

    \* Execution state of analyze()
    pc,             \* "PreLoop" | "RootLoop" | "PostLoop" | "Done"
    remRoots,       \* SUBSET Roots remaining to visit
    failures,       \* [Roots \cup {"OUTSIDE"} -> BOOLEAN]
    analyzedOK,     \* SUBSET Files that actually completed Analyze cleanly
    pubs            \* [Files -> {"none", "empty", "err", "unavailable", "rootErr"}]

vars == <<fileRoot, fileState, configBad, pc, remRoots, failures, analyzedOK, pubs>>

Init ==
    /\ fileRoot \in [Files -> Roots \cup {"OUTSIDE"}]
    /\ fileState \in [Files -> FileStates]
    /\ configBad \in [Roots -> BOOLEAN]
    /\ pc = "PreLoop"
    /\ remRoots = Roots
    /\ failures = [r \in Roots \cup {"OUTSIDE"} |-> FALSE]
    /\ analyzedOK = {}
    /\ pubs = [f \in Files |-> "none"]

\* Pre-loop: FIXED lines 109-118 of analyze_runner.go
\*   Only records failures[owner] and emits INPUT_BUDGET_EXCEEDED when owner != "" (owned root).
StepPreLoop ==
    /\ pc = "PreLoop"
    /\ failures' = [r \in Roots \cup {"OUTSIDE"} |->
                       r # "OUTSIDE" /\ (\E f \in Files : fileRoot[f] = r /\ fileState[f] = "unavailable")]
    /\ pubs'     = [f \in Files |->
                       IF fileState[f] = "unavailable" /\ fileRoot[f] # "OUTSIDE" THEN "unavailable" ELSE "none"]
    /\ pc'       = "RootLoop"
    /\ UNCHANGED <<fileRoot, fileState, configBad, remRoots, analyzedOK>>

\* RootLoop: process one root r (lines 121-277 of analyze_runner.go)
StepRoot(r) ==
    /\ pc = "RootLoop"
    /\ r \in remRoots
    /\ remRoots' = remRoots \ {r}
    /\ IF failures[r] THEN
           \* Line 122: skip root because a buffer in r was already unavailable!
           UNCHANGED <<failures, analyzedOK, pubs>>
       ELSE IF configBad[r] \/ (\E f \in Files : fileRoot[f] = r /\ fileState[f] = "parseFail") THEN
           \* Lines 152 or 230: failRoot rolls back all publications for r and records failure[r] = err!
           \* (emits diagnostic on configURI or failing file URI only)
           /\ failures'   = [failures EXCEPT ![r] = TRUE]
           /\ pubs'       = [f \in Files |->
                                IF fileRoot[f] = r /\ fileState[f] = "parseFail" /\ ~configBad[r]
                                THEN "rootErr"
                                ELSE pubs[f]]
           /\ UNCHANGED analyzedOK
       ELSE
           \* Root succeeded: all files in r are analyzed and published!
           LET rFiles == {f \in Files : fileRoot[f] = r}
           IN /\ analyzedOK' = analyzedOK \cup rFiles
              /\ pubs'       = [f \in Files |->
                                   IF f \in rFiles
                                   THEN IF fileState[f] = "err" THEN "err" ELSE "empty"
                                   ELSE pubs[f]]
              /\ UNCHANGED failures
    /\ pc' = IF remRoots \ {r} = {} THEN "PostLoop" ELSE "RootLoop"
    /\ UNCHANGED <<fileRoot, fileState, configBad>>

\* PostLoop: FIXED lines 278-288 of analyze_runner.go!
\*   Only fills empty diagnostics [] when owner != "" AND result.failures[owner] == nil.
StepPostLoop ==
    /\ pc = "PostLoop"
    /\ pubs' = [f \in Files |->
                   IF pubs[f] = "none" /\ fileRoot[f] # "OUTSIDE" /\ ~failures[fileRoot[f]]
                   THEN "empty"
                   ELSE pubs[f]]
    /\ pc' = "Done"
    /\ UNCHANGED <<fileRoot, fileState, configBad, remRoots, failures, analyzedOK>>

DoneStutter ==
    /\ pc = "Done"
    /\ UNCHANGED vars

Next ==
    \/ StepPreLoop
    \/ \E r \in Roots : StepRoot(r)
    \/ StepPostLoop
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

\* Inv1 (BUG HUNT TARGET — False Clean Publication on Failed Root):
\*   analyze() MUST NEVER publish empty "clean" diagnostics [] for an open file
\*   whose owning root FAILED (config invalid, sibling unavailable, or sibling parse error)
\*   and which was NEVER actually analyzed!
NoFalseCleanOnFailedRoot ==
    (pc = "Done") =>
        \A f \in Files :
            (pubs[f] = "empty" /\ fileRoot[f] # "OUTSIDE") =>
                (~failures[fileRoot[f]] /\ f \in analyzedOK)

\* Inv2 (BUG HUNT TARGET — Unowned Buffer Pollutes Failure Map / Publications):
\*   An open buffer outside all workspace roots MUST NOT emit publications or mark
\*   the empty-string "" root in result.failures!
NoUnownedRootFailureOrPublication ==
    (pc = "Done") =>
        /\ ~failures["OUTSIDE"]
        /\ \A f \in Files : (fileRoot[f] = "OUTSIDE") => (pubs[f] = "none")

=============================================================================
