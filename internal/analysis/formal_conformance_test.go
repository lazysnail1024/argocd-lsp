package analysis

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

// TestFormalSummaryHomomorphismRegression enforces summary homomorphism
// invariants directly against the live Go implementation:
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

// TestFormalMultiVersionAutoDisjointRegression verifies multi-version auto mode
// semantics directly against the Go analyzer: auto mode must emit a severity-1 diagnostic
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

// TestSummaryHomomorphismDifferential verifies full vs compact Document parity
// across Application, AppProject, and ApplicationSet shapes (replaces tautological
// SummaryHomomorphism.tla with direct differential testing of Go functions).
func TestSummaryHomomorphismDifferential(t *testing.T) {
	ctx := context.Background()
	a := &Analyzer{}
	projYAML := "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: myproj\n  namespace: argocd\nspec:\n  sourceRepos:\n    - '*'\n"
	projSnap, err := source.New("file:///ws/proj.yaml", 1, projYAML)
	if err != nil {
		t.Fatal(err)
	}
	projRes, err := a.Analyze(ctx, projSnap, "3.5.0")
	if err != nil {
		t.Fatal(err)
	}
	opts := DomainOptions{
		Context:               ctx,
		Complete:              true,
		ControlPlaneNamespace: "argocd",
		ReferencePolicy:       "closed",
	}
	pos := Position{Line: 3, Character: 9}

	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "app_absent_spec",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: a1\n  namespace: argocd\n",
		},
		{
			name: "app_nonmap_spec",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: a2\n  namespace: argocd\nspec: \"bad\"\n",
		},
		{
			name: "app_map_no_project",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: a3\n  namespace: argocd\nspec:\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n",
		},
		{
			name: "app_literal_project",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: a4\n  namespace: argocd\nspec:\n  project: myproj\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n",
		},
		{
			name: "app_multiline_project",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: a5\n  namespace: argocd\nspec:\n  project: |-\n    myproj\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n",
		},
		{
			name: "app_anchor_derived_project",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: a6\n  namespace: argocd\n  annotations:\n    p: &p myproj\nspec:\n  project: *p\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n",
		},
		{
			name: "appset_static_project",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata:\n  name: as1\n  namespace: argocd\nspec:\n  generators:\n    - list:\n        elements:\n          - env: prod\n  template:\n    metadata:\n      name: app-{{env}}\n    spec:\n      project: myproj\n      source:\n        repoURL: https://example.com/r.git\n        path: apps\n      destination:\n        server: https://kubernetes.default.svc\n        namespace: default\n",
		},
		{
			name: "appset_dynamic_project",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata:\n  name: as2\n  namespace: argocd\nspec:\n  goTemplate: true\n  generators:\n    - list:\n        elements:\n          - env: prod\n  template:\n    metadata:\n      name: app-{{.env}}\n    spec:\n      project: \"{{.env}}\"\n      source:\n        repoURL: https://example.com/r.git\n        path: apps\n      destination:\n        server: https://kubernetes.default.svc\n        namespace: default\n",
		},
		{
			name: "appset_dynamic_template_patch",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata:\n  name: as3\n  namespace: argocd\nspec:\n  goTemplate: true\n  generators:\n    - list:\n        elements:\n          - env: prod\n  template:\n    metadata:\n      name: app-{{.env}}\n    spec:\n      project: myproj\n      source:\n        repoURL: https://example.com/r.git\n        path: apps\n      destination:\n        server: https://kubernetes.default.svc\n        namespace: default\n  templatePatch: |\n    spec:\n      project: \"{{.env}}\"\n",
		},
	}

	diagKey := func(ds []Diagnostic) []string {
		out := make([]string, 0, len(ds))
		for _, d := range ds {
			out = append(out, d.URI+"|"+d.Code+"|"+d.Message)
		}
		slices.Sort(out)
		return out
	}
	reasonOf := func(err error) string {
		if err == nil {
			return ""
		}
		if r := ExplainRefusal(err); r != nil {
			return r.ReasonCode
		}
		return err.Error()
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := source.New(source.URI("file:///ws/"+tc.name+".yaml"), 1, tc.yaml)
			if err != nil {
				t.Fatal(err)
			}
			res, err := a.Analyze(ctx, snap, "3.5.0")
			if err != nil {
				t.Fatal(err)
			}
			fullDocs := append(slices.Clone(projRes.Documents), res.Documents...)
			compactDocs := append(slices.Clone(projRes.Documents), Summarize(res.Documents, "argocd").Documents...)

			// 1. Domain homomorphism: full vs compact produce identical diagnostics.
			fullDiags := diagKey(Domain(fullDocs, opts))
			compactDiags := diagKey(Domain(compactDocs, opts))
			if !reflect.DeepEqual(fullDiags, compactDiags) {
				t.Fatalf("Domain homomorphism mismatch:\nfull:    %v\ncompact: %v", fullDiags, compactDiags)
			}

			// 2. PrepareProjectRename refusal homomorphism: full vs compact agree.
			fullTarget, fullErr := PrepareProjectRename(ctx, fullDocs, opts, "file:///ws/proj.yaml", pos)
			compactTarget, compactErr := PrepareProjectRename(ctx, compactDocs, opts, "file:///ws/proj.yaml", pos)
			if reasonOf(fullErr) != reasonOf(compactErr) {
				t.Fatalf("PrepareProjectRename refusal mismatch: full=%q compact=%q", reasonOf(fullErr), reasonOf(compactErr))
			}
			if fullErr == nil && !reflect.DeepEqual(fullTarget.URIs, compactTarget.URIs) {
				t.Fatalf("PrepareProjectRename URI mismatch: full=%v compact=%v", fullTarget.URIs, compactTarget.URIs)
			}

			// 3. ReferencesExplained DYNAMIC_REFERENCE => PrepareProjectRename refuses too.
			if _, refRefusal := ReferencesExplained(fullDocs, opts, "file:///ws/proj.yaml", pos, true); refRefusal != nil && refRefusal.ReasonCode == "DYNAMIC_REFERENCE" {
				if r := reasonOf(fullErr); r != "DYNAMIC_REFERENCE" && r != "INPUT_UNAVAILABLE" {
					t.Fatalf("References/Rename parity violated: References refused DYNAMIC_REFERENCE but PrepareProjectRename got %q", r)
				}
			}
		})
	}
}

// TestMultiVersionSchemaPropertyDifferential directly verifies auto-mode vs
// CompatibilityAnalyzer candidate intersection and pinned-version soundness
// against the real Argo CD schema catalog (replaces tautological MultiVersionSchema.tla).
func TestMultiVersionSchemaPropertyDifferential(t *testing.T) {
	ctx := context.Background()
	ca := &CompatibilityAnalyzer{}
	a := &Analyzer{}

	cases := []struct {
		name              string
		yaml              string
		expectAutoZeroErr bool
	}{
		{
			name:              "clean_modern_app",
			yaml:              "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: clean\n  namespace: argocd\nspec:\n  project: default\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n",
			expectAutoZeroErr: true,
		},
		{
			name:              "single_source_ref_3_5_plus",
			yaml:              "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: ssref\n  namespace: argocd\nspec:\n  project: default\n  sources:\n    - repoURL: https://example.com/r.git\n      path: chart\n      ref: values\n      helm:\n        valueFiles:\n          - $values/values.yaml\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n",
			expectAutoZeroErr: true,
		},
		{
			name:              "disjoint_schema_and_semantic_axes",
			yaml:              "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata:\n  name: disjoint\n  namespace: argocd\nspec:\n  generators:\n    - list:\n        elements:\n          - env: prod\n  template:\n    metadata:\n      name: demo\n    spec:\n      project: default\n      destination:\n        server: https://kubernetes.default.svc\n        namespace: default\n      sources:\n        - repoURL: https://example.com/r.git\n          path: chart\n          ref: values\n          helm:\n            valueFiles:\n              - $values/values.yaml\nstatus:\n  applicationStatus:\n    - application: demo\n      message: synced\n      status: Synced\n      step: \"1\"\n",
			expectAutoZeroErr: false,
		},
		{
			name:              "invalid_schema_type_everywhere",
			yaml:              "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: badtype\n  namespace: argocd\nspec:\n  project: 12345\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n",
			expectAutoZeroErr: false,
		},
		{
			name:              "local_destination_conflict",
			yaml:              "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: destconflict\n  namespace: argocd\nspec:\n  project: default\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    name: in-cluster\n    namespace: default\n",
			expectAutoZeroErr: false,
		},
	}

	countSev1 := func(ds []Diagnostic) int {
		n := 0
		for _, d := range ds {
			if d.Severity == 1 {
				n++
			}
		}
		return n
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := source.New(source.URI("file:///ws/"+tc.name+".yaml"), 1, tc.yaml)
			if err != nil {
				t.Fatal(err)
			}
			checked, err := ca.Analyze(ctx, snap)
			if err != nil {
				t.Fatal(err)
			}
			autoDiags := append(slices.Clone(checked.Diagnostics), Domain(checked.Documents, DomainOptions{Context: ctx})...)
			autoZeroErr := countSev1(autoDiags) == 0

			rep, _, _, err := ca.Explain(ctx, checked, "auto", "/ws", "root", nil, false, nil)
			if err != nil || len(rep.Resources) != 1 {
				t.Fatalf("Explain failed: err=%v resources=%d", err, len(rep.Resources))
			}
			hasCandidates := len(rep.Resources[0].Candidates) > 0
			if autoZeroErr != tc.expectAutoZeroErr {
				t.Fatalf("autoZeroErr=%t want=%t (diags=%v)", autoZeroErr, tc.expectAutoZeroErr, autoDiags)
			}
			if autoZeroErr != hasCandidates {
				t.Fatalf("AutoModeMatchesCompatCandidates violated: autoZeroErr=%t hasCandidates=%t (candidates=%d)", autoZeroErr, hasCandidates, len(rep.Resources[0].Candidates))
			}
			if hasCandidates {
				// Pinning to first and last candidate versions must introduce zero severity-1 errors.
				cands := rep.Resources[0].Candidates
				sample := []string{cands[0], cands[len(cands)-1]}
				for _, ver := range sample {
					pinned, err := a.Analyze(ctx, snap, ver)
					if err != nil {
						t.Fatalf("Analyze pinned %s: %v", ver, err)
					}
					pDiags := append(slices.Clone(pinned.Diagnostics), Domain(pinned.Documents, DomainOptions{Context: ctx})...)
					if n := countSev1(pDiags); n != 0 {
						t.Fatalf("candidate version %s produced %d severity-1 errors: %v", ver, n, pDiags)
					}
				}
			}
		})
	}
}

// TestSafeRefactorPropertyMatrix directly verifies RenameProject preconditions,
// provenance guards, built-in "default" refusal, and post-edit safety
// (replaces tautological SafeRefactor.tla).
func TestSafeRefactorPropertyMatrix(t *testing.T) {
	ctx := context.Background()
	a := &Analyzer{}

	parseDocs := func(files map[string]string) []Document {
		var docs []Document
		for uri, text := range files {
			snap, err := source.New(source.URI(uri), 1, text)
			if err != nil {
				t.Fatal(err)
			}
			res, err := a.Analyze(ctx, snap, "3.5.0")
			if err != nil {
				t.Fatal(err)
			}
			docs = append(docs, res.Documents...)
		}
		return docs
	}

	projP1 := "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: p1\n  namespace: argocd\nspec:\n  sourceRepos:\n    - '*'\n"
	projDefault := "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: default\n  namespace: argocd\nspec:\n  sourceRepos:\n    - '*'\n"
	projP2 := "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: p2\n  namespace: argocd\nspec:\n  sourceRepos:\n    - '*'\n"
	appP1 := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: web\n  namespace: argocd\nspec:\n  project: p1\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n"
	appAlias := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: web\n  namespace: argocd\n  annotations:\n    p: &p p1\nspec:\n  project: *p\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n"

	closedOpts := DomainOptions{Context: ctx, Complete: true, ControlPlaneNamespace: "argocd", ReferencePolicy: "closed"}
	declPos := Position{Line: 3, Character: 9}

	refusalCases := []struct {
		name    string
		files   map[string]string
		opts    DomainOptions
		newName string
	}{
		{"incomplete_scope", map[string]string{"file:///ws/p.yaml": projP1, "file:///ws/a.yaml": appP1}, DomainOptions{Context: ctx, Complete: false, ControlPlaneNamespace: "argocd", ReferencePolicy: "closed"}, "p3"},
		{"empty_cp_namespace", map[string]string{"file:///ws/p.yaml": projP1, "file:///ws/a.yaml": appP1}, DomainOptions{Context: ctx, Complete: true, ControlPlaneNamespace: "", ReferencePolicy: "closed"}, "p3"},
		{"open_reference_policy", map[string]string{"file:///ws/p.yaml": projP1, "file:///ws/a.yaml": appP1}, DomainOptions{Context: ctx, Complete: true, ControlPlaneNamespace: "argocd", ReferencePolicy: "open"}, "p3"},
		{"source_is_default", map[string]string{"file:///ws/p.yaml": projDefault}, closedOpts, "p3"},
		{"target_is_default", map[string]string{"file:///ws/p.yaml": projP1, "file:///ws/a.yaml": appP1}, closedOpts, "default"},
		{"duplicate_declarations", map[string]string{"file:///ws/p.yaml": projP1, "file:///ws/p2.yaml": projP1, "file:///ws/a.yaml": appP1}, closedOpts, "p3"},
		{"target_already_used", map[string]string{"file:///ws/p.yaml": projP1, "file:///ws/p2.yaml": projP2, "file:///ws/a.yaml": appP1}, closedOpts, "p2"},
		{"non_exact_alias_provenance", map[string]string{"file:///ws/p.yaml": projP1, "file:///ws/a.yaml": appAlias}, closedOpts, "p3"},
	}

	for _, tc := range refusalCases {
		t.Run("Refuse_"+tc.name, func(t *testing.T) {
			docs := parseDocs(tc.files)
			if plans, err := RenameProject(ctx, docs, tc.opts, "file:///ws/p.yaml", declPos, tc.newName); err == nil {
				t.Fatalf("expected RenameProject to refuse %s, but got plans=%v", tc.name, plans)
			}
		})
	}

	// Valid closed-scope rename succeeds and introduces zero new severity-1 errors.
	t.Run("ValidClosedScopeRename", func(t *testing.T) {
		docs := parseDocs(map[string]string{"file:///ws/p.yaml": projP1, "file:///ws/a.yaml": appP1})
		plans, err := RenameProject(ctx, docs, closedOpts, "file:///ws/p.yaml", declPos, "renamed-proj")
		if err != nil {
			t.Fatalf("expected valid RenameProject to succeed, got %v", err)
		}
		if len(plans) != 2 {
			t.Fatalf("expected 2 document plans (decl + use), got %d", len(plans))
		}
		var updatedDocs []Document
		for _, p := range plans {
			nextSnap, err := edit.Apply(p.Document.Snapshot, p.Document.Snapshot.Revision()+1, p.Plan)
			if err != nil {
				t.Fatalf("edit.Apply %s: %v", p.Document.Snapshot.URI(), err)
			}
			res, err := a.Analyze(ctx, nextSnap, "3.5.0")
			if err != nil {
				t.Fatalf("re-analyze %s: %v", nextSnap.URI(), err)
			}
			updatedDocs = append(updatedDocs, res.Documents...)
		}
		for _, d := range Domain(updatedDocs, closedOpts) {
			if d.Severity == 1 {
				t.Fatalf("valid rename introduced severity-1 diagnostic: %+v", d)
			}
		}
	})
}
