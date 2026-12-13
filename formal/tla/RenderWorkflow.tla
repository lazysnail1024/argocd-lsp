--------------------------- MODULE RenderWorkflow ---------------------------
(*
 * Faithful TLA+ model of internal/cli/cmd_render.go (executeRender &
 * customRenderOutput) for concurrent render-check runs sharing a custom
 * --output directory, under external chart mutation, symlink attacks, and
 * lock-file tampering.
 *
 * @go: internal/cli/cmd_render.go:506-532 (PrePersistVerify -> PersistReport ->
 *      PostPersistVerify -> second persist on postErr -> SealCheck)
 * @go: internal/cli/cmd_render.go:634-802 (openCustomRenderOutput exclusive lock,
 *      Link, Lstat->Rename, close)
 *
 * State-based safety invariants & action properties (no vacuous latches):
 *   - NoCustomOutputSymlinkRace (action property): whenever generated.yaml is
 *     a symlink, no worker may advance past initial Lstat, fresh-create Link
 *     (must fail EEXIST and leave the symlink untouched), overwrite recheck
 *     Lstat, PrePersistVerify (must set preFailed), or PostPersistVerify.
 *   - NoPrematureCleanReport: a worker whose artifact was tampered before
 *     PrePersistVerify (or whose PrePersistVerify failed) never publishes a
 *     clean report.json.
 *   - NoTornRenderEvidence: any worker that passes PostPersistVerify + SealCheck
 *     and reports Done (without post-verify external tampering or a later
 *     sequential run taking over) leaves consistent, untampered generated.yaml
 *     and clean report.json matching reqChartVer and chartVer.
 *   - ExclusiveLockMutualExclusion: at most one active worker holds the live
 *     lock inode at any time.
 *
 * Honest POSIX / failure boundaries (tracked explicitly, never masked):
 *   - posixRenameToctou: same-UID swap in the Lstat->Rename window on overwrite.
 *   - posixLockUnlinkToctou: same-UID lock swap in the Lstat->Remove close window.
 *   - postPersistSecondFail: lock loss between PersistReport and the second
 *     failure persist(rep) inside PostPersistVerify (worker exits Failed, never
 *     Done, but the earlier clean report.json cannot be overwritten once the
 *     lock is lost).
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Workers         \* e.g. {"r1", "r2"} running render-check --output SAME_DIR

ChartVersions == {"v1", "v2"}

VARIABLES
    \* Ground truth chart source on disk
    chartVer,             \* ChartVersions

    \* Shared custom --output directory state
    lockOwner,            \* "none" | "external" \cup Workers (.argocd-render.lock O_CREATE|O_EXCL)
    lockInode,            \* Nat (inode identity of current lock file, 0 if absent)
    outGenContent,        \* "none" | "v1" | "v2" | "tampered"
    outGenKind,           \* "none" | "file" | "symlink"
    outGenInode,          \* Nat
    outRepKind,           \* "none" | "clean" | "failure"
    outRepOwner,          \* "none" \cup Workers
    outRepSource,         \* "none" | "v1" | "v2"
    outRepDiagVer,        \* "none" | "v1" | "v2"
    nextInode,            \* Nat
    advBudget,            \* Bounded external adversary interventions (keeps state space finite)

    \* Per-worker render-check execution state
    wState,               \* [Workers -> record]
    postVerifyTamper,     \* [Workers -> BOOLEAN] (adversary acted strictly after worker passed PostPersistVerify)

    \* Honest kernel/failure boundary trackers (not safety latches)
    posixRenameToctou,    \* TRUE if adversary swapped generated.yaml in the Lstat->Rename window
    posixLockUnlinkToctou,\* TRUE if adversary swapped lock file in the Close Lstat->Remove window
    postPersistSecondFail \* TRUE if second failure persist failed after lock loss (worker exits Failed)

vars == <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
          outRepKind, outRepOwner, outRepSource, outRepDiagVer,
          nextInode, advBudget, wState, postVerifyTamper,
          posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

InitWorker ==
    [ pc                         |-> "Idle",
      reqChartVer                |-> "v1",
      renderedVer                |-> "v1",
      checkedVer                 |-> "none",
      lockSnap                   |-> 0,
      lstatInode                 |-> 0,
      lstatWasNone               |-> TRUE,
      preFailed                  |-> FALSE,
      artTamperedBeforePreVerify |-> FALSE ]

Init ==
    /\ chartVer = "v1"
    /\ lockOwner = "none"
    /\ lockInode = 0
    /\ outGenContent = "none"
    /\ outGenKind = "none"
    /\ outGenInode = 0
    /\ outRepKind = "none"
    /\ outRepOwner = "none"
    /\ outRepSource = "none"
    /\ outRepDiagVer = "none"
    /\ nextInode = 1
    /\ advBudget = 2
    /\ wState = [w \in Workers |-> InitWorker]
    /\ postVerifyTamper = [w \in Workers |-> FALSE]
    /\ posixRenameToctou = FALSE
    /\ posixLockUnlinkToctou = FALSE
    /\ postPersistSecondFail = FALSE

MarkPostVerifyTamper ==
    [w \in Workers |->
        postVerifyTamper[w] \/ (wState[w].pc \in {"SealCheck", "CloseCheckLockDone", "CloseRemoveLockDone", "Done"})]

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
                             [pc                         |-> "BeforeWriteGenLstat",
                              reqChartVer                |-> chartVer,
                              renderedVer                |-> chartVer,
                              checkedVer                 |-> "none",
                              lockSnap                   |-> nextInode,
                              lstatInode                 |-> 0,
                              lstatWasNone               |-> TRUE,
                              preFailed                  |-> FALSE,
                              artTamperedBeforePreVerify |-> FALSE]]
    /\ UNCHANGED <<chartVer, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer, advBudget,
                   postVerifyTamper, posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* Step 2a: customRenderOutput.write("generated.yaml") -> check() + initial Lstat(name)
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
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer,
                   nextInode, advBudget, postVerifyTamper,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* Step 2b (fresh file): check() + atomic o.root.Link(tmp, name) -> fails EEXIST if symlink/file appeared
WriteGenFreshLink(w) ==
    /\ wState[w].pc = "BeforeWriteGenLink"
    /\ nextInode <= 8
    /\ IF lockOwner # w \/ lockInode # wState[w].lockSnap THEN
           /\ wState' = [wState EXCEPT ![w].pc = "CloseCheckLock"]
           /\ UNCHANGED <<outGenContent, outGenKind, outGenInode, nextInode>>
       ELSE IF outGenKind # "none" THEN
           \* Kernel linkat refuses with EEXIST whenever a symlink or file appeared,
           \* leaving outGenKind untouched and aborting to CloseCheckLock.
           /\ wState' = [wState EXCEPT ![w].pc = "CloseCheckLock"]
           /\ UNCHANGED <<outGenContent, outGenKind, outGenInode, nextInode>>
       ELSE
           /\ outGenContent' = wState[w].renderedVer
           /\ outGenKind'    = "file"
           /\ outGenInode'   = nextInode
           /\ nextInode'     = nextInode + 1
           /\ wState'        = [wState EXCEPT ![w].pc = "CheckGenerated"]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outRepKind, outRepOwner, outRepSource, outRepDiagVer,
                   advBudget, postVerifyTamper,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* Step 2c (overwrite part 1): check() + second Lstat(name) before Rename (cmd_render.go:778, 794)
WriteGenRecheckLstat(w) ==
    /\ wState[w].pc = "BeforeWriteGenRecheckLstat"
    /\ IF lockOwner # w \/ lockInode # wState[w].lockSnap \/ outGenKind # "file" \/ outGenInode # wState[w].lstatInode THEN
           /\ wState' = [wState EXCEPT ![w].pc = "CloseCheckLock"]
       ELSE
           /\ wState' = [wState EXCEPT ![w].pc = "BeforeWriteGenRename"]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer,
                   nextInode, advBudget, postVerifyTamper,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* Step 2d (overwrite part 2): non-atomic o.root.Rename(tmp, name) (cmd_render.go:798)
\* POSIX renameat replaces the directory entry itself (never writes through a symlink target),
\* while a same-UID swap in the Lstat->Rename window is tracked honestly via posixRenameToctou.
WriteGenRename(w) ==
    /\ wState[w].pc = "BeforeWriteGenRename"
    /\ nextInode <= 8
    /\ LET swappedInWindow == (outGenKind # "file") \/ (outGenInode # wState[w].lstatInode)
                              \/ (lockOwner # w) \/ (lockInode # wState[w].lockSnap)
       IN /\ outGenContent'     = wState[w].renderedVer
          /\ outGenKind'        = "file"
          /\ outGenInode'       = nextInode
          /\ nextInode'         = nextInode + 1
          /\ posixRenameToctou' = (posixRenameToctou \/ swappedInWindow)
          /\ wState'            = [wState EXCEPT ![w].pc = "CheckGenerated"]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer,
                   advBudget, postVerifyTamper, posixLockUnlinkToctou, postPersistSecondFail>>

\* Step 3: checkReportContextWithBuffers validates in-memory renderedVer directly.
CheckGenerated(w) ==
    /\ wState[w].pc = "CheckGenerated"
    /\ wState' = [wState EXCEPT ![w] =
                      [@ EXCEPT
                          !.pc         = "PrePersistVerify",
                          !.checkedVer = wState[w].renderedVer]]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer,
                   nextInode, advBudget, postVerifyTamper,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* Step 4a: checkUnchanged + custom.verifyArtifact("generated.yaml", rendered) BEFORE persist(rep)
PrePersistVerify(w) ==
    /\ wState[w].pc = "PrePersistVerify"
    /\ LET bad == \/ chartVer # wState[w].reqChartVer
                  \/ lockOwner # w
                  \/ lockInode # wState[w].lockSnap
                  \/ outGenKind # "file"
                  \/ outGenContent # wState[w].renderedVer
       IN wState' = [wState EXCEPT ![w] = [@ EXCEPT !.pc = "PersistReport", !.preFailed = bad]]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer,
                   nextInode, advBudget, postVerifyTamper,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* Step 4b: persist(rep) writes failure report if preFailed, else clean report (requires intact lock)
PersistReport(w) ==
    /\ wState[w].pc = "PersistReport"
    /\ IF lockOwner # w \/ lockInode # wState[w].lockSnap THEN
           /\ wState' = [wState EXCEPT ![w].pc = "CloseCheckLock"]
           /\ UNCHANGED <<outRepKind, outRepOwner, outRepSource, outRepDiagVer>>
       ELSE IF wState[w].preFailed THEN
           /\ outRepKind'    = "failure"
           /\ outRepOwner'   = w
           /\ outRepSource'  = "none"
           /\ outRepDiagVer' = "none"
           /\ wState'        = [wState EXCEPT ![w].pc = "CloseCheckLock"]
       ELSE
           /\ outRepKind'    = "clean"
           /\ outRepOwner'   = w
           /\ outRepSource'  = wState[w].reqChartVer
           /\ outRepDiagVer' = wState[w].checkedVer
           /\ wState'        = [wState EXCEPT ![w].pc = "PostPersistVerify"]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   nextInode, advBudget, postVerifyTamper,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* Step 4c: post-persist checkUnchanged + verifyArtifact (cmd_render.go:516-520)
PostPersistVerify(w) ==
    /\ wState[w].pc = "PostPersistVerify"
    /\ LET bad == \/ chartVer # wState[w].reqChartVer
                  \/ lockOwner # w
                  \/ lockInode # wState[w].lockSnap
                  \/ outGenKind # "file"
                  \/ outGenContent # wState[w].renderedVer
       IN IF bad THEN
              wState' = [wState EXCEPT ![w].pc = "PostPersistFailureReport"]
          ELSE
              wState' = [wState EXCEPT ![w].pc = "SealCheck"]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer,
                   nextInode, advBudget, postVerifyTamper,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* Step 4d: second persist(rep) after postErr != nil (cmd_render.go:523-525)
\* Honestly models lock-loss failure: worker exits Failed (never Done) and records postPersistSecondFail.
PostPersistFailureReport(w) ==
    /\ wState[w].pc = "PostPersistFailureReport"
    /\ IF lockOwner = w /\ lockInode = wState[w].lockSnap THEN
           /\ outRepKind'            = "failure"
           /\ outRepOwner'           = w
           /\ outRepSource'          = "none"
           /\ outRepDiagVer'         = "none"
           /\ postPersistSecondFail' = postPersistSecondFail
           /\ wState'                = [wState EXCEPT ![w].pc = "CloseCheckLock"]
       ELSE
           /\ postPersistSecondFail' = TRUE
           /\ wState'                = [wState EXCEPT ![w].pc = "CloseCheckLock"]
           /\ UNCHANGED <<outRepKind, outRepOwner, outRepSource, outRepDiagVer>>
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   nextInode, advBudget, postVerifyTamper,
                   posixRenameToctou, posixLockUnlinkToctou>>

\* Step 4e: seal() -> custom.check() before returning Done (cmd_render.go:528)
SealCheck(w) ==
    /\ wState[w].pc = "SealCheck"
    /\ IF lockOwner = w /\ lockInode = wState[w].lockSnap THEN
           wState' = [wState EXCEPT ![w].pc = "CloseCheckLockDone"]
       ELSE
           wState' = [wState EXCEPT ![w].pc = "CloseCheckLock"]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer,
                   nextInode, advBudget, postVerifyTamper,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* Step 5a: customRenderOutput.close() -> Lstat(.argocd-render.lock) (cmd_render.go:696)
CloseCheckLock(w) ==
    /\ wState[w].pc \in {"CloseCheckLock", "CloseCheckLockDone"}
    /\ LET targetTerminal == IF wState[w].pc = "CloseCheckLockDone" THEN "Done" ELSE "Failed"
       IN IF lockOwner = w /\ lockInode = wState[w].lockSnap THEN
              wState' = [wState EXCEPT ![w].pc = IF targetTerminal = "Done" THEN "CloseRemoveLockDone" ELSE "CloseRemoveLock"]
          ELSE
              wState' = [wState EXCEPT ![w].pc = targetTerminal]
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer,
                   nextInode, advBudget, postVerifyTamper,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* Step 5b: customRenderOutput.close() -> Remove(.argocd-render.lock) (cmd_render.go:697)
CloseRemoveLock(w) ==
    /\ wState[w].pc \in {"CloseRemoveLock", "CloseRemoveLockDone"}
    /\ LET targetTerminal == IF wState[w].pc = "CloseRemoveLockDone" THEN "Done" ELSE "Failed"
           swappedLock    == (lockOwner # w) \/ (lockInode # wState[w].lockSnap)
       IN /\ lockOwner'             = "none"
          /\ lockInode'             = 0
          /\ posixLockUnlinkToctou' = (posixLockUnlinkToctou \/ swappedLock)
          /\ wState'                = [wState EXCEPT ![w].pc = targetTerminal]
    /\ UNCHANGED <<chartVer, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer, nextInode, advBudget,
                   postVerifyTamper, posixRenameToctou, postPersistSecondFail>>

\* External adversary: mutates chart source on disk
MutateChart(v) ==
    /\ advBudget > 0
    /\ chartVer # v
    /\ chartVer'         = v
    /\ advBudget'        = advBudget - 1
    /\ postVerifyTamper' = MarkPostVerifyTamper
    /\ UNCHANGED <<lockOwner, lockInode, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer, nextInode, wState,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* External adversary: replaces or creates generated.yaml as a symlink at any step
ExternalReplaceWithSymlink ==
    /\ advBudget > 0
    /\ outGenKind # "symlink"
    /\ outGenKind'       = "symlink"
    /\ outGenContent'    = "tampered"
    /\ outGenInode'      = 0
    /\ advBudget'        = advBudget - 1
    /\ wState'           = [w \in Workers |->
                                IF wState[w].pc \in {"CheckGenerated", "PrePersistVerify"}
                                THEN [wState[w] EXCEPT !.artTamperedBeforePreVerify = TRUE]
                                ELSE wState[w]]
    /\ postVerifyTamper' = MarkPostVerifyTamper
    /\ UNCHANGED <<chartVer, lockOwner, lockInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer, nextInode,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* External adversary: tampers with generated.yaml content (regular file overwrite)
ExternalTamperGenContent ==
    /\ advBudget > 0
    /\ outGenKind = "file"
    /\ outGenContent # "tampered"
    /\ outGenContent'    = "tampered"
    /\ advBudget'        = advBudget - 1
    /\ wState'           = [w \in Workers |->
                                IF wState[w].pc \in {"CheckGenerated", "PrePersistVerify"}
                                THEN [wState[w] EXCEPT !.artTamperedBeforePreVerify = TRUE]
                                ELSE wState[w]]
    /\ postVerifyTamper' = MarkPostVerifyTamper
    /\ UNCHANGED <<chartVer, lockOwner, lockInode, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer, nextInode,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

\* External adversary: removes or replaces .argocd-render.lock (activates all lost-lock branches!)
ExternalTamperLockDelete ==
    /\ advBudget > 0
    /\ lockOwner \in Workers
    /\ lockOwner'        = "none"
    /\ lockInode'        = 0
    /\ advBudget'        = advBudget - 1
    /\ postVerifyTamper' = MarkPostVerifyTamper
    /\ UNCHANGED <<chartVer, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer, nextInode, wState,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

ExternalTamperLockReplace ==
    /\ advBudget > 0
    /\ lockOwner \in Workers
    /\ nextInode <= 8
    /\ lockOwner'        = "external"
    /\ lockInode'        = nextInode
    /\ nextInode'        = nextInode + 1
    /\ advBudget'        = advBudget - 1
    /\ postVerifyTamper' = MarkPostVerifyTamper
    /\ UNCHANGED <<chartVer, outGenContent, outGenKind, outGenInode,
                   outRepKind, outRepOwner, outRepSource, outRepDiagVer, wState,
                   posixRenameToctou, posixLockUnlinkToctou, postPersistSecondFail>>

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
    \/ \E w \in Workers : PostPersistFailureReport(w)
    \/ \E w \in Workers : SealCheck(w)
    \/ \E w \in Workers : CloseCheckLock(w)
    \/ \E w \in Workers : CloseRemoveLock(w)
    \/ \E v \in ChartVersions : MutateChart(v)
    \/ ExternalReplaceWithSymlink
    \/ ExternalTamperGenContent
    \/ ExternalTamperLockDelete
    \/ ExternalTamperLockReplace
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* STATE-BASED SAFETY INVARIANTS & ACTION PROPERTIES (all non-vacuous and falsifiable)

NoPrematureCleanReport ==
    \A w \in Workers :
        /\ (wState[w].preFailed =>
                /\ wState[w].pc \notin {"PostPersistVerify", "PostPersistFailureReport", "SealCheck", "CloseCheckLockDone", "CloseRemoveLockDone", "Done"}
                /\ (outRepOwner = w => outRepKind # "clean"))
        /\ ((wState[w].artTamperedBeforePreVerify /\ outRepOwner = w) => outRepKind # "clean")

NoTornRenderEvidence ==
    \A w \in Workers :
        ( /\ wState[w].pc \in {"CloseCheckLockDone", "CloseRemoveLockDone", "Done"}
          /\ (wState[w].pc # "Done" \/ outRepOwner = w)
          /\ ~postVerifyTamper[w] ) =>
            /\ outRepKind = "clean"
            /\ outRepOwner = w
            /\ outGenKind = "file"
            /\ outGenContent # "tampered"
            /\ outGenContent = outRepDiagVer
            /\ outGenContent = wState[w].reqChartVer
            /\ outRepSource = wState[w].reqChartVer
            /\ outRepDiagVer = wState[w].reqChartVer
            /\ chartVer = wState[w].reqChartVer

ExclusiveLockMutualExclusion ==
    Cardinality({w \in Workers :
        wState[w].pc \notin {"Idle", "Done", "Failed"}
        /\ lockOwner = w
        /\ lockInode = wState[w].lockSnap}) <= 1

\* Action property (non-vacuous and falsifiable): whenever generated.yaml is a symlink,
\* no worker stepping from Lstat, fresh-create Link (must refuse EEXIST and preserve
\* outGenKind = "symlink"), overwrite recheck Lstat, PrePersistVerify (must flag preFailed),
\* or PostPersistVerify (must not reach SealCheck) may accept or overwrite the symlink.
NoCustomOutputSymlinkRace ==
    [][\A w \in Workers :
        (outGenKind = "symlink" /\ wState'[w].pc # wState[w].pc) =>
            /\ (wState[w].pc = "BeforeWriteGenLstat" =>
                    wState'[w].pc \notin {"BeforeWriteGenLink", "BeforeWriteGenRecheckLstat"})
            /\ (wState[w].pc = "BeforeWriteGenLink" =>
                    /\ wState'[w].pc # "CheckGenerated"
                    /\ outGenKind' = "symlink")
            /\ (wState[w].pc = "BeforeWriteGenRecheckLstat" =>
                    wState'[w].pc # "BeforeWriteGenRename")
            /\ (wState[w].pc = "PrePersistVerify" =>
                    (wState'[w].pc = "PersistReport" => wState'[w].preFailed))
            /\ (wState[w].pc = "PostPersistVerify" =>
                    wState'[w].pc # "SealCheck")]_vars

=============================================================================
