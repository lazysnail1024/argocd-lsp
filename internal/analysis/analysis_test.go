package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
	yamlv3 "gopkg.in/yaml.v3"
)

func reqT(t *testing.T, ok bool, f string, a ...any) {
	t.Helper()
	wt.DoIf(!ok, func() { t.Fatalf(f, a...) })
}
func hasCode(ds []Diagnostic, code string) bool {
	return slices.ContainsFunc(ds, func(d Diagnostic) bool { return d.Code == code })
}
func expansionFixture(generators, keys int, project string) string {
	var b strings.Builder
	b.WriteString("apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata: {name: bounded}\nspec:\n  generators:\n" + strings.Repeat("    - list: {elements: []}\n", generators))
	fmt.Fprintf(&b, "  template:\n    metadata: {name: example}\n    spec:\n      project: %s\n      destination: {server: here, namespace: default}\n      source:\n        repoURL: https://example.org/repo\n        path: .\n        helm:\n          valuesObject:\n", project)
	for i := range keys {
		fmt.Fprintf(&b, "            k%05d: value\n", i)
	}
	return b.String()
}
func TestApplicationSetExpansionAdmission(t *testing.T) {
	for _, tc := range []struct {
		name             string
		generators, keys int
		project          string
		limited          bool
	}{{"ordinary-variants", 16, 2000, "default", false}, {"generator-times-template", 512, 8000, "default", true}, {"repeated-large-scalar", 1000, 1, strings.Repeat("x", 70000), true}} {
		t.Run(tc.name, func(t *testing.T) {
			text := expansionFixture(tc.generators, tc.keys, tc.project)
			reqT(t, len(text) < 1<<20, "fixture too large")
			res := wt.Must((&Analyzer{}).Analyze(context.Background(), wt.Must(source.New("file:///appset-budget.yaml", 1, text)), "3.0.0"))
			reqT(t, res.Incomplete == tc.limited && hasCode(res.Diagnostics, "INPUT_BUDGET_EXCEEDED") == tc.limited, "incomplete=%v diags=%v", res.Incomplete, res.Diagnostics)
			if tc.limited {
				reqT(t, len(res.Documents) == 0, "over-budget ApplicationSet reached summaries")
				return
			}
			variants, _, ok := Summarize(res.Documents, "argocd").Documents[0].compactVariants()
			reqT(t, len(res.Documents) == 1 && ok && len(variants) == tc.generators, "ordinary variants changed: %d", len(variants))
		})
	}
}
func TestApplicationSetBudgetPreservesOtherDocuments(t *testing.T) {
	text := expansionFixture(512, 8000, "default") + "---\napiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: healthy}\nspec:\n  project: default\n  source: {repoURL: https://example.org/repo, path: .}\n  destination: {server: here, namespace: default}\n"
	res := wt.Must((&Analyzer{}).Analyze(context.Background(), wt.Must(source.New("file:///mixed-budget.yaml", 1, text)), "3.0.0"))
	reqT(t, res.Incomplete && len(res.Documents) == 1 && res.Documents[0].Kind == "Application", "partial input discarded independent document: %+v", res)
}
func TestApplicationSetBudgetAccumulatesPlainDocuments(t *testing.T) {
	for _, tc := range []struct{ name, text string }{{"nodes", expansionFixture(16, 2000, "default")}, {"strings", expansionFixture(50, 1, strings.Repeat("x", 700000))}} {
		t.Run(tc.name, func(t *testing.T) {
			a := new(Analyzer)
			res := wt.Must(a.Analyze(context.Background(), wt.Must(source.New("file:///aggregate-appsets.yaml", 1, tc.text+"---\n"+tc.text)), "3.0.0"))
			reqT(t, res.Incomplete && hasCode(res.Diagnostics, "INPUT_BUDGET_EXCEEDED") && len(res.Documents) == 1, "escaped aggregate admission: %+v", res)
			doc := res.Documents[0]
			reqT(t, doc.Origin == nil && doc.exact([]string{"metadata", "name"}) && a.ProjectionNodes() == doc.ProjectionNodes && a.appSetBytes == doc.appSetExpansion.bytes && len(a.appSetProjections) == 1 && (tc.name != "strings" || 2*doc.ProjectionNodes < maxProjectionNodes), "budget accounting failed")
		})
	}
}
func TestApplicationSetBudgetReuseIsAtomic(t *testing.T) {
	for _, tc := range []struct{ name, text string }{{"nodes", expansionFixture(16, 2000, "default")}, {"strings", expansionFixture(50, 1, strings.Repeat("x", 700000))}} {
		t.Run(tc.name, func(t *testing.T) {
			var docs []Document
			for rev := source.Revision(1); rev <= 2; rev++ {
				res := wt.Must((&Analyzer{}).Analyze(context.Background(), wt.Must(source.New("file:///reused-appset.yaml", rev, tc.text)), "3.0.0"))
				reqT(t, !res.Incomplete && len(res.Documents) == 1, "single doc control failed")
				docs = append(docs, res.Documents[0])
			}
			a, first := new(Analyzer), docs[0]
			reqT(t, !a.ReuseProjections(docs) && a.projectionNodes == 0 && a.appSetBytes == 0 && len(a.projections) == 0 && len(a.appSetProjections) == 0, "refused aggregate reuse changed ledger")
			reqT(t, a.ReuseProjections([]Document{first, first}) && a.ReuseProjections([]Document{first}) && a.ProjectionNodes() == first.ProjectionNodes && a.appSetBytes == first.appSetExpansion.bytes && len(a.appSetProjections) == 1, "same identity reuse failed")
			reqT(t, !a.ReuseProjections(docs[1:]) && a.ProjectionNodes() == first.ProjectionNodes && a.appSetBytes == first.appSetExpansion.bytes && len(a.appSetProjections) == 1, "refusal mutated ledger")
			a.BeginFile()
			reqT(t, a.projectionNodes == 0 && a.appSetBytes == 0 && len(a.appSetProjections) == 0 && a.ReuseProjections(docs[1:]), "BeginFile did not reset budget")
		})
	}
}
func TestApplicationSetBudgetReuseKeepsGraphAccounting(t *testing.T) {
	text := strings.Replace(strings.Replace(expansionFixture(2, 10, "default"), "metadata: {name: bounded}", "metadata: {name: &name bounded}", 1), "metadata: {name: example}", "metadata: {name: *name}", 1)
	res := wt.Must((&Analyzer{}).Analyze(context.Background(), wt.Must(source.New("file:///graph-appset.yaml", 1, text)), "3.0.0"))
	doc, a := res.Documents[0], new(Analyzer)
	reqT(t, !res.Incomplete && doc.Origin != nil && doc.ProjectionNodes > doc.appSetExpansion.nodes && a.ReuseProjections([]Document{doc, doc}) && a.ReuseProjections([]Document{doc}) && a.ProjectionNodes() == doc.ProjectionNodes && a.appSetBytes == doc.appSetExpansion.bytes, "graph accounting failed")
}
func TestRepositoryReferencesAdmitsApplicationSetExpansion(t *testing.T) {
	for _, tc := range []struct {
		name             string
		generators, keys int
		limited          bool
	}{{"ordinary", 16, 10, false}, {"over-budget", 32, 2000, true}} {
		t.Run(tc.name, func(t *testing.T) {
			text := expansionFixture(tc.generators, tc.keys, "default")
			snap, val := wt.Must(source.New("file:///repository-appset.yaml", 1, text)), M{}
			reqT(t, yamlv3.Unmarshal([]byte(text), &val) == nil, "unmarshal fixture")
			refs, err := RepositoryReferences(context.Background(), snap, val)
			if tc.limited {
				f, ok := err.(*projectionError)
				reqT(t, ok && f.Code == "INPUT_BUDGET_EXCEEDED" && refs == nil, "bypassed refusal: refs=%d err=%v", len(refs), err)
			} else {
				reqT(t, err == nil && len(refs) == tc.generators, "ordinary refs changed: %d %v", len(refs), err)
			}
			ctx, stop := context.WithCancel(context.Background())
			stop()
			_, err = RepositoryReferences(ctx, snap, val)
			reqT(t, errors.Is(err, context.Canceled), "cancelled extraction continued: %v", err)
		})
	}
}
func assertApplicationSetBudget(t *testing.T, value M, limited bool) {
	t.Helper()
	cost, err := applicationSetExpansion(context.Background(), value, maxProjectionNodes, maxApplicationSetExpansionBytes)
	if limited {
		f, ok := err.(*projectionError)
		reqT(t, ok && f.Code == "INPUT_BUDGET_EXCEEDED", "amplified input admitted: %+v %v", cost, err)
		return
	}
	reqT(t, err == nil && cost.nodes > 0 && cost.nodes <= maxProjectionNodes && cost.bytes <= maxApplicationSetExpansionBytes, "bounded control failed: %+v %v", cost, err)
}
func TestApplicationSetPatchAliasesAreAdmittedBeforeExpansion(t *testing.T) {
	for _, tc := range []struct {
		name           string
		scalar, copies int
		limited        bool
	}{{"small-alias-control", 100, 10, false}, {"small-input-large-expansion", 700000, 100, true}} {
		t.Run(tc.name, func(t *testing.T) {
			patch := "anchor: &x " + strings.Repeat("x", tc.scalar) + "\nspec:\n  payloads: [" + strings.TrimSuffix(strings.Repeat("*x, ", tc.copies), ", ") + "]\n"
			reqT(t, len(patch) < 1<<20, "alias fixture must stay < 1 MiB")
			assertApplicationSetBudget(t, M{"spec": M{"template": M{"metadata": M{"name": "bounded"}}, "templatePatch": patch, "generators": []any{M{"list": M{"elements": []any{}}}}}}, tc.limited)
		})
	}
}
func TestApplicationSetDerivedPathBudget(t *testing.T) {
	buildPaths := func(dynamic bool) M {
		leaves := M{}
		for i := range 2048 {
			leaves[fmt.Sprintf("k%04d", i)] = wt.Pick(dynamic, "{{value}}", "literal")
		}
		for range 40 {
			leaves = M{strings.Repeat("k", 1000): leaves}
		}
		return M{"spec": M{"source": M{"helm": M{"valuesObject": leaves}}}}
	}
	for _, tc := range []struct {
		name                       string
		dynamic, override, limited bool
	}{{"static-base-control", false, false, false}, {"unknown-path-copies", true, false, true}, {"override-origin-paths", false, true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			tpl, list := buildPaths(tc.dynamic), M{"elements": []any{}}
			wt.DoIf(tc.override, func() { list["template"], tpl = tpl, M{"metadata": M{"name": "bounded"}} })
			assertApplicationSetBudget(t, M{"spec": M{"template": tpl, "generators": []any{M{"list": list}}}}, tc.limited)
		})
	}
}
func TestAutoQueriesCoverEveryDeclaredField(t *testing.T) {
	type step struct {
		name  string
		array bool
	}
	type exp struct {
		kind   string
		path   []step
		fields map[string]bool
	}
	paths, seen, compiled := map[string]*exp{}, map[string]bool{}, map[string]*schema.Schema{}
	wt.Each([]string{"Application", "ApplicationSet", "AppProject"}, func(k string) {
		compiled[k] = wt.Must(assets.CompileSchema(wt.Must(assets.SchemaData("auto", argoAPIVersion, k))))
	})
	var cat struct {
		Versions []struct {
			Version string
			Schemas []struct {
				Kind string
				Hash string `json:"sha256"`
			}
		}
	}
	reqT(t, json.Unmarshal(wt.Must(os.ReadFile("../assets/catalog.json")), &cat) == nil, "unmarshal catalog")
	for _, rel := range cat.Versions {
		for _, e := range rel.Schemas {
			if seen[e.Hash] {
				continue
			}
			seen[e.Hash] = true
			var walk func(M, []step)
			walk = func(node M, p []step) {
				if props := object(node["properties"]); len(props) > 0 {
					key := e.Kind + fmt.Sprint(p)
					wt.DoIf(paths[key] == nil, func() { paths[key] = &exp{e.Kind, slices.Clone(p), map[string]bool{}} })
					for name, child := range props {
						paths[key].fields[name] = true
						walk(object(child), append(slices.Clone(p), step{name: name}))
					}
				}
				if c, ok := node["items"].(M); ok {
					walk(c, append(slices.Clone(p), step{"0", true}))
				}
				if c, ok := node["additionalProperties"].(M); ok {
					walk(c, append(slices.Clone(p), step{name: "arbitrary-entry"}))
				}
				wt.Each([]string{"anyOf", "allOf", "oneOf"}, func(kw string) { wt.Each(objectSlice(node[kw]), func(c any) { walk(object(c), p) }) })
			}
			walk(wt.Must(assets.SchemaData(rel.Version, argoAPIVersion, e.Kind)), nil)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(paths)) {
		ex := paths[k]
		parts, val := wt.Map(ex.path, func(s step) string { return s.name }), any(M{})
		for i := len(ex.path) - 1; i >= 0; i-- {
			val = wt.Pick[any](ex.path[i].array, []any{val}, M{ex.path[i].name: val})
		}
		doc := wt.Must(automaticQueryDocument(context.Background(), Document{Target: "auto", Value: object(val), CompiledSchema: compiled[ex.kind]}, parts))
		q := wt.Must(schemaquery.Lookup(context.Background(), doc.CompiledSchema, parts, doc.Value, schemaquery.Limits{}))
		obs := map[string]bool{}
		for _, f := range q.Nodes {
			for n := range f.Properties {
				obs[n] = true
			}
		}
		for n := range ex.fields {
			reqT(t, obs[n], "auto query hides %s /%s/%s", ex.kind, strings.Join(parts, "/"), n)
		}
	}
}
func TestCompiledFieldQueriesKeepPreservedUnknownRegions(t *testing.T) {
	data, ctx := M{}, context.Background()
	reqT(t, json.Unmarshal([]byte(`{"type":"object","properties":{"payload":{"$ref":"#/$defs/preserve~1node"},"known":{"type":"string"}},"$defs":{"preserve/node":{"type":"object","x-kubernetes-preserve-unknown-fields":true,"properties":{"enabled":{"type":"boolean"}}}}}`), &data) == nil, "unmarshal")
	compiled, snap := wt.Must(assets.CompileSchema(data)), wt.Must(source.New("file:///preserved.yaml", 1, "payload:\n  enabled: true\n  vendor:\n    future: anything\noutside: typo\n"))
	parsed := wt.Must(yamlview.Parse(ctx, snap)).Documents()[0]
	proj := wt.Must(projectValues(ctx, snap, parsed))
	doc := Document{Snapshot: snap, Root: parsed.Root(), Value: object(proj.Value), Origin: proj.Origin, SchemaData: data, CompiledSchema: compiled}
	fields := wt.Must(UnknownFields(ctx, doc))
	reqT(t, len(fields) == 1 && reflect.DeepEqual(fields[0].Path, []string{"outside"}), "preserved subtree became unknown: %#v", fields)
	doc.Value["payload"].(M)["enabled"] = "invalid"
	reqT(t, compiled.Validate(doc.Value) != nil, "known-field constraints inside preserved region lost")
}
func summaryDocuments(t *testing.T, text string) []Document {
	t.Helper()
	snap := wt.Must(source.New("file:///workspace/resources.yaml", 7, text))
	view := wt.Must(yamlview.Parse(context.Background(), snap))
	reqT(t, len(view.Issues()) == 0, "fixture parse issues")
	return wt.Map(view.Documents(), func(p yamlview.Document) Document {
		reqT(t, p.Complete(), "incomplete fixture")
		proj := wt.Must(projectValues(context.Background(), snap, p))
		val := object(proj.Value)
		return Document{Snapshot: snap, Root: p.Root(), Origin: proj.Origin, ProjectionNodes: proj.Nodes, Value: val, Kind: literal(val["kind"]), Target: "3.5.0"}
	})
}
func assertSummaryDomain(t *testing.T, docs []Document, opts DomainOptions) Summary {
	t.Helper()
	sum := Summarize(docs, opts.ControlPlaneNamespace)
	enc := func(ds []Diagnostic) []string {
		out := wt.Map(ds, func(d Diagnostic) string { b, _ := json.Marshal(d); return string(b) })
		slices.Sort(out)
		return out
	}
	reqT(t, reflect.DeepEqual(enc(Domain(sum.Documents, opts)), enc(Domain(docs, opts))), "detached Domain differs")
	return sum
}
func TestSummaryPreservesPolicyKnownnessAndSourceChecks(t *testing.T) {
	const res = "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata: {name: platform, namespace: argocd}\nspec:\n  sourceRepos: [https://allowed.example/repo.git, '!https://blocked.example/*']\n  destinations: [{name: named-cluster, server: https://cluster, namespace: '*'}]\n---\napiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: sample, namespace: applications}\nspec:\n  project: platform\n  destination: {name: named, server: https://other, namespace: production}\n  source: {repoURL: https://ignored.example/repo, path: ignored}\n  sources:\n    - repoURL: https://actual.example/repo\n      targetRevision: main\n      path: missing\n      ref: values\n      directory: {}\n      helm:\n        valuesObject: {large: irrelevant}\n        valueFiles: ['$unknown/values.yaml']\n        fileParameters: [{name: config, path: '$absent/config.yaml'}]\n    - repoURL: https://actual.example/repo\n      ref: values\n      chart: chart\n"
	opts := DomainOptions{ControlPlaneNamespace: "argocd", ReferencePolicy: "closed", Complete: true, LocalPaths: map[string]map[string]bool{"https://actual.example/repo\x00main": {"missing": false}}}
	docs := summaryDocuments(t, res)
	sum, codes := assertSummaryDomain(t, docs, opts), map[string]int{}
	wt.Each(Domain(sum.Documents, opts), func(d Diagnostic) { codes[d.Code]++ })
	wt.Each([]string{"CD_SOURCE_IGNORED", "CD_SOURCE_REF_DUPLICATE", "CD_SOURCE_OPTIONS_CONFLICT", "CD_VALUES_REF_MISSING", "CD_VALUES_REF_INVALID", "CD_DESTINATION_CONFLICT", "CD_LOCAL_PATH_MISSING"}, func(c string) { reqT(t, codes[c] > 0, "missing %s: %v", c, codes) })
	reqT(t, codes["CD_PROJECT_POLICY_CONTRADICTION"] == 0, "complex policies must remain unknown")
	strict := strings.ReplaceAll(strings.ReplaceAll(res, "[https://allowed.example/repo.git, '!https://blocked.example/*']", "[https://allowed.example/repo.git]"), "[{name: named-cluster, server: https://cluster, namespace: '*'}]", "[{server: https://cluster, namespace: development}]")
	strictSum, contradictions := assertSummaryDomain(t, summaryDocuments(t, strict), opts), 0
	wt.Each(Domain(strictSum.Documents, opts), func(d Diagnostic) { contradictions += wt.B2i(d.Code == "CD_PROJECT_POLICY_CONTRADICTION") })
	reqT(t, contradictions == 2 && strictSum.Facts.SemanticDigest != sum.Facts.SemanticDigest, "expected 2 contradictions and changed digest, got %d", contradictions)
	for _, ns := range []string{"", "other"} {
		for _, comp := range []bool{false, true} {
			assertSummaryDomain(t, docs, DomainOptions{ControlPlaneNamespace: ns, ReferencePolicy: "closed", Complete: comp})
		}
	}
}
func TestSummaryKeepsDerivedDuplicateAndReferenceOnlyFacts(t *testing.T) {
	docs := summaryDocuments(t, "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata: {name: shared, namespace: argocd}\nspec: {sourceRepos: ['*'], destinations: []}\n---\napiVersion: argoproj.io/v1alpha1\nkind: AppProject\nprojectMetadata: &meta {name: shared, namespace: argocd}\nmetadata: *meta\nspec: {sourceRepos: ['*'], destinations: []}\n---\napiVersion: argoproj.io/v1alpha1\nkind: Application\nprojectName: &project shared\nspec: {project: *project}\n")
	sum := assertSummaryDomain(t, docs, DomainOptions{ControlPlaneNamespace: "argocd", Complete: true})
	reqT(t, !docs[1].exact([]string{"metadata", "name"}) && !sum.Documents[1].exact([]string{"metadata", "name"}) && len(sum.Facts.References) == 0 && reflect.DeepEqual(sum.Facts.Dependencies, []index.Key{ProjectKey("argocd", "shared")}), "derived/alias facts failed")
	store := wt.Must(index.New(index.Limits{Files: 10, Symbols: 20, References: 20, Bytes: 10000}))
	wt.Must(store.Commit(wt.Must(store.Begin(docs[0].Snapshot.URI(), "scope", 7)), sum.Facts))
	wt.Each([]string{"argocd", ""}, func(ns string) {
		defs, _ := store.Definitions("scope", ProjectKey(ns, "shared"))
		reqT(t, len(defs) == 2, "namespace %q lost duplicate", ns)
	})
	reqT(t, ProjectKey("a", "bc") != ProjectKey("ab", "c") && ProjectKey("a\x00b", "c") != ProjectKey("a", "b\x00c"), "project key collision")
}
func TestSummaryPreservesEffectiveApplicationSetVariants(t *testing.T) {
	docs := summaryDocuments(t, "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata: {name: generated, namespace: argocd}\nspec:\n  goTemplate: true\n  generators:\n    - list: {elements: [{name: a}]}\n    - list:\n        elements: [{name: b}]\n        template:\n          spec:\n            project: override\n            source: {repoURL: https://override.example/repo, path: '{{.path}}'}\n  template:\n    metadata: {name: '{{.name}}'}\n    spec:\n      project: base\n      source: {repoURL: https://base.example/repo, path: original, targetRevision: '{{.revision}}'}\n  templatePatch: |\n    spec:\n      project: ignored-protected-project\n      source: {path: services, targetRevision: main}\n")
	sum := assertSummaryDomain(t, docs, DomainOptions{ControlPlaneNamespace: "argocd", ReferencePolicy: "closed", Complete: true})
	variants, tplDiags, ok := sum.Documents[0].compactVariants()
	reqT(t, ok && len(variants) == 2 && len(tplDiags) > 0, "variants/diagnostics lost")
	keys := map[index.Key]bool{}
	wt.Each(sum.Facts.References, func(u index.Reference) { keys[u.Target] = true })
	wt.AddSet(keys, sum.Facts.Dependencies...)
	reqT(t, len(keys) == 2 && keys[ProjectKey("argocd", "base")] && keys[ProjectKey("argocd", "override")] && reflect.DeepEqual(sum.Repositories, []RepositoryReference{{"https://base.example/repo", "main", "services"}, {"https://override.example/repo", "main", "services"}}), "deps/repos mismatch")
	for range 30 {
		reqT(t, sum.Facts.SemanticDigest == Summarize(docs, "argocd").Facts.SemanticDigest, "nondeterministic digest")
	}
	wt.Each(variants, func(v Document) {
		reqT(t, v.Snapshot.Text() == "" && v.Origin == nil && v.Root.Kind() == yamlview.Empty && len(v.OverrideOrigins) == 0, "variant retained graph")
	})
	dyn := summaryDocuments(t, "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata: {name: dynamic}\nspec:\n  goTemplate: true\n  template:\n    metadata: {name: '{{.name}}'}\n    spec:\n      project: '{{.project}}'\n      sources:\n        - repoURL: https://example/repo\n          ref: '{{.ref}}'\n          helm: {valueFiles: ['$unknown/values.yaml']}\n")
	dynSum := assertSummaryDomain(t, dyn, DomainOptions{ControlPlaneNamespace: "argocd", Complete: true})
	reqT(t, len(dynSum.Facts.References)+len(dynSum.Facts.Dependencies) == 0, "dynamic project created static dep")
	wt.Each(Domain(dynSum.Documents, DomainOptions{ControlPlaneNamespace: "argocd", Complete: true}), func(d Diagnostic) {
		reqT(t, !strings.Contains(d.Message, "CD_VALUES_REF_MISSING") && !strings.Contains(d.Message, "CD_PROJECT_UNRESOLVED"), "dynamic value became missing target: %+v", d)
	})
}
func TestSummarySeparatesMeaningFromPosition(t *testing.T) {
	const text = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: sample}\nspec:\n  project: platform\n  source: {repoURL: https://example/repo, path: services}\n"
	before, after := Summarize(summaryDocuments(t, text), "argocd"), Summarize(summaryDocuments(t, "# \U0001f680 comment-only edit\n"+text), "argocd")
	reqT(t, before.Facts.SemanticDigest == after.Facts.SemanticDigest &&
		after.Documents[0].rangeAt([]string{"spec", "project"}).Start.Line == before.Documents[0].rangeAt([]string{"spec", "project"}).Start.Line+1 &&
		before.Facts.References[0].Span != after.Facts.References[0].Span &&
		Summarize(summaryDocuments(t, strings.ReplaceAll(text, "project: platform", "project: other")), "argocd").Facts.SemanticDigest != before.Facts.SemanticDigest &&
		before.Facts.SemanticDigest == Summarize(before.Documents, "argocd").Facts.SemanticDigest, "meaning/position separation failed")
}
func TestSummaryDoesNotRetainIgnoredPayloadOrBorrowedStrings(t *testing.T) {
	text := "sample-name https://example/repository services main " + strings.Repeat("x", 1<<20)
	snap, parts := wt.Must(source.New("file:///large.yaml", 1, text)), strings.SplitN(text, " ", 5)
	doc := Document{Snapshot: snap, Kind: "Application", Target: "3.5.0", SchemaData: M{"retain": text}, Value: M{
		"metadata": M{"name": parts[0], "annotations": M{"payload": text}},
		"spec":     M{"project": parts[0], "source": M{"repoURL": parts[1], "path": parts[2], "targetRevision": parts[3], "helm": M{"valuesObject": M{"payload": text}}}},
	}}
	sum := Summarize([]Document{doc}, "argocd")
	det := sum.Documents[0]
	reqT(t, sum.Bytes <= 32*1024 && det.Snapshot.Text() == "" && det.Root.Kind() == yamlview.Empty && det.Origin == nil && det.SchemaData == nil && det.CompiledSchema == nil && len(det.OverrideOrigins) == 0, "retained full state: bytes=%d", sum.Bytes)
	start, end := uintptr(unsafe.Pointer(unsafe.StringData(text))), uintptr(unsafe.Pointer(unsafe.StringData(text)))+uintptr(len(text))
	var chkStr func(any)
	chkStr = func(v any) {
		switch x := v.(type) {
		case string:
			p := uintptr(unsafe.Pointer(unsafe.StringData(x)))
			reqT(t, len(x) == 0 || p < start || p >= end, "string %q borrows large input", x)
		case M:
			for k, c := range x {
				chkStr(k)
				chkStr(c)
			}
		case []any:
			wt.Each(x, chkStr)
		}
	}
	chkStr(det.Value)
	wt.Each(sum.Repositories, func(r RepositoryReference) { chkStr(r.RepoURL); chkStr(r.Path); chkStr(r.TargetRevision) })
	object(doc.Value["metadata"])["name"], object(object(doc.Value["spec"])["source"])["repoURL"] = "mutated", "mutated"
	reqT(t, literal(object(det.Value["metadata"])["name"]) == "sample-name" && sum.Repositories[0].RepoURL == "https://example/repository", "borrowed mutable containers")
}
