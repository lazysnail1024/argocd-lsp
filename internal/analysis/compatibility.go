package analysis

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemavalidate"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
)

func (a *CompatibilityAnalyzer) SetSchemaCache(cache *SchemaCache) { a.cache = cache }

func (a *CompatibilityAnalyzer) getCache() *SchemaCache {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cache == nil {
		a.cache = NewSchemaCache(DefaultSchemaCacheEntries)
	}
	return a.cache
}

func (a *CompatibilityAnalyzer) Analyze(ctx context.Context, s source.Snapshot) (Result, error) {
	return (&Analyzer{cache: a.getCache()}).Analyze(ctx, s, "auto")
}

func (a *CompatibilityAnalyzer) prepared(ctx context.Context, ver, k string, docs []Document) (preparedSchema, error) {
	if err := ctx.Err(); err != nil {
		return preparedSchema{}, err
	}
	cache := a.getCache()
	for _, doc := range docs {
		if doc.compact == nil && doc.Target == ver && doc.Kind == k && doc.CompiledSchema != nil {
			wt.Add(ctx, "schemaReuseHits", 1)
			m := doc.meta
			if m == nil {
				m = &lazySchemaMeta{}
			}
			p := preparedSchema{doc.SchemaData, doc.CompiledSchema, m}
			cache.mu.Lock()
			cache.insertLocked(cmp.Or(assets.SchemaHash(ver, argoAPIVersion, k), ver+"\x00"+argoAPIVersion+"\x00"+k), p)
			cache.mu.Unlock()
			return p, nil
		}
	}
	return cache.get(ctx, ver, argoAPIVersion, k)
}

func (a *CompatibilityAnalyzer) Explain(ctx context.Context, input Result, target, root, scope string, identity any, skipped bool, trace io.Writer) (*CompatibilityReport, bool, string, error) {
	meta, err := assets.CompatibilityIndex()
	if err != nil {
		return nil, false, "", err
	}
	complete := !input.Incomplete
	resources := []CompatibilityResource{}
	unknowns := []CompatibilityUnknown{}
	msgParts := []string{"Argo CD: " + CompatibilityLabel}
	if input.Incomplete {
		unknowns = append(unknowns, CompatibilityUnknown{
			Code:    "INPUT_INCOMPLETE",
			Message: "Damaged or bounded input prevented explanation of every resource; any returned resources are independent partial results",
		})
	}
	if skipped {
		unknowns = append(unknowns, CompatibilityUnknown{
			Code:    "UNRENDERED_HELM_TEMPLATE",
			Message: "Render this Helm template explicitly before explaining the generated resources",
		})
	}
	for _, doc := range input.Documents {
		if err := ctx.Err(); err != nil {
			return nil, false, "", err
		}
		if len(resources) == 32 {
			complete = false
			unknowns = append(unknowns, CompatibilityUnknown{
				Code:    "RESOURCE_LIMIT",
				Message: "Explanation is limited to 32 resources per request; select a smaller YAML input to explain the remaining resources",
			})
			break
		}
		res, lines, ce := a.compatResource(ctx, doc, input.Documents, target, meta, trace)
		if ce != nil {
			return nil, false, "", ce
		}
		if len(resources) < 5 {
			msgParts = append(msgParts, lines...)
		} else if len(resources) == 5 {
			msgParts = append(msgParts, "Additional resources are available in the structured explanation.")
		}
		resources = append(resources, res)
	}
	if len(input.Documents) == 0 && !input.Incomplete {
		unknowns = append(unknowns, CompatibilityUnknown{
			Code:    "NO_ARGOCD_RESOURCE",
			Message: "No complete Application, ApplicationSet or AppProject resource was found in this input",
		})
	}
	if !complete {
		msgParts = append(msgParts, "Input explanation is incomplete; inspect the reported unknowns.")
	}
	msgParts = append(msgParts, fmt.Sprintf("Controller/admission behavior, cross-resource policy and dynamic effects remain unproved. Source evidence covers %d historical releases plus sampled boundaries, not all catalog semantics. Pin an intended target for its ordinary validation results.", meta.EvidenceCoverage.HistoricalReleaseCount))
	report := &CompatibilityReport{
		SchemaVersion:  1,
		Label:          CompatibilityLabel,
		Root:           root,
		Scope:          scope,
		ScopeSemantics: "independent-resources",
		InputIdentity:  identity,
		Catalog: CompatibilityCatalog{
			SHA256:                   meta.CatalogHash,
			ReleaseCount:             len(meta.Versions),
			CompatibilitySHA256:      assets.CompatibilityHash(),
			RuleEvidenceSHA256:       meta.RuleEvidenceHash,
			HistoricalEvidenceSHA256: meta.HistoricalEvidenceHash,
			EvidenceCoverage:         meta.EvidenceCoverage,
		},
		Complete:  complete,
		Resources: resources,
		Unknowns:  unknowns,
		NotEvaluated: []string{
			"controller-admission-and-runtime",
			"cross-resource-project-policy",
			"local-repository-path-existence",
			"source-hydration",
			"helm-value-file-expansion",
			"template-function-availability",
			"generator-expansion",
			"dynamic-templatePatch-effects",
			"unmodeled-release-specific-rules",
			"CEL",
		},
	}
	return report, complete, strings.Join(msgParts, "\n"), nil
}

func (a *CompatibilityAnalyzer) compatResource(ctx context.Context, doc Document, docs []Document, target string, meta *assets.CompatibilityMetadata, trace io.Writer) (CompatibilityResource, []string, error) {
	if doc.compact != nil {
		return CompatibilityResource{}, nil, fmt.Errorf("compatibility explanation requires an acquired full document")
	}
	idx, ok := meta.Kinds[doc.Kind]
	if !ok {
		return CompatibilityResource{}, nil, fmt.Errorf("compatibility kind is absent from metadata")
	}
	auto, err := a.prepared(ctx, "auto", doc.Kind, docs)
	if err != nil {
		return CompatibilityResource{}, nil, err
	}
	branches, _ := auto.data["anyOf"].([]any)
	if len(branches) != len(idx.Branches) || len(auto.compiled.AnyOf) != len(idx.Branches) {
		return CompatibilityResource{}, nil, fmt.Errorf("whole-schema branch count differs from compatibility metadata")
	}
	relNames := func(ids []int) []string {
		out := make([]string, len(ids))
		for i, id := range ids {
			out[i] = meta.Versions[id]
		}
		return out
	}
	schemaSet := make([]bool, len(meta.Versions))
	semanticSet := make([]bool, len(meta.Versions))
	schemaEx := []CompatibilityExclusion{}
	semEx := []CompatibilityExclusion{}
	unknowns := []CompatibilityUnknown{}
	unknownSeen := map[Diagnostic]bool{}
	valMemo := schemavalidate.NewMemo()
	for i, br := range idx.Branches {
		if err := ctx.Err(); err != nil {
			return CompatibilityResource{}, nil, err
		}
		if object(branches[i])["$ref"] != br.Ref {
			return CompatibilityResource{}, nil, fmt.Errorf("whole-schema branch identity differs from compatibility metadata")
		}
		if e := validateSchemaMemo(ctx, auto.compiled.AnyOf[i], doc.Value, valMemo); e == nil {
			for _, id := range br.Versions {
				schemaSet[id] = true
			}
		} else if val, ok := e.(*schema.ValidationError); ok {
			ds, trunc := []Diagnostic{}, false
			walkValidationLeaves(val, func(p *schema.ValidationError) {
				if len(ds) == 8 {
					trunc = true
					return
				}
				msg := p.Error()
				if len(msg) > 1024 {
					msg, trunc = msg[:1024]+"\u2026", true
				}
				ds = append(ds, diagnostic(doc, p.InstanceLocation, "SCHEMA_CONSTRAINT", 1, msg))
			})
			schemaEx = append(schemaEx, CompatibilityExclusion{
				Versions:             relNames(br.Versions),
				Diagnostics:          ds,
				DiagnosticsTruncated: trunc,
			})
		} else {
			return CompatibilityResource{}, nil, e
		}
	}
	covered, covMode := []string{"whole-resource-normalized-schema"}, "schema-only"
	if doc.Kind != "AppProject" {
		covMode = "current-document-local-static-rules"
		covered = append(covered, "current-document-local-static-rules", "single-source-refs")
	} else {
		unknowns = append(unknowns, CompatibilityUnknown{
			Code:    "NO_DOCUMENT_LOCAL_RULES",
			Message: "AppProject policy requires referencing resources; this explanation applies its whole schema without claiming controller or cross-resource policy validation",
		})
	}
	if doc.Kind == "ApplicationSet" {
		covered = append(covered, "static-template-patch-required-fields")
	}
	_, hasPatch := specObj(doc)["templatePatch"].(string)
	for _, prof := range idx.Profiles {
		if err := ctx.Err(); err != nil {
			return CompatibilityResource{}, nil, err
		}
		cand := doc
		cand.Target = prof.Representative
		if doc.Kind == "ApplicationSet" && hasPatch {
			p, err := a.prepared(ctx, prof.Representative, doc.Kind, docs)
			if err != nil {
				return CompatibilityResource{}, nil, err
			}
			cand.SchemaData, cand.CompiledSchema, cand.meta = p.data, p.compiled, p.meta
		}
		errs := []Diagnostic{}
		for _, d := range Domain([]Document{cand}, DomainOptions{Context: ctx}) {
			if d.Severity == 1 {
				errs = append(errs, d)
			}
			if d.Code == "CD_APPSET_DYNAMIC_FIELD" && !unknownSeen[d] {
				unknownSeen[d] = true
				if len(unknowns) < 32 {
					r := d.Range
					unknowns = append(unknowns, CompatibilityUnknown{
						Code:    d.Code,
						Message: d.Message,
						Range:   &r,
					})
				}
			}
		}
		if len(errs) == 0 {
			for _, id := range prof.Versions {
				semanticSet[id] = true
			}
		} else {
			semEx = append(semEx, CompatibilityExclusion{
				Versions:             relNames(prof.Versions),
				Diagnostics:          errs[:min(len(errs), 16)],
				DiagnosticsTruncated: len(errs) > 16,
			})
		}
	}
	if len(unknownSeen) > 32 {
		unknowns = append(unknowns, CompatibilityUnknown{
			Code:    "UNKNOWN_DETAILS_TRUNCATED",
			Message: "Only the first 32 dynamic locations are listed; additional dynamic values remain unproved",
		})
	}
	sc, semc, both := []string{}, []string{}, []string{}
	for i, v := range meta.Versions {
		if schemaSet[i] {
			sc = append(sc, v)
		}
		if semanticSet[i] {
			semc = append(semc, v)
		}
		if schemaSet[i] && semanticSet[i] {
			both = append(both, v)
		}
	}
	selTarget, name := CompatibilitySelectedTarget{Version: target}, metaStr(doc, "name")
	sumVer := func(v []string) string {
		if len(v) <= 6 {
			return cmp.Or(strings.Join(v, ", "), "none")
		}
		return fmt.Sprintf("%s, \u2026, %s (%d collected releases)", strings.Join(v[:3], ", "), v[len(v)-1], len(v))
	}
	lines := []string{fmt.Sprintf("%s %s: %d schema candidates; %d after modeled local rules. Candidates: %s. Unknown areas: %d.", doc.Kind, name, len(sc), len(both), sumVer(both), len(unknowns))}
	if target != "auto" {
		sOK, mOK := slices.Contains(sc, target), slices.Contains(both, target)
		selTarget.SchemaCandidate, selTarget.ModeledCandidate = &sOK, &mOK
		lines = append(lines, fmt.Sprintf("Selected target %s is a modeled candidate: %t.", target, mOK))
	}
	if len(semEx) > 0 && len(semEx[0].Diagnostics) > 0 {
		d := semEx[0].Diagnostics[0]
		lines = append(lines, "Excluded at "+sumVer(semEx[0].Versions)+": "+d.Code+": "+d.Message)
	} else if len(both) == 0 && len(schemaEx) > 0 && len(schemaEx[0].Diagnostics) > 0 {
		lines = append(lines, schemaEx[0].Diagnostics[0].Message)
	}
	if trace != nil {
		fmt.Fprintf(trace, "argocd-compatibility kind=%s schemaBranches=%d semanticProfiles=%d\n", doc.Kind, len(idx.Branches), len(idx.Profiles))
	}
	return CompatibilityResource{
		Kind:                doc.Kind,
		Name:                name,
		Range:               nodeRange(doc, doc.Root),
		SchemaCandidates:    sc,
		SemanticCandidates:  semc,
		Candidates:          both,
		SchemaExclusions:    schemaEx,
		SemanticExclusions:  semEx,
		CoveredRuleIDs:      covered,
		ModeledRuleCoverage: covMode,
		Unknowns:            unknowns,
		SelectedTarget:      selTarget,
	}, lines, ctx.Err()
}
