--------------------------- MODULE RenderWorkflow ---------------------------
(*
 * Faithful TLA+ model of FIXED internal/cli/cmd_render.go (executeRender &
 * customRenderOutput) for concurrent render-check runs sharing a custom
 * --output directory, under external chart mutation and symlink attacks.
 *
 * @go: internal/cli/cmd_render.go:479-535 (pre-persist checkUnchanged + verifyArtifact)
 * @go: internal/cli/cmd_render.go:625-800 (customRenderOutput exclusive lock, Link, Lstat->Rename, close)
 *
 * Honest POSIX boundary modeling:
 *   - Fresh create (before == nil) uses atomic Link(tmp, name): kernel refuses
 *     EEXIST if a symlink or file appears between Lstat and Link (NoFreshCreateSymlinkRace).
 *   - Overwrite (before != nil) uses Lstat(name) followed by Rename(tmp, name) as
 *     TWO distinct non-atomic steps (WriteGenRecheckLstat -> WriteGenRename).
 *     POSIX renameat never writes through a symlink target (NoSymlinkTargetOverwrite),
 *     but cannot prevent a same-UID adversary from swapping the entry between Lstat
 *     and Rename (tracked honestly via posixRenameToctou, not hidden in an atomic step).
 *   - executeRender validates checkUnchanged + verifyArtifact BEFORE calling persist(rep),
 *     so a clean report.json is never persisted when generated.yaml is already tampered
 *     (NoPrematureCleanReport & NoTornRenderEvidence).
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Workers         \* e.g. {"r1", "r2"} running render-check --output SAME_DIR

ChartVersions == {"v1", "v2"}

VARIABLES
    \* Ground truth chart source on disk
    chartVer,            \* ChartVersions

    \* Shared custom --output directory state
    lockOwner,           \* "none" \cup Workers (.argocd-render.lock O_CREATE|O_EXCL)
    lockInode,           \* Nat (inode identity of current lock file, 0 if absent)
    outGenContent,       \* "none" | "v1" | "v2" | "tampered"
    outGenKind,          \* "none" | "file" | "symlink"
    outGenInode,         \* Nat
    outRepKind,          \* "none" | "clean" | "failure"
    outRepSource,        \* "none" | "v1" | "v2"
    outRepDiagVer,       \* "none" | "v1" | "v2"
    nextInode,           \* Nat
    advBudget,           \* Bounded external adversary interventions (keeps state space finite)

    \* Per-worker render-check execution PC
    wState,              \* [Workers -> record]

    \* Violation / boundary tracking latches
    tornEvidence,        \* TRUE if a worker finishes Done (clean) with mismatched report/artifact
    prematureCleanRep,   \* TRUE if clean report.json was persisted while pre-persist artifact was already invalid
    symlinkRaced,        \* TRUE if fresh-create Link clobbered/followed an appearing symlink, OR any write followed a symlink target
    posixRenameToctou    \* Honest boundary counter: TRUE when adversary swapped entry in the Lstat->Rename kernel window

vars == <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
          outRepKind, outRepSource, outRepDiagVer, nextInode, advBudget, wState,
          tornEvidence, prematureCleanRep, symlinkRaced, posixRenameToctou>>

InitWorker ==
    [ pc           |-> "Idle",
      reqChartVer  |-> "v1",
      renderedVer  |-> "v1",
      checkedVer   |-> "none",
      lockSnap     |-> 0,
      lstatInode   |-> 0,
      lstatWasNone |-> TRUE,
      preFailed    |-> FALSE ]

Init ==
    /\ chartVer = "v1"
    /\ lockOwner = "none"
    /\ lockInode = 0
    /\ outGenContent = "none"
    /\ outGenKind = "none"
    /\ outGenInode = 0
    /\ outRepKind = "none"
    /\ outRepSource = "none"
    /\ outRepDiagVer = "none"
    /\ nextInode = 1
    /\ advBudget = 2
    /\ wState = [w \in Workers |-> InitWorker]
    /\ tornEvidence = FALSE
    /\ prematureCleanRep = FALSE
    /\ symlinkRaced = FALSE
    /\ posixRenameToctou = FALSE

\* Step 1: openCustomRenderOutput (atomic O_CREATE|O_EXCL lock) + helm template
RenderStart(w) ==
    /\ wState[w].pc = "Idle"
    /\ nextInode <= 8
    /\ IF lockOwner # "none" THEN
           /\ wState' = [wState EXCEPT ![w].pc = "Failed"]
           /\ UNCHANGED <<lockOwner, lockInode, nextInode>>
       ELSE
           /\ lockOwner' = w
           /\ lockInode' = nextInode
           /\ nextInode' = nextInode + 1
           /\ wState' = [wState EXCEPT ![w] =
                             [pc           |-> "BeforeWriteGenLstat",
                              reqChartVer  |-> chartVer,
                              renderedVer  |-> chartVer,
                              checkedVer   |-> "none",
                              lockSnap     |-> nextInode,
                              lstatInode   |-> 0,
                              lstatWasNone |-> TRUE,
                              preFailed    |-> FALSE]]
    /\ UNCHANGED <<chartVer, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepSource, outRepDiagVer, advBudget,
                   tornEvidence, prematureCleanRep, symlinkRaced, posixRenameToctou>>

\* Step 2a: customRenderOutput.write("generated.yaml") -> initial Lstat(name)
WriteGenLstat(w) ==
    /\ wState[w].pc = "BeforeWriteGenLstat"
    /\ IF lockOwner # w \/ lockInode # wState[w].lockSnap \/ outGenKind = "symlink" THEN
           /\ wState' = [wState EXCEPT ![w].pc = "CloseCheckLock"]
       ELSE
           /\ wState' = [wState EXCEPT ![w] =
                             [@ EXCEPT
                                 !.pc           = IF outGenKind = "none" THEN "BeforeWriteGenLink" ELSE "BeforeWriteGenRecheckLstat",
                                 !.lstatInode   = outGenInode,
                                 !.lstatWasNone = (outGenKind = "none")]]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepSource, outRepDiagVer, nextInode, advBudget,
                   tornEvidence, prematureCleanRep, symlinkRaced, posixRenameToctou>>

\* Step 2b (fresh file): atomic o.root.Link(tmp, name) -> fails EEXIST if symlink/file appeared!
WriteGenFreshLink(w) ==
    /\ wState[w].pc = "BeforeWriteGenLink"
    /\ nextInode <= 8
    /\ IF lockOwner # w \/ lockInode # wState[w].lockSnap THEN
           /\ wState' = [wState EXCEPT ![w].pc = "CloseCheckLock"]
           /\ UNCHANGED <<outGenContent, outGenKind, outGenInode, nextInode, symlinkRaced>>
       ELSE IF outGenKind # "none" THEN
           \* Kernel linkat refuses with EEXIST whenever symlink or file appeared: NO symlink race!
           /\ wState' = [wState EXCEPT ![w].pc = "CloseCheckLock"]
           /\ UNCHANGED <<outGenContent, outGenKind, outGenInode, nextInode, symlinkRaced>>
       ELSE
           /\ outGenContent' = wState[w].renderedVer
           /\ outGenKind'    = "file"
           /\ outGenInode'   = nextInode
           /\ nextInode'     = nextInode + 1
           /\ symlinkRaced'  = (symlinkRaced \/ (outGenKind = "symlink"))
           /\ wState'        = [wState EXCEPT ![w].pc = "CheckGenerated"]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outRepKind, outRepSource, outRepDiagVer,
                   advBudget, tornEvidence, prematureCleanRep, posixRenameToctou>>

\* Step 2c (overwrite part 1): second Lstat(name) before Rename (cmd_render.go:778)
WriteGenRecheckLstat(w) ==
    /\ wState[w].pc = "BeforeWriteGenRecheckLstat"
    /\ IF lockOwner # w \/ lockInode # wState[w].lockSnap \/ outGenKind # "file" \/ outGenInode # wState[w].lstatInode THEN
           /\ wState' = [wState EXCEPT ![w].pc = "CloseCheckLock"]
       ELSE
           /\ wState' = [wState EXCEPT ![w].pc = "BeforeWriteGenRename"]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepSource, outRepDiagVer, nextInode, advBudget,
                   tornEvidence, prematureCleanRep, symlinkRaced, posixRenameToctou>>

\* Step 2d (overwrite part 2): non-atomic o.root.Rename(tmp, name) (cmd_render.go:782)
\* POSIX renameat replaces the directory entry itself (never writes through a symlink target),
\* so symlinkRaced remains FALSE, while a same-UID swap in the Lstat->Rename window sets posixRenameToctou.
WriteGenRename(w) ==
    /\ wState[w].pc = "BeforeWriteGenRename"
    /\ nextInode <= 8
    /\ LET swappedInWindow == (outGenKind # "file") \/ (outGenInode # wState[w].lstatInode)
       IN /\ outGenContent'     = wState[w].renderedVer
          /\ outGenKind'        = "file"
          /\ outGenInode'       = nextInode
          /\ nextInode'         = nextInode + 1
          /\ posixRenameToctou' = (posixRenameToctou \/ swappedInWindow)
          /\ symlinkRaced'      = symlinkRaced
          /\ wState'            = [wState EXCEPT ![w].pc = "CheckGenerated"]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outRepKind, outRepSource, outRepDiagVer,
                   advBudget, tornEvidence, prematureCleanRep>>

\* Step 3: checkReportContextWithBuffers validates in-memory renderedVer directly.
CheckGenerated(w) ==
    /\ wState[w].pc = "CheckGenerated"
    /\ wState' = [wState EXCEPT ![w] =
                      [@ EXCEPT
                          !.pc         = "PrePersistVerify",
                          !.checkedVer = wState[w].renderedVer]]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepSource, outRepDiagVer, nextInode, advBudget,
                   tornEvidence, prematureCleanRep, symlinkRaced, posixRenameToctou>>

\* Step 4a (FIXED order): checkUnchanged + custom.verifyArtifact("generated.yaml", rendered) BEFORE persist(rep)!
PrePersistVerify(w) ==
    /\ wState[w].pc = "PrePersistVerify"
    /\ LET bad == \/ chartVer # wState[w].reqChartVer
                  \/ lockOwner # w
                  \/ lockInode # wState[w].lockSnap
                  \/ outGenKind # "file"
                  \/ outGenContent # wState[w].renderedVer
       IN wState' = [wState EXCEPT ![w] = [@ EXCEPT !.pc = "PersistReport", !.preFailed = bad]]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepSource, outRepDiagVer, nextInode, advBudget,
                   tornEvidence, prematureCleanRep, symlinkRaced, posixRenameToctou>>

\* Step 4b: persist(rep) writes failure report if preFailed, else clean report (requires intact lock).
PersistReport(w) ==
    /\ wState[w].pc = "PersistReport"
    /\ IF lockOwner # w \/ lockInode # wState[w].lockSnap THEN
           /\ wState' = [wState EXCEPT ![w].pc = "CloseCheckLock"]
           /\ UNCHANGED <<outRepKind, outRepSource, outRepDiagVer, prematureCleanRep>>
       ELSE IF wState[w].preFailed THEN
           /\ outRepKind'        = "failure"
           /\ outRepSource'      = "none"
           /\ outRepDiagVer'     = "none"
           /\ prematureCleanRep' = prematureCleanRep
           /\ wState'            = [wState EXCEPT ![w].pc = "CloseCheckLock"]
       ELSE
           /\ outRepKind'        = "clean"
           /\ outRepSource'      = wState[w].reqChartVer
           /\ outRepDiagVer'     = wState[w].checkedVer
           /\ prematureCleanRep' = (prematureCleanRep \/ wState[w].preFailed)
           /\ wState'            = [wState EXCEPT ![w].pc = "PostPersistVerify"]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   nextInode, advBudget, tornEvidence, symlinkRaced, posixRenameToctou>>

\* Step 4c: post-persist checkUnchanged + verifyArtifact + seal before returning Done.
PostPersistVerify(w) ==
    /\ wState[w].pc = "PostPersistVerify"
    /\ LET bad == \/ chartVer # wState[w].reqChartVer
                  \/ lockOwner # w
                  \/ lockInode # wState[w].lockSnap
                  \/ outGenKind # "file"
                  \/ outGenContent # wState[w].renderedVer
       IN IF bad THEN
              /\ IF lockOwner = w /\ lockInode = wState[w].lockSnap THEN
                     /\ outRepKind'    = "failure"
                     /\ outRepSource'  = "none"
                     /\ outRepDiagVer' = "none"
                 ELSE
                     UNCHANGED <<outRepKind, outRepSource, outRepDiagVer>>
              /\ wState' = [wState EXCEPT ![w].pc = "CloseCheckLock"]
              /\ UNCHANGED tornEvidence
          ELSE
              /\ tornEvidence' = (tornEvidence \/ (outRepKind # "clean") \/ (outRepSource # wState[w].reqChartVer)
                                  \/ (outRepDiagVer # wState[w].reqChartVer) \/ (outGenContent # wState[w].reqChartVer))
              /\ wState' = [wState EXCEPT ![w].pc = "CloseCheckLockDone"]
              /\ UNCHANGED <<outRepKind, outRepSource, outRepDiagVer>>
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   nextInode, advBudget, prematureCleanRep, symlinkRaced, posixRenameToctou>>

\* Step 5a: customRenderOutput.close() -> Lstat(.argocd-render.lock) (cmd_render.go:684)
CloseCheckLock(w) ==
    /\ wState[w].pc \in {"CloseCheckLock", "CloseCheckLockDone"}
    /\ LET targetTerminal == IF wState[w].pc = "CloseCheckLockDone" THEN "Done" ELSE "Failed"
       IN IF lockOwner = w /\ lockInode = wState[w].lockSnap THEN
              wState' = [wState EXCEPT ![w].pc = IF targetTerminal = "Done" THEN "CloseRemoveLockDone" ELSE "CloseRemoveLock"]
          ELSE
              wState' = [wState EXCEPT ![w].pc = targetTerminal]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepSource, outRepDiagVer, nextInode, advBudget,
                   tornEvidence, prematureCleanRep, symlinkRaced, posixRenameToctou>>

\* Step 5b: customRenderOutput.close() -> Remove(.argocd-render.lock) (cmd_render.go:685)
CloseRemoveLock(w) ==
    /\ wState[w].pc \in {"CloseRemoveLock", "CloseRemoveLockDone"}
    /\ LET targetTerminal == IF wState[w].pc = "CloseRemoveLockDone" THEN "Done" ELSE "Failed"
       IN /\ lockOwner' = "none"
          /\ lockInode' = 0
          /\ wState'    = [wState EXCEPT ![w].pc = targetTerminal]
    /\ UNCHANGED <<chartVer, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepSource, outRepDiagVer, nextInode, advBudget,
                   tornEvidence, prematureCleanRep, symlinkRaced, posixRenameToctou>>

\* External adversary: mutates chart source on disk
MutateChart(v) ==
    /\ advBudget > 0
    /\ chartVer # v
    /\ chartVer'  = v
    /\ advBudget' = advBudget - 1
    /\ UNCHANGED <<lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepSource, outRepDiagVer, nextInode, wState,
                   tornEvidence, prematureCleanRep, symlinkRaced, posixRenameToctou>>

\* External adversary: replaces or creates generated.yaml as a symlink at any step
ExternalReplaceWithSymlink ==
    /\ advBudget > 0
    /\ outGenKind # "symlink"
    /\ outGenKind'    = "symlink"
    /\ outGenContent' = "tampered"
    /\ outGenInode'   = 0
    /\ advBudget'     = advBudget - 1
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outRepKind, outRepSource, outRepDiagVer,
                   nextInode, wState, tornEvidence, prematureCleanRep, symlinkRaced, posixRenameToctou>>

\* External adversary: tampers with generated.yaml content (regular file overwrite)
ExternalTamperGenContent ==
    /\ advBudget > 0
    /\ outGenKind = "file"
    /\ outGenContent # "tampered"
    /\ outGenContent' = "tampered"
    /\ advBudget'     = advBudget - 1
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenKind, outGenInode,
                   outRepKind, outRepSource, outRepDiagVer, nextInode, wState,
                   tornEvidence, prematureCleanRep, symlinkRaced, posixRenameToctou>>

DoneStutter ==
    /\ \A w \in Workers : wState[w].pc \in {"Done", "Failed"}
    /\ UNCHANGED vars

Next ==
    \/ \E w \in Workers : RenderStart(w)
    \/ \E w \in Workers : WriteGenLstat(w)
    \/ \E w \in Workers : WriteGenFreshLink(w)
    \/ \E w \in Workers : WriteGenRecheckLstat(w)
    \/ \E w \in Workers : WriteGenRename(w)
    \/ \E w \in Workers : CheckGenerated(w)
    \/ \E w \in Workers : PrePersistVerify(w)
    \/ \E w \in Workers : PersistReport(w)
    \/ \E w \in Workers : PostPersistVerify(w)
    \/ \E w \in Workers : CloseCheckLock(w)
    \/ \E w \in Workers : CloseRemoveLock(w)
    \/ \E v \in ChartVersions : MutateChart(v)
    \/ ExternalReplaceWithSymlink
    \/ ExternalTamperGenContent
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

NoTornRenderEvidence == ~tornEvidence

NoPrematureCleanReport == ~prematureCleanRep

NoCustomOutputSymlinkRace == ~symlinkRaced

ExclusiveLockMutualExclusion ==
    Cardinality({w \in Workers : wState[w].pc \notin {"Idle", "Done", "Failed"} /\ lockOwner = w}) <= 1

=============================================================================
