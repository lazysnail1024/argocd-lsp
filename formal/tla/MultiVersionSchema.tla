------------------------- MODULE MultiVersionSchema -------------------------
(*
 * Faithful TLA+ algebraic model of multi-version CRD schema validation,
 * auto-mode version selection, compatibility explanation, and version pinning.
 *
 * @go: internal/assets/assets.go:163-166 (SingleSourceRefs)
 * @go: internal/analysis/analyze.go:217-266 (AnalyzeParsed auto anyOf + UnknownFields)
 * @go: internal/analysis/domain.go:18, 271-286 (sourceRefsActive, CD_VERSION_FEATURE)
 * @go: internal/analysis/compatibility.go:143-280 (compatResource schemaSet \cap semanticSet)
 * @go: internal/lsp/handlers_actions.go:183-225 (pinSafe)
 *
 * Models a representative 3-release slice of the 370-release Argo CD catalog:
 *   v2_14 : allows legacy field "legacyPlug", forbids "modernAuto", SingleSourceRefs = FALSE
 *   v3_4  : forbids "legacyPlug", allows "modernAuto", SingleSourceRefs = FALSE
 *   v3_5  : forbids "legacyPlug", allows "modernAuto", SingleSourceRefs = TRUE
 *
 * Verifies:
 *   1. AutoModeMatchesCompatCandidates: A manifest passes "auto" mode (schema + local domain)
 *      with ZERO severity-1 errors IF AND ONLY IF there exists at least one supported release v
 *      that accepts BOTH its schema AND its local semantic rules!
 *   2. PinSafePreservesZeroNewErrors: Any pin approved by pinSafe introduces no new severity-1 errors.
 *)
EXTENDS Naturals, FiniteSets

Versions == {"v2_14", "v3_4", "v3_5"}

\* Manifest feature flags (Boolean combinations representing real Argo CD Application shapes):
\*   hasLegacyPlug  : uses a field present in 2.x (v2_14) and removed in 3.x (e.g. plugin.name)
\*   hasModernAuto  : uses a field introduced in 3.x (e.g. syncPolicy.automated.enabled)
\*   hasSoleSrcRef  : uses a sole sources[] entry with ref + $ref valueFiles (valid only in >= 3.5!)
\*   hasUnknownFld  : uses a field unknown in ALL supported versions
\*   hasDestConflict: local domain error independent of version (severity 1)

VARIABLES
    hasLegacyPlug,
    hasModernAuto,
    hasSoleSrcRef,
    hasUnknownFld,
    hasDestConflict

vars == <<hasLegacyPlug, hasModernAuto, hasSoleSrcRef, hasUnknownFld, hasDestConflict>>

\* Per-version schema acceptance (compiled CRD schema)
SchemaAccepts(v) ==
    /\ ~hasUnknownFld
    /\ (hasLegacyPlug => (v = "v2_14"))
    /\ (hasModernAuto => (v \in {"v3_4", "v3_5"}))

\* Per-version local semantic rule SingleSourceRefs (assets.go:163-166)
VersionSingleSourceRefs(v) == (v = "v3_5")
AutoSingleSourceRefs == \E v \in Versions : VersionSingleSourceRefs(v)

\* Per-version local domain severity-1 error-free check (domain.go:277-280)
SemanticAccepts(v) ==
    /\ ~hasDestConflict
    /\ (hasSoleSrcRef => VersionSingleSourceRefs(v))

\* Exact CompatibilityAnalyzer.Explain candidate sets (compatibility.go:268-279)
SchemaCandidates   == {v \in Versions : SchemaAccepts(v)}
SemanticCandidates == {v \in Versions : SemanticAccepts(v)}
BothCandidates     == SchemaCandidates \cap SemanticCandidates

\* Exact FIXED "auto" mode check in analyze.go + domain.go:
\*   - Schema check (anyOf over all release schemas): passes iff SchemaCandidates # {}
\*   - Domain check (domain.go:277): uses assets.SingleSourceRefs("auto")
\*   - Joint conflict check (analyze.go autoJointConflict): when SchemaOK /\ DomainOK
\*     and version-sensitive (hasSoleSrcRef), checks schemaSet \cap semanticSet != {}!
AutoModeSchemaOK == SchemaCandidates # {}
AutoModeDomainOK ==
    /\ ~hasDestConflict
    /\ (hasSoleSrcRef => AutoSingleSourceRefs)
AutoJointConflict ==
    /\ AutoModeSchemaOK
    /\ AutoModeDomainOK
    /\ hasSoleSrcRef
    /\ (BothCandidates = {})
AutoModeZeroErrors == AutoModeSchemaOK /\ AutoModeDomainOK /\ ~AutoJointConflict

\* Pinning to target v is safe under pinSafe (handlers_actions.go:183-225) iff
\* every severity-1 error after pinning to v was already present before pinning (auto).
AutoErrors ==
    (IF ~AutoModeSchemaOK THEN {"SCHEMA"} ELSE {}) \cup
    (IF hasDestConflict THEN {"DEST_CONFLICT"} ELSE {}) \cup
    (IF hasSoleSrcRef /\ ~AutoSingleSourceRefs THEN {"CD_VERSION_FEATURE"} ELSE {}) \cup
    (IF AutoJointConflict THEN {"SCHEMA_VERSION_COMBINATION"} ELSE {})

PinnedErrors(v) ==
    (IF ~SchemaAccepts(v) THEN {"SCHEMA"} ELSE {}) \cup
    (IF hasDestConflict THEN {"DEST_CONFLICT"} ELSE {}) \cup
    (IF hasSoleSrcRef /\ ~VersionSingleSourceRefs(v) THEN {"CD_VERSION_FEATURE"} ELSE {})

PinSafeOK(v) == PinnedErrors(v) \subseteq AutoErrors

Init ==
    /\ hasLegacyPlug \in BOOLEAN
    /\ hasModernAuto \in BOOLEAN
    /\ hasSoleSrcRef \in BOOLEAN
    /\ hasUnknownFld \in BOOLEAN
    /\ hasDestConflict \in BOOLEAN

Next == UNCHANGED vars

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

\* Inv1 (BUG HUNT TARGET — Cross-Axis Auto-Mode Disjointness!):
\*   "auto" mode claims to validate against COMPLETE supported releases rather than
\*   a permissive union (README.md:56). Therefore, a manifest MUST pass "auto" mode
\*   with zero severity-1 errors IFF BothCandidates (schema \cap semantic) is NON-EMPTY!
AutoModeMatchesCompatCandidates ==
    AutoModeZeroErrors <=> (BothCandidates # {})

\* Inv2: Whenever a version v is approved by pinSafe on an error-free auto manifest,
\* v MUST actually be in BothCandidates!
PinSafeImpliesCompatible ==
    \A v \in Versions :
        (AutoModeZeroErrors /\ PinSafeOK(v)) => (v \in BothCandidates)

=============================================================================
