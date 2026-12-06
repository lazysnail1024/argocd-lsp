package analysis

import (
	"context"
	"strings"
	"testing"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func posAt(t *testing.T, text, needle string, delta int) Position {
	t.Helper()
	idx := strings.Index(text, needle)
	if idx < 0 {
		t.Fatalf("needle %q not found in:\n%s", needle, text)
	}
	snap := wt.Must(source.New("file:///pos.yaml", 1, text))
	p, err := snap.Position(idx + delta)
	if err != nil {
		t.Fatalf("position for %q+%d: %v", needle, delta, err)
	}
	return Position{Line: p.Line, Character: p.UTF16Column}
}

func TestHelmSourceDocumentsRelaxedSingleLineScalars(t *testing.T) {
	const appTpl = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: {{ .Release.Name | quote }}
  namespace: "{{- .Release.Namespace | default "argocd" -}}"
  labels:
    short: {{ printf "%s-app" .Release.Name | trunc 63 | trimSuffix "-" }}
    full: {{ include "demo.fullname" . }}
    root: {{ include "demo.fullname" $ | quote }}
    req: {{ required "env required" .Values.env }}
    nested: {{ default (.Values.fallback | default "prod") .Values.env }}
    inlineTrim: pre-{{- .Values.tag -}}-suf
    utf8: {{ .Values.note | default "\u4e2d\u6587" }}
spec:
  project: team
  sources:
    - repoURL: https://example.org/values
      targetRevision: main
      ref: values
    - repoURL: https://example.org/chart
      targetRevision: {{ .Values.targetRevision | default "main" }}
      helm:
        valueFiles:
          - $values/apps/payments/values-prod.yaml
  destination:
    server: https://kubernetes.default.svc
    namespace: {{ printf "%s-ns" .Release.Name }}
`
	const projTpl = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: team
  namespace: argocd
spec:
  description: {{ .Values.description | quote }}
  sourceRepos:
    - '*'
`
	ctx := context.Background()
	appURI := "file:///ws/chart/templates/app.yaml"
	projURI := "file:///ws/chart/templates/project.yaml"
	appSnap := wt.Must(source.New(source.URI(appURI), 1, appTpl))
	projSnap := wt.Must(source.New(source.URI(projURI), 1, projTpl))

	appDocs := HelmSourceDocuments(ctx, appSnap, "3.5.6")
	reqT(t, len(appDocs) == 1 && appDocs[0].Kind == "Application", "expected 1 Application doc, got %+v", appDocs)
	projDocs := HelmSourceDocuments(ctx, projSnap, "3.5.6")
	reqT(t, len(projDocs) == 1 && projDocs[0].Kind == "AppProject", "expected 1 AppProject doc, got %+v", projDocs)

	// Verify dynamic fields were cleared and recorded in UnknownPaths.
	reqT(t, metaStr(appDocs[0], "name") == "" && appDocs[0].UnknownPaths["metadata/name"], "metadata.name must be unknown")
	reqT(t, metaStr(appDocs[0], "namespace") == "" && appDocs[0].UnknownPaths["metadata/namespace"], "metadata.namespace must be unknown")
	reqT(t, appDocs[0].UnknownPaths["spec/sources/1/targetRevision"], "targetRevision must be unknown")

	// Verify exact range preservation on spec.project -> AppProject metadata.name.
	allDocs := append(appDocs, projDocs...)
	projPos := posAt(t, appTpl, "project: team", len("project: "))
	gotName, onProj := ProjectDefinitionTarget(appDocs, appURI, projPos)
	reqT(t, onProj && gotName == "team", "ProjectDefinitionTarget = (%q, %v)", gotName, onProj)

	defs := Definition(allDocs, DomainOptions{ControlPlaneNamespace: "argocd"}, appURI, projPos)
	reqT(t, len(defs) == 1 && defs[0].URI == projURI, "spec.project defs = %+v", defs)
	wantProjStart := posAt(t, projTpl, "name: team", len("name: "))
	wantProjEnd := posAt(t, projTpl, "name: team", len("name: team"))
	reqT(t, defs[0].Range == Range{Start: wantProjStart, End: wantProjEnd}, "project range got=%+v want=%+v..%+v", defs[0].Range, wantProjStart, wantProjEnd)

	// Verify same-file $values -> ref: values with exact range.
	refUsePos := posAt(t, appTpl, "$values/apps", 2)
	refDefs := Definition(allDocs, DomainOptions{ControlPlaneNamespace: "argocd"}, appURI, refUsePos)
	reqT(t, len(refDefs) == 1 && refDefs[0].URI == appURI, "ref defs = %+v", refDefs)
	wantRefStart := posAt(t, appTpl, "ref: values", len("ref: "))
	wantRefEnd := posAt(t, appTpl, "ref: values", len("ref: values"))
	reqT(t, refDefs[0].Range == Range{Start: wantRefStart, End: wantRefEnd}, "ref range got=%+v want=%+v..%+v", refDefs[0].Range, wantRefStart, wantRefEnd)
}

func TestHelmSourceDocumentsRejectsUnsafeConstructs(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{
			name: "if-control-flow",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\nspec:\n  project: team\n{{- if .Values.enabled }}\n  revisionHistoryLimit: 5\n{{- end }}\n",
		},
		{
			name: "range-control-flow",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\nspec:\n  project: team\n{{- range .Values.items }}\n  # item\n{{- end }}\n",
		},
		{
			name: "with-control-flow",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\nspec:\n  project: team\n{{- with .Values.x }}\n  info: []\n{{- end }}\n",
		},
		{
			name: "define-block",
			text: "{{- define \"demo.name\" -}}app{{- end -}}\napiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\nspec:\n  project: team\n",
		},
		{
			name: "variable-declaration",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ $n := .Release.Name }}\nspec:\n  project: team\n",
		},
		{
			name: "multiline-action",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{\n    .Release.Name | quote\n  }}\nspec:\n  project: team\n",
		},
		{
			name: "toYaml-nindent",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\nspec:\n  project: team\n  syncPolicy: {{ toYaml .Values.syncPolicy | nindent 4 }}\n",
		},
		{
			name: "include-nindent",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\n  labels: {{ include \"demo.labels\" . | nindent 4 }}\nspec:\n  project: team\n",
		},
		{
			name: "include-indent",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\n  labels: {{ include \"demo.labels\" . | indent 4 }}\nspec:\n  project: team\n",
		},
		{
			name: "standalone-include-line",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\n  labels:\n    {{ include \"demo.labels\" . }}\nspec:\n  project: team\n",
		},
		{
			name: "tpl-function",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ tpl .Values.tpl . }}\nspec:\n  project: team\n",
		},
		{
			name: "newline-in-string-arg",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ printf \"a\\nb\" }}\nspec:\n  project: team\n",
		},
		{
			name: "dynamic-key",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\n  labels:\n    {{ .Values.key }}: val\nspec:\n  project: team\n",
		},
		{
			name: "flow-dynamic-key",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\n  labels: { {{ .Values.key }}: val }\nspec:\n  project: team\n",
		},
		{
			name: "right-trim-eats-newline",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Release.Name -}}\nspec:\n  project: team\n",
		},
		{
			name: "left-trim-eats-colon-space",
			text: "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{- .Release.Name }}\nspec:\n  project: team\n",
		},
	}
	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := wt.Must(source.New("file:///ws/chart/templates/bad.yaml", 1, tc.text))
			docs := HelmSourceDocuments(ctx, snap, "3.5.6")
			reqT(t, len(docs) == 0, "expected nil/empty docs for %s, got %d", tc.name, len(docs))
		})
	}
}

func TestHelmSourceDocumentsDoesNotGuessCriticalFields(t *testing.T) {
	ctx := context.Background()
	projStatic := wt.Must(source.New("file:///ws/project.yaml", 1, "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: team\n  namespace: argocd\nspec: {}\n"))
	projDocs := HelmSourceDocuments(ctx, projStatic, "3.5.6")

	// Dynamic apiVersion or kind -> document not emitted.
	for _, tpl := range []string{
		"apiVersion: {{ .Values.api | default \"argoproj.io/v1alpha1\" }}\nkind: Application\nmetadata: {name: app}\nspec: {project: team}\n",
		"apiVersion: argoproj.io/v1alpha1\nkind: {{ .Values.kind | default \"Application\" }}\nmetadata: {name: app}\nspec: {project: team}\n",
	} {
		docs := HelmSourceDocuments(ctx, wt.Must(source.New("file:///ws/chart/templates/app.yaml", 1, tpl)), "3.5.6")
		reqT(t, len(docs) == 0, "dynamic apiVersion/kind must not be guessed")
	}

	// Dynamic spec.project -> no definition.
	dynProjApp := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\nspec:\n  project: {{ .Values.project | default \"team\" }}\n"
	dynAppURI := "file:///ws/chart/templates/dyn-app.yaml"
	dynAppDocs := HelmSourceDocuments(ctx, wt.Must(source.New(source.URI(dynAppURI), 1, dynProjApp)), "3.5.6")
	reqT(t, len(dynAppDocs) == 1, "expected 1 doc for dynamic project app")
	pPos := posAt(t, dynProjApp, "{{ .Values.project", 4)
	_, onProj := ProjectDefinitionTarget(dynAppDocs, dynAppURI, pPos)
	reqT(t, !onProj, "dynamic spec.project must not trigger ProjectDefinitionTarget")
	reqT(t, len(Definition(append(dynAppDocs, projDocs...), DomainOptions{ControlPlaneNamespace: "argocd"}, dynAppURI, pPos)) == 0, "dynamic spec.project must not resolve")

	// Dynamic AppProject metadata.name or metadata.namespace -> no definition when controlPlaneNamespace is set.
	appStaticText := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Release.Name | quote }}\nspec:\n  project: team\n"
	appStaticURI := "file:///ws/chart/templates/app.yaml"
	appStaticDocs := HelmSourceDocuments(ctx, wt.Must(source.New(source.URI(appStaticURI), 1, appStaticText)), "3.5.6")
	for _, badProj := range []string{
		"apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: {{ .Values.name | default \"team\" }}\n  namespace: argocd\nspec: {}\n",
		"apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: team\n  namespace: {{ .Release.Namespace | default \"argocd\" }}\nspec: {}\n",
	} {
		candDocs := HelmSourceDocuments(ctx, wt.Must(source.New("file:///ws/chart/templates/proj.yaml", 1, badProj)), "3.5.6")
		got := Definition(append(appStaticDocs, candDocs...), DomainOptions{ControlPlaneNamespace: "argocd"}, appStaticURI, posAt(t, appStaticText, "project: team", len("project: ")))
		reqT(t, len(got) == 0, "dynamic AppProject name/namespace must not match: %+v", got)
	}

	// Dynamic targetRevision must not falsely match empty targetRevision mapping.
	dynRevApp := `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: {{ .Release.Name | quote }}
spec:
  project: team
  source:
    repoURL: https://example.org/repo
    targetRevision: {{ .Values.rev | default "main" }}
    path: apps/payments
    helm:
      valueFiles:
        - values-prod.yaml
`
	dynRevURI := "file:///ws/chart/templates/dyn-rev.yaml"
	dynRevDocs := HelmSourceDocuments(ctx, wt.Must(source.New(source.URI(dynRevURI), 1, dynRevApp)), "3.5.6")
	calls := 0
	got := Definition(dynRevDocs, DomainOptions{
		ResolveLocalFile: func(_ context.Context, _, _, _, _ string) (string, bool) {
			calls++
			return "file:///ws/repo/apps/payments/values-prod.yaml", true
		},
	}, dynRevURI, posAt(t, dynRevApp, "values-prod.yaml", 3))
	reqT(t, len(got) == 0 && calls == 0, "dynamic targetRevision must not invoke ResolveLocalFile: got=%+v calls=%d", got, calls)

	// Dynamic valueFiles entry must not guess.
	dynVFApp := `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: {{ .Release.Name | quote }}
spec:
  project: team
  sources:
    - repoURL: https://example.org/values
      targetRevision: main
      ref: values
    - repoURL: https://example.org/chart
      helm:
        valueFiles:
          - $values/apps/{{ .Values.env }}/values.yaml
`
	dynVFURI := "file:///ws/chart/templates/dyn-vf.yaml"
	dynVFDocs := HelmSourceDocuments(ctx, wt.Must(source.New(source.URI(dynVFURI), 1, dynVFApp)), "3.5.6")
	got = Definition(dynVFDocs, DomainOptions{
		ResolveLocalFile: func(_ context.Context, _, _, _, _ string) (string, bool) {
			calls++
			return "file:///ws/repo/values.yaml", true
		},
	}, dynVFURI, posAt(t, dynVFApp, "$values/apps/", 2))
	reqT(t, len(got) == 0 && calls == 0, "dynamic valueFiles entry must not guess: got=%+v calls=%d", got, calls)
}

func TestDefinitionValueFilesSegmentedAndSingleSource(t *testing.T) {
	const multiYAML = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: payments
spec:
  project: team
  sources:
    - repoURL: https://example.org/values
      targetRevision: main
      ref: values
    - repoURL: https://example.org/charts
      targetRevision: main
      path: charts/payments
      helm:
        valueFiles:
          - $values/apps/payments/values-prod.yaml
          - values-base.yaml
          - https://example.org/remote-values.yaml
          - /etc/passwd
        fileParameters:
          - name: cfg
            path: "$values/apps/payments/config.json"
          - name: local
            path: configs/local.json
`
	uri := "file:///workspace/resources.yaml"
	docs := summaryDocuments(t, multiYAML)

	type lookupCall struct{ repo, rev, srcPath, rel string }
	var calls []lookupCall
	resolver := func(_ context.Context, repo, rev, srcPath, rel string) (string, bool) {
		calls = append(calls, lookupCall{repo, rev, srcPath, rel})
		switch {
		case repo == "https://example.org/values" && rev == "main" && srcPath == "" && rel == "apps/payments/values-prod.yaml":
			return "file:///workspace/values-repo/apps/payments/values-prod.yaml", true
		case repo == "https://example.org/values" && rev == "main" && srcPath == "" && rel == "apps/payments/config.json":
			return "file:///workspace/values-repo/apps/payments/config.json", true
		case repo == "https://example.org/charts" && rev == "main" && srcPath == "charts/payments" && rel == "values-base.yaml":
			return "file:///workspace/charts-repo/charts/payments/values-base.yaml", true
		case repo == "https://example.org/charts" && rev == "main" && srcPath == "charts/payments" && rel == "configs/local.json":
			return "file:///workspace/charts-repo/charts/payments/configs/local.json", true
		default:
			return "", false
		}
	}
	opts := DomainOptions{ResolveLocalFile: resolver}
	refStart := posAt(t, multiYAML, "ref: values", len("ref: "))
	refEnd := posAt(t, multiYAML, "ref: values", len("ref: values"))
	wantRefLoc := Location{URI: uri, Range: Range{Start: refStart, End: refEnd}}

	// 1. Cursor on $values prefix (including right before '/') jumps to ref: values with 0 resolver calls.
	for _, delta := range []int{0, 1, len("$values")} {
		calls = nil
		got := Definition(docs, opts, uri, posAt(t, multiYAML, "$values/apps/payments/values-prod.yaml", delta))
		reqT(t, len(got) == 1 && got[0] == wantRefLoc && len(calls) == 0, "prefix delta=%d got=%+v calls=%+v", delta, got, calls)
	}

	// 2. Cursor on /subpath jumps directly to local file with Range 0:0..0:0 and 1 resolver call.
	calls = nil
	got := Definition(docs, opts, uri, posAt(t, multiYAML, "$values/apps/payments/values-prod.yaml", len("$values/")+3))
	reqT(t, len(got) == 1 && got[0] == (Location{URI: "file:///workspace/values-repo/apps/payments/values-prod.yaml"}) && len(calls) == 1, "subpath valueFile got=%+v calls=%+v", got, calls)

	// 3. Quoted fileParameters[].path on /subpath jumps directly to local file.
	calls = nil
	got = Definition(docs, opts, uri, posAt(t, multiYAML, "$values/apps/payments/config.json", len("$values/")+2))
	reqT(t, len(got) == 1 && got[0] == (Location{URI: "file:///workspace/values-repo/apps/payments/config.json"}) && len(calls) == 1, "subpath fileParam got=%+v calls=%+v", got, calls)

	// 4. Without repositories (ResolveLocalFile == nil), /subpath falls back to ref: values.
	got = Definition(docs, DomainOptions{}, uri, posAt(t, multiYAML, "$values/apps/payments/values-prod.yaml", len("$values/")+5))
	reqT(t, len(got) == 1 && got[0] == wantRefLoc, "no-repos fallback got=%+v", got)

	// 5. Missing local file falls back to ref: values.
	got = Definition(docs, DomainOptions{
		ResolveLocalFile: func(_ context.Context, _, _, _, _ string) (string, bool) { return "", false },
	}, uri, posAt(t, multiYAML, "$values/apps/payments/values-prod.yaml", len("$values/")+5))
	reqT(t, len(got) == 1 && got[0] == wantRefLoc, "missing-file fallback got=%+v", got)

	// 6. Multi-source non-$ relative valueFiles and fileParameters[].path resolve via owning source.
	calls = nil
	got = Definition(docs, opts, uri, posAt(t, multiYAML, "values-base.yaml", 4))
	reqT(t, len(got) == 1 && got[0] == (Location{URI: "file:///workspace/charts-repo/charts/payments/values-base.yaml"}) && len(calls) == 1, "multi-source rel valueFile got=%+v calls=%+v", got, calls)

	calls = nil
	got = Definition(docs, opts, uri, posAt(t, multiYAML, "configs/local.json", 4))
	reqT(t, len(got) == 1 && got[0] == (Location{URI: "file:///workspace/charts-repo/charts/payments/configs/local.json"}) && len(calls) == 1, "multi-source rel fileParam got=%+v calls=%+v", got, calls)

	// 7. URL and absolute path rejected before calling resolver.
	for _, needle := range []string{"https://example.org/remote-values.yaml", "/etc/passwd"} {
		calls = nil
		got = Definition(docs, opts, uri, posAt(t, multiYAML, needle, 4))
		reqT(t, len(got) == 0 && len(calls) == 0, "unsafe %q got=%+v calls=%+v", needle, got, calls)
	}

	// 8. Single-source ApplicationSet template (both valueFiles and fileParameters[].path).
	const appSetYAML = `apiVersion: argoproj.io/v1alpha1
kind: ApplicationSet
metadata:
  name: payments-set
spec:
  generators:
    - list:
        elements:
          - env: prod
  template:
    metadata:
      name: "{{env}}-payments"
    spec:
      project: team
      source:
        repoURL: https://example.org/charts
        targetRevision: main
        path: charts/payments
        helm:
          valueFiles:
            - values-base.yaml
            - values-{{env}}.yaml
          fileParameters:
            - name: local
              path: configs/local.json
`
	asDocs := summaryDocuments(t, appSetYAML)
	calls = nil
	got = Definition(asDocs, opts, uri, posAt(t, appSetYAML, "values-base.yaml", 3))
	reqT(t, len(got) == 1 && got[0] == (Location{URI: "file:///workspace/charts-repo/charts/payments/values-base.yaml"}) && len(calls) == 1, "appset valueFile got=%+v calls=%+v", got, calls)

	calls = nil
	got = Definition(asDocs, opts, uri, posAt(t, appSetYAML, "configs/local.json", 3))
	reqT(t, len(got) == 1 && got[0] == (Location{URI: "file:///workspace/charts-repo/charts/payments/configs/local.json"}) && len(calls) == 1, "appset fileParam got=%+v calls=%+v", got, calls)

	calls = nil
	got = Definition(asDocs, opts, uri, posAt(t, appSetYAML, "values-{{env}}.yaml", 3))
	reqT(t, len(got) == 0 && len(calls) == 0, "appset dynamic valueFile got=%+v calls=%+v", got, calls)
}
