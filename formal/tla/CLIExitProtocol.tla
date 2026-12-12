--------------------------- MODULE CLIExitProtocol --------------------------
(*
 * Faithful TLA+ model of CLI exit-code and completeness invariants across:
 *   @go: internal/cli/cmd_check.go:190-210 (check exit codes 0/1/2/3)
 *   @go: internal/cli/cmd_compat.go:99-110 (explain-compatibility exit codes 0/2/3)
 *   @go: internal/cli/cmd_render.go:229-243 (renderFailureReport exit codes 2/3)
 *)
EXTENDS Naturals

VARIABLES
    loadErr,
    hasCfgErr,
    allTargetsComplete,
    hasSev1,
    hasSev2,
    warningsAsErrors,
    ctxCanceled,
    ctxDeadline

vars == <<loadErr, hasCfgErr, allTargetsComplete, hasSev1, hasSev2,
          warningsAsErrors, ctxCanceled, ctxDeadline>>

CtxErr == ctxCanceled \/ ctxDeadline

AnalysisComplete ==
    (~CtxErr) /\ (~loadErr) /\ (~hasCfgErr) /\ allTargetsComplete

ExitCode ==
    IF CtxErr THEN 3
    ELSE IF ~AnalysisComplete THEN 2
    ELSE IF hasSev1 \/ (warningsAsErrors /\ hasSev2) THEN 1
    ELSE 0

Init ==
    /\ loadErr \in BOOLEAN
    /\ hasCfgErr \in BOOLEAN
    /\ allTargetsComplete \in BOOLEAN
    /\ hasSev1 \in BOOLEAN
    /\ hasSev2 \in BOOLEAN
    /\ warningsAsErrors \in BOOLEAN
    /\ ctxCanceled \in BOOLEAN
    /\ ctxDeadline \in BOOLEAN

Next == UNCHANGED vars

Spec == Init /\ [][Next]_vars

\* INVARIANTS
ExitZeroImpliesCompleteAndClean ==
    (ExitCode = 0) =>
        /\ AnalysisComplete
        /\ ~hasSev1
        /\ ~(warningsAsErrors /\ hasSev2)

ExitOneImpliesCompleteWithFindings ==
    (ExitCode = 1) =>
        /\ AnalysisComplete
        /\ (hasSev1 \/ (warningsAsErrors /\ hasSev2))

ExitThreeIffContextEnded ==
    (ExitCode = 3) <=> CtxErr

IncompleteWithoutCancelIsExitTwo ==
    (~CtxErr /\ ~AnalysisComplete) => (ExitCode = 2)

=============================================================================
