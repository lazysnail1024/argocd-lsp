--------------------------- MODULE ToolkitSource ---------------------------
(*
 * Foundation contract model for k8s-crd-toolkit/source and k8s-crd-toolkit/edit.
 *
 * @go-contract: contracts/toolkit-design-8.md (source, edit)
 * Pure ASCII TLA+ library module providing immutable snapshot coordinates,
 * monotonic revision checks, and atomic non-overlapping edit plan checks.
 *)
EXTENDS Naturals, Sequences, FiniteSets

\* Half-open byte span [start, end) inside a document of length docLen.
ValidSpan(sp, docLen) ==
    /\ sp.start \in 0..docLen
    /\ sp.end \in 0..docLen
    /\ sp.start <= sp.end

\* Two spans overlap or insert at the same point (disallowed by edit.Apply).
\* Adjacent replacements (a.end = b.start where at least one is non-empty)
\* or a single insertion at a replacement boundary are allowed.
EditConflict(a, b) ==
    LET aIns == a.start = a.end
        bIns == b.start = b.end
    IN IF aIns /\ bIns
       THEN a.start = b.start
       ELSE IF aIns
            THEN (a.start > b.start) /\ (a.start < b.end)
            ELSE IF bIns
                 THEN (b.start > a.start) /\ (b.start < a.end)
                 ELSE (a.start < b.end) /\ (b.start < a.end)

\* Check whether all replacements in a sequence are pairwise conflict-free.
ReplacementsNonConflicting(reps) ==
    \A i, j \in 1..Len(reps) :
        i # j => ~EditConflict(reps[i].span, reps[j].span)

\* Preconditions for edit.Apply(base, nextRev, plan):
\*   - base.revision = plan.baseRev
\*   - nextRev > base.revision
\*   - every replacement span is in bounds, matches expected slice, non-conflicting.
EditPlanApplicable(baseSnap, nextRev, plan, sliceMatches) ==
    /\ baseSnap.rev = plan.baseRev
    /\ nextRev > baseSnap.rev
    /\ \A i \in 1..Len(plan.reps) :
        /\ ValidSpan(plan.reps[i].span, baseSnap.len)
        /\ sliceMatches[i]
    /\ ReplacementsNonConflicting(plan.reps)

\* Resulting byte length after applying non-conflicting replacements to baseLen.
RECURSIVE ReplacementsDelta(_)
ReplacementsDelta(reps) ==
    IF Len(reps) = 0 THEN 0
    ELSE LET h == Head(reps)
         IN (h.newLen - (h.span.end - h.span.start)) + ReplacementsDelta(Tail(reps))

=============================================================================
