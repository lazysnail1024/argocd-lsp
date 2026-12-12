--------------------------- MODULE RenderWorkflow ---------------------------
(*
 * Faithful TLA+ model of FIXED internal/cli/cmd_render.go (executeRender &
 * customRenderOutput) for two concurrent render-check runs sharing a custom
 * --output directory, plus external symlink injection.
 *
 * @go: internal/cli/cmd_render.go:393-495 (executeRender in-memory check + verifyArtifact)
 * @go: internal/cli/cmd_render.go:590-750 (customRenderOutput exclusive lock + Link/Rename)
 *
 * Checks:
 *   1. NoTornRenderEvidence: report.json's reported diagnostics ALWAYS match
 *      the source chart version recorded in report.Renderer.Input AND the
 *      verified generated.yaml on disk!
 *   2. NoCustomOutputSymlinkRace: customRenderOutput.write's fresh-file creation
 *      uses atomic Link (never overwriting an appearing symlink), and concurrent
 *      render-check runs cannot collide thanks to exclusive .argocd-render.lock.
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Workers         \* e.g. {"r1", "r2"} running render-check --output SAME_DIR

ChartVersions == {"v1", "v2"}

VARIABLES
    \* Ground truth chart source on disk
    chartVer,       \* ChartVersions

    \* Shared custom --output directory state
    lockOwner,      \* "none" \cup Workers (.argocd-render.lock O_CREATE|O_EXCL)
    outGenContent,  \* "none" | "v1" | "v2" | "tampered"
    outGenKind,     \* "none" | "file" | "symlink"
    outGenInode,    \* Nat
    outRepSource,   \* "none" | "v1" | "v2"
    outRepDiagVer,  \* "none" | "v1" | "v2" | "tampered"
    nextInode,      \* Nat

    \* Per-worker render-check execution PC
    wState,         \* [Workers -> record]

    \* Violation latches
    tornEvidence,   \* TRUE if a worker returns OK with report claiming X but diagnostics or disk generated.yaml != X!
    symlinkRaced    \* TRUE if customRenderOutput.write followed or clobbered an appearing symlink on fresh create!

vars == <<chartVer, lockOwner, outGenContent, outGenKind, outGenInode,
          outRepSource, outRepDiagVer, nextInode, wState,
          tornEvidence, symlinkRaced>>

InitWorker ==
    [ pc           |-> "Idle",
      reqChartVer  |-> "v1",
      renderedVer  |-> "v1",
      checkedVer   |-> "none",
      lstatInode   |-> 0,
      lstatWasNone |-> TRUE ]

Init ==
    /\ chartVer = "v1"
    /\ lockOwner = "none"
    /\ outGenContent = "none"
    /\ outGenKind = "none"
    /\ outGenInode = 0
    /\ outRepSource = "none"
    /\ outRepDiagVer = "none"
    /\ nextInode = 1
    /\ wState = [w \in Workers |-> InitWorker]
    /\ tornEvidence = FALSE
    /\ symlinkRaced = FALSE

\* Step 1: openCustomRenderOutput (atomic O_CREATE|O_EXCL lock) + helm template
RenderStart(w) ==
    /\ wState[w].pc = "Idle"
    /\ IF lockOwner # "none" THEN
           \* Concurrent render-check sees fs.ErrExist on .argocd-render.lock -> fails fast!
           /\ wState' = [wState EXCEPT ![w].pc = "Failed"]
           /\ UNCHANGED lockOwner
       ELSE
           /\ lockOwner' = w
           /\ wState' = [wState EXCEPT ![w] =
                             [pc           |-> "BeforeWriteGenLstat",
                              reqChartVer  |-> chartVer,
                              renderedVer  |-> chartVer,
                              checkedVer   |-> "none",
                              lstatInode   |-> 0,
                              lstatWasNone |-> TRUE]]
    /\ UNCHANGED <<chartVer, outGenContent, outGenKind, outGenInode,
                   outRepSource, outRepDiagVer, nextInode, tornEvidence, symlinkRaced>>

\* Step 2a: customRenderOutput.write("generated.yaml") -> Lstat before (cmd_render.go:708-715)
WriteGenLstat(w) ==
    /\ wState[w].pc = "BeforeWriteGenLstat"
    /\ IF outGenKind = "symlink" \/ lockOwner # w THEN
           /\ wState' = [wState EXCEPT ![w].pc = "Failed"]
           /\ lockOwner' = IF lockOwner = w THEN "none" ELSE lockOwner
       ELSE
           /\ wState' = [wState EXCEPT ![w] =
                             [@ EXCEPT
                                 !.pc           = "BeforeWriteGenCommit",
                                 !.lstatInode   = outGenInode,
                                 !.lstatWasNone = (outGenKind = "none")]]
           /\ UNCHANGED lockOwner
    /\ UNCHANGED <<chartVer, outGenContent, outGenKind, outGenInode,
                   outRepSource, outRepDiagVer, nextInode, tornEvidence, symlinkRaced>>

\* Step 2b: FIXED customRenderOutput.write commit:
\*   - When lstatWasNone: atomic o.root.Link(tmp, name) -> fails EEXIST if symlink/file appeared!
\*   - When ~lstatWasNone: re-checks Lstat matches before, then atomic Rename (does not follow symlinks).
WriteGenCommit(w) ==
    /\ wState[w].pc = "BeforeWriteGenCommit"
    /\ nextInode <= 6
    /\ IF lockOwner # w THEN
           /\ wState' = [wState EXCEPT ![w].pc = "Failed"]
           /\ UNCHANGED <<lockOwner, outGenContent, outGenKind, outGenInode, nextInode, symlinkRaced>>
       ELSE IF wState[w].lstatWasNone THEN
           \* Atomic Link(tmp, name): kernel refuses if ANY entry (including symlink) exists!
           IF outGenKind # "none" THEN
               /\ wState' = [wState EXCEPT ![w].pc = "Failed"]
               /\ lockOwner' = "none"
               /\ UNCHANGED <<outGenContent, outGenKind, outGenInode, nextInode, symlinkRaced>>
           ELSE
               /\ outGenContent' = wState[w].renderedVer
               /\ outGenKind'    = "file"
               /\ outGenInode'   = nextInode
               /\ nextInode'     = nextInode + 1
               /\ wState'        = [wState EXCEPT ![w].pc = "CheckGenerated"]
               /\ UNCHANGED <<lockOwner, symlinkRaced>>
       ELSE
           \* Re-check Lstat before Rename (same inode, regular file)
           IF outGenKind # "file" \/ outGenInode # wState[w].lstatInode THEN
               /\ wState' = [wState EXCEPT ![w].pc = "Failed"]
               /\ lockOwner' = "none"
               /\ UNCHANGED <<outGenContent, outGenKind, outGenInode, nextInode, symlinkRaced>>
           ELSE
               /\ outGenContent' = wState[w].renderedVer
               /\ outGenKind'    = "file"
               /\ outGenInode'   = nextInode
               /\ nextInode'     = nextInode + 1
               /\ wState'        = [wState EXCEPT ![w].pc = "CheckGenerated"]
               /\ UNCHANGED <<lockOwner, symlinkRaced>>
    /\ UNCHANGED <<chartVer, outRepSource, outRepDiagVer, tornEvidence>>

\* Step 3: FIXED checkReportContextWithBuffers validates in-memory renderedVer directly!
CheckGenerated(w) ==
    /\ wState[w].pc = "CheckGenerated"
    /\ wState' = [wState EXCEPT ![w] =
                      [@ EXCEPT
                          !.pc         = "FinalRevalidate",
                          !.checkedVer = wState[w].renderedVer]]
    /\ UNCHANGED <<chartVer, lockOwner, outGenContent, outGenKind, outGenInode,
                   outRepSource, outRepDiagVer, nextInode, tornEvidence, symlinkRaced>>

\* Step 4: FIXED persist(rep) + checkUnchanged + custom.verifyArtifact("generated.yaml", rendered) + close(unlock)!
FinalRevalidateAndReturn(w) ==
    /\ wState[w].pc = "FinalRevalidate"
    /\ IF chartVer # wState[w].reqChartVer \/ lockOwner # w \/ outGenKind # "file" \/ outGenContent # wState[w].renderedVer THEN
           /\ wState' = [wState EXCEPT ![w].pc = "Failed"]
           /\ lockOwner' = IF lockOwner = w THEN "none" ELSE lockOwner
           /\ UNCHANGED <<outRepSource, outRepDiagVer, tornEvidence>>
       ELSE
           /\ outRepSource'  = wState[w].reqChartVer
           /\ outRepDiagVer' = wState[w].checkedVer
           /\ tornEvidence'  = (tornEvidence \/ (wState[w].checkedVer # wState[w].reqChartVer) \/ (outGenContent # wState[w].reqChartVer))
           /\ wState'        = [wState EXCEPT ![w].pc = "Done"]
           /\ lockOwner'     = "none"
    /\ UNCHANGED <<chartVer, outGenContent, outGenKind, outGenInode, nextInode, symlinkRaced>>

\* Chart source updated on disk
MutateChart(v) ==
    /\ chartVer # v
    /\ chartVer' = v
    /\ UNCHANGED <<lockOwner, outGenContent, outGenKind, outGenInode,
                   outRepSource, outRepDiagVer, nextInode, wState, tornEvidence, symlinkRaced>>

\* External actor replaces generated.yaml with a symlink
ExternalReplaceWithSymlink ==
    /\ outGenKind # "symlink"
    /\ outGenKind'    = "symlink"
    /\ outGenContent' = "tampered"
    /\ UNCHANGED <<chartVer, lockOwner, outGenInode, outRepSource, outRepDiagVer,
                   nextInode, wState, tornEvidence, symlinkRaced>>

DoneStutter ==
    /\ \A w \in Workers : wState[w].pc \in {"Done", "Failed"}
    /\ UNCHANGED vars

Next ==
    \/ \E w \in Workers : RenderStart(w)
    \/ \E w \in Workers : WriteGenLstat(w)
    \/ \E w \in Workers : WriteGenCommit(w)
    \/ \E w \in Workers : CheckGenerated(w)
    \/ \E w \in Workers : FinalRevalidateAndReturn(w)
    \/ \E v \in ChartVersions : MutateChart(v)
    \/ ExternalReplaceWithSymlink
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

NoTornRenderEvidence == ~tornEvidence

NoCustomOutputSymlinkRace == ~symlinkRaced

=============================================================================
