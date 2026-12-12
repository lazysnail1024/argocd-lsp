package analysis

import (
	"context"
	"testing"

	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

// TestFormalSummaryHomomorphismRegression enforces the invariants proved by
// formal/tla/SummaryHomomorphism.tla against the live Go implementation:
//   - F-01: detachDocument() preserves non-map Application spec and exactScalar
//           editability so compact and full PrepareProjectRename / RenameProject
//           agree on INPUT_UNAVAILABLE and SOURCE_NOT_EDITABLE refusals.
//   - F-02: projectRenameSites() checks UnknownPaths["", "spec", "spec/project"]
//           in parity with ReferencesExplained(), refusing dynamic templatePatch
//           ApplicationSets with DYNAMIC_REFERENCE.
//   - M-01: Document.origin prefix matching over OverrideOrigins is deterministic.
func TestFormalSummaryHomomorphismRegression(t *testing.T) {
	ctx := context.Background()
	a := &Analyzer{}

	projYAML := "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: myproj\n  namespace: argocd\nspec:\n  sourceRepos:\n    - '*'\n"
	projSnap, err := source.New("file:///ws/proj.yaml", 1, projYAML)
	if err != nil {
		t.Fatal(err)
	}
	projRes, err := a.Analyze(ctx, projSnap, "3.5.0")
	if err != nil || len(projRes.Documents) != 1 {
		t.Fatalf("analyze proj: err=%v docs=%d", err, len(projRes.Documents))
	}

	opts := DomainOptions{
		Complete:              true,
		ControlPlaneNamespace: "argocd",
		ReferencePolicy:       "closed",
	}
	pos := Position{Line: 3, Character: 9}

	// F-01a: Application with non-map spec ("invalid") in a sibling file.
	badAppYAML := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: bad-app\n  namespace: argocd\nspec: invalid\n"
	badSnap, err := source.New("file:///ws/bad.yaml", 1, badAppYAML)
	if err != nil {
		t.Fatal(err)
	}
	badRes, err := a.Analyze(ctx, badSnap, "3.5.0")
	if err != nil || len(badRes.Documents) != 1 {
		t.Fatalf("analyze bad app: err=%v docs=%d", err, len(badRes.Documents))
	}
	_, fullErr := PrepareProjectRename(ctx, append(projRes.Documents, badRes.Documents...), opts, "file:///ws/proj.yaml", pos)
	badSummary := Summarize(badRes.Documents, "argocd")
	_, compactErr := PrepareProjectRename(ctx, append(projRes.Documents, badSummary.Documents...), opts, "file:///ws/proj.yaml", pos)

	if fullErr == nil || ExplainRefusal(fullErr).ReasonCode != "INPUT_UNAVAILABLE" {
		t.Fatalf("expected full PrepareProjectRename to refuse INPUT_UNAVAILABLE, got %v", fullErr)
	}
	if compactErr == nil || ExplainRefusal(compactErr).ReasonCode != "INPUT_UNAVAILABLE" {
		t.Fatalf("F-01 regression: compact PrepareProjectRename must refuse INPUT_UNAVAILABLE, got %v", compactErr)
	}

	// F-01b: Multiline block scalar at spec.project must refuse SOURCE_NOT_EDITABLE
	// identically in full and compact forms.
	mlAppYAML := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: ml-app\n  namespace: argocd\nspec:\n  project: |-\n    myproj\n  source:\n    repoURL: https://example.com/repo.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n"
	mlSnap, err := source.New("file:///ws/ml.yaml", 1, mlAppYAML)
	if err != nil {
		t.Fatal(err)
	}
	mlRes, err := a.Analyze(ctx, mlSnap, "3.5.0")
	if err != nil || len(mlRes.Documents) != 1 {
		t.Fatalf("analyze multiline app: err=%v docs=%d", err, len(mlRes.Documents))
	}
	mlSummary := Summarize(mlRes.Documents, "argocd")
	_, fullMLErr := PrepareProjectRename(ctx, append(projRes.Documents, mlRes.Documents...), opts, "file:///ws/proj.yaml", pos)
	_, compactMLErr := PrepareProjectRename(ctx, append(projRes.Documents, mlSummary.Documents...), opts, "file:///ws/proj.yaml", pos)
	if fullMLErr == nil || ExplainRefusal(fullMLErr).ReasonCode != "SOURCE_NOT_EDITABLE" {
		t.Fatalf("expected full multiline PrepareProjectRename to refuse SOURCE_NOT_EDITABLE, got %v", fullMLErr)
	}
	if compactMLErr == nil || ExplainRefusal(compactMLErr).ReasonCode != "SOURCE_NOT_EDITABLE" {
		t.Fatalf("F-01b regression: compact multiline PrepareProjectRename must refuse SOURCE_NOT_EDITABLE, got %v", compactMLErr)
	}

	// F-02: ApplicationSet with dynamic templatePatch setting UnknownPaths["spec"] = true.
	appSetYAML := "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata:\n  name: dyn-set\n  namespace: argocd\nspec:\n  goTemplate: true\n  generators:\n    - list:\n        elements:\n          - env: prod\n  template:\n    metadata:\n      name: app-{{.env}}\n    spec:\n      project: myproj\n      source:\n        repoURL: https://example.com/repo.git\n        path: apps\n      destination:\n        server: https://kubernetes.default.svc\n        namespace: default\n  templatePatch: |\n    spec:\n      project: \"{{.env}}\"\n"
	asSnap, err := source.New("file:///ws/appset.yaml", 1, appSetYAML)
	if err != nil {
		t.Fatal(err)
	}
	asRes, err := a.Analyze(ctx, asSnap, "3.5.0")
	if err != nil || len(asRes.Documents) != 1 {
		t.Fatalf("analyze appset: err=%v docs=%d", err, len(asRes.Documents))
	}
	docsWithAppSet := append(projRes.Documents, asRes.Documents...)
	_, refsRefusal := ReferencesExplained(docsWithAppSet, opts, "file:///ws/proj.yaml", pos, true)
	if refsRefusal == nil || refsRefusal.ReasonCode != "DYNAMIC_REFERENCE" {
		t.Fatalf("expected ReferencesExplained to refuse DYNAMIC_REFERENCE, got %v", refsRefusal)
	}
	if _, renameErr := PrepareProjectRename(ctx, docsWithAppSet, opts, "file:///ws/proj.yaml", pos); renameErr == nil || ExplainRefusal(renameErr).ReasonCode != "DYNAMIC_REFERENCE" {
		t.Fatalf("F-02 regression: PrepareProjectRename must refuse DYNAMIC_REFERENCE, got %v", renameErr)
	}
	asSummary := Summarize(asRes.Documents, "argocd")
	if _, compactRenameErr := PrepareProjectRename(ctx, append(projRes.Documents, asSummary.Documents...), opts, "file:///ws/proj.yaml", pos); compactRenameErr == nil || ExplainRefusal(compactRenameErr).ReasonCode != "DYNAMIC_REFERENCE" {
		t.Fatalf("F-02 regression (compact): PrepareProjectRename must refuse DYNAMIC_REFERENCE, got %v", compactRenameErr)
	}

	// M-01: Document.origin prefix matching over OverrideOrigins must be deterministic.
	v, err := parseView(ctx, projSnap, "source")
	if err != nil {
		t.Fatal(err)
	}
	rootNode := v.Documents()[0].Root()
	nameNode := locate(rootNode, pathMetadataName)
	nsNode := locate(rootNode, pathMetadataNamespace)
	doc := Document{
		Snapshot: projSnap,
		Root:     rootNode,
		OverrideOrigins: map[string]yamlview.Node{
			"spec/a": nameNode,
			"spec/b": nsNode,
			"spec/c": rootNode,
		},
	}
	wantSpan := doc.origin([]string{"spec"}).Node.Span()
	for i := 0; i < 64; i++ {
		if got := doc.origin([]string{"spec"}).Node.Span(); got != wantSpan {
			t.Fatalf("M-01 regression: non-deterministic OverrideOrigins span at iter %d: got %v want %v", i, got, wantSpan)
		}
	}
}

// TestFormalMultiVersionAutoDisjointRegression enforces the invariant proved by
// formal/tla/MultiVersionSchema.tla: auto mode must emit a severity-1 diagnostic
// whenever schema candidates and semantic candidates have an empty intersection.
func TestFormalMultiVersionAutoDisjointRegression(t *testing.T) {
	ctx := context.Background()
	manifest := "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata:\n  name: disjoint-demo\n  namespace: argocd\nspec:\n  generators:\n    - list:\n        elements:\n          - env: prod\n  template:\n    metadata:\n      name: demo\n    spec:\n      project: default\n      destination:\n        server: https://kubernetes.default.svc\n        namespace: default\n      sources:\n        - repoURL: https://example.com/repo.git\n          path: chart\n          ref: values\n          helm:\n            valueFiles:\n              - $values/values.yaml\nstatus:\n  applicationStatus:\n    - application: demo\n      message: synced\n      status: Synced\n      step: \"1\"\n"
	snap, err := source.New("file:///ws/disjoint.yaml", 1, manifest)
	if err != nil {
		t.Fatal(err)
	}
	ca := &CompatibilityAnalyzer{}
	checked, err := ca.Analyze(ctx, snap)
	if err != nil {
		t.Fatalf("auto analyze failed: %v", err)
	}
	domDiags := Domain(checked.Documents, DomainOptions{Context: ctx})
	sev1 := 0
	hasVersionCombo := false
	for _, d := range append(checked.Diagnostics, domDiags...) {
		if d.Severity == 1 {
			sev1++
			if d.Code == "SCHEMA_VERSION_COMBINATION" {
				hasVersionCombo = true
			}
		}
	}
	rep, _, _, err := ca.Explain(ctx, checked, "auto", "/ws", "root", nil, false, nil)
	if err != nil || len(rep.Resources) != 1 {
		t.Fatalf("compat explain failed: err=%v res=%d", err, len(rep.Resources))
	}
	r := rep.Resources[0]
	if len(r.SchemaCandidates) == 0 || len(r.SemanticCandidates) == 0 || len(r.Candidates) != 0 {
		t.Fatalf("unexpected candidate sets: schema=%d semantic=%d intersection=%d", len(r.SchemaCandidates), len(r.SemanticCandidates), len(r.Candidates))
	}
	if sev1 == 0 || !hasVersionCombo {
		t.Fatalf("F-03 regression: auto mode must emit severity-1 SCHEMA_VERSION_COMBINATION when candidates intersection is 0 (got sev1=%d combo=%t)", sev1, hasVersionCombo)
	}
}
