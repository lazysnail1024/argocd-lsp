------------------------ MODULE SummaryHomomorphism -------------------------
(*
 * Faithful TLA+ algebraic model comparing full analysis.Document vs
 * detached compact Summary.Documents produced by Summarize / detachDocument.
 *
 * @go: internal/analysis/summary.go:48-284 (Summarize, detachDocument, summaryScalar)
 * @go: internal/analysis/domain.go:127-289 (Domain, domainApplication)
 * @go: internal/analysis/rename.go:150-261 (projectSite, projectRenameSites)
 * @go: internal/analysis/queries.go:458-478 (ReferencesExplained unknown path checks)
 * @go: internal/analysis/appset.go:16-105 (appSet unknown["spec"] on dynamic templatePatch)
 *
 * Verifies:
 *   1. DomainHomomorphism: Domain(Detach(doc)) = Domain(doc)
 *   2. RenameRefusalHomomorphism: projectRenameSites(Detach(doc)) agrees with
 *      projectRenameSites(doc) on refusal vs acceptance!
 *   3. ReferencesRenameUnknownParity: projectRenameSites refuses DYNAMIC_REFERENCE
 *      whenever ReferencesExplained refuses due to UnknownPaths ("", "spec", "spec/project")!
 *)
EXTENDS Naturals, FiniteSets

\* Document kinds
Kinds == {"Application", "AppProject", "ApplicationSet"}

\* Abstract spec shapes:
\*   "absent"  : spec key absent from document
\*   "nonmap"  : spec present with non-map value (e.g. spec: "bad" or spec: 123)
\*   "map_none": spec is map without project
\*   "map_proj": spec is map with literal project: "p1"
\*   "map_dyn" : spec is map with dynamic project: "{{.proj}}"
SpecShapes == {"absent", "nonmap", "map_none", "map_proj", "map_dyn"}

\* Abstract UnknownPaths flags (subset of {"root", "spec", "spec/project"})
UnknownKeys == {"root", "spec", "spec/project"}

\* Origin provenance at spec/project
OriginKinds == {"exact", "derived", "ambiguous"}

VARIABLES
    kind,           \* Kinds
    specShape,      \* SpecShapes (for Application or ApplicationSet template)
    unknownPaths,   \* SUBSET UnknownKeys
    originKind,     \* OriginKinds
    multilineRaw,   \* BOOLEAN (YAML block/multiline scalar at spec/project)
    hasDynPatch     \* BOOLEAN (for ApplicationSet: dynamic templatePatch sets unknown["spec"] = TRUE!)

vars == <<kind, specShape, unknownPaths, originKind, multilineRaw, hasDynPatch>>

\* Effective UnknownPaths produced by appSet() for ApplicationSet (appset.go:25-29, 92)
EffectiveUnknown(k, unk, dynPatch) ==
    IF k = "ApplicationSet" /\ dynPatch THEN unk \cup {"spec"}
    ELSE unk

\* Faithful model of FIXED detachDocument(orig) in internal/analysis/summary.go:127-236:
\*   Preserves non-map "spec" via summaryScalar and omits absent "spec".
DetachSpecShape(k, sh) == sh

\* Faithful model of FIXED projectSite() exactness (rename.go:150-160, summary.go:148-160):
\*   Compact doc precomputes exactScalar matching full doc's single-line scalar check.
SiteExactFull(origK, ml)    == (origK = "exact") /\ (~ml)
SiteExactCompact(origK, ml) == (origK = "exact") /\ (~ml)

\* Faithful model of FIXED projectRenameSites() refusal/result on ONE document (rename.go:180-260)
\* Returns: "ok_none" | "ok_exact" | "ok_inexact" | "INPUT_UNAVAILABLE" | "DYNAMIC_REFERENCE"
RenameSiteEval(isCompact, k, sh, unk, origK, ml, dynPatch) ==
    IF k = "AppProject" THEN "ok_none"
    ELSE
        LET effSh  == IF isCompact THEN DetachSpecShape(k, sh) ELSE sh
            effUnk == EffectiveUnknown(k, unk, dynPatch)
            anyUnk == ("root" \in effUnk) \/ ("spec" \in effUnk) \/ ("spec/project" \in effUnk)
        IN IF effSh = "nonmap" THEN
               IF k = "ApplicationSet" THEN "DYNAMIC_REFERENCE" ELSE "INPUT_UNAVAILABLE"
           ELSE IF effSh = "absent" THEN
               IF k = "ApplicationSet" THEN "DYNAMIC_REFERENCE"
               ELSE IF anyUnk THEN "DYNAMIC_REFERENCE"
               ELSE "ok_none"
           ELSE
               \* effSh is a map ("map_none", "map_proj", "map_dyn")
               LET present == effSh \in {"map_proj", "map_dyn"}
               IN IF (~present) /\ (~anyUnk) THEN "ok_none"
                  ELSE IF anyUnk \/ effSh = "map_dyn" THEN "DYNAMIC_REFERENCE"
                  ELSE
                      LET ex == IF isCompact THEN SiteExactCompact(origK, ml) ELSE SiteExactFull(origK, ml)
                      IN IF ex THEN "ok_exact" ELSE "ok_inexact"

\* Faithful model of ReferencesExplained() unknown-path refusal (queries.go:465-477)
\* Checks ALL THREE: doc.UnknownPaths[""] || doc.UnknownPaths["spec"] || doc.UnknownPaths["spec/project"]!
ReferencesRefusesUnknown(k, sh, unk, dynPatch) ==
    IF k = "AppProject" THEN FALSE
    ELSE
        LET effUnk == EffectiveUnknown(k, unk, dynPatch)
            present == sh \in {"map_proj", "map_dyn"}
            anyUnk == ("root" \in effUnk) \/ ("spec" \in effUnk) \/ ("spec/project" \in effUnk)
        IN (present \/ anyUnk) /\ (sh = "map_dyn" \/ anyUnk)

\* Faithful model of Domain() project-ref diagnostic decision (domain.go:199-215)
\* Both full and compact check literal(spec["project"]) != ""; "nonmap" has specObj == nil -> "".
DomainProjCheck(isCompact, k, sh) ==
    IF k = "AppProject" THEN "none"
    ELSE LET effSh == IF isCompact THEN DetachSpecShape(k, sh) ELSE sh
         IN IF effSh = "map_proj" THEN "check_p1"
            ELSE IF effSh = "map_dyn" THEN "check_dyn"
            ELSE "none"

Init ==
    /\ kind \in Kinds
    /\ specShape \in SpecShapes
    /\ unknownPaths \in SUBSET UnknownKeys
    /\ originKind \in OriginKinds
    /\ multilineRaw \in BOOLEAN
    /\ hasDynPatch \in BOOLEAN

Next == UNCHANGED vars

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

\* Inv1: Domain() behaves identically on full Document and compact detached Document!
DomainHomomorphism ==
    DomainProjCheck(FALSE, kind, specShape) = DomainProjCheck(TRUE, kind, specShape)

\* Inv2 (BUG HUNT TARGET H5a):
\*   projectRenameSites() refusal/result MUST agree between full Document and compact detached Document!
RenameRefusalHomomorphism ==
    RenameSiteEval(FALSE, kind, specShape, unknownPaths, originKind, multilineRaw, hasDynPatch) =
    RenameSiteEval(TRUE,  kind, specShape, unknownPaths, originKind, multilineRaw, hasDynPatch)

\* Inv3 (BUG HUNT TARGET H5b):
\*   Whenever ReferencesExplained() refuses a scope due to unknown/dynamic project paths
\*   (including dynamic templatePatch setting unknown["spec"] = TRUE!), projectRenameSites()
\*   MUST ALSO refuse with DYNAMIC_REFERENCE (never allow cross-file rename over unknown spec)!
ReferencesRenameUnknownParity ==
    ReferencesRefusesUnknown(kind, specShape, unknownPaths, hasDynPatch) =>
        (RenameSiteEval(FALSE, kind, specShape, unknownPaths, originKind, multilineRaw, hasDynPatch)
            \in {"DYNAMIC_REFERENCE", "INPUT_UNAVAILABLE"})

=============================================================================
