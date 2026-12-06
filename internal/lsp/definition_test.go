package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func writeTreeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		reqT(t, os.MkdirAll(filepath.Dir(full), 0o755) == nil, "mkdir %s", rel)
		reqT(t, os.WriteFile(full, []byte(content), 0o600) == nil, "write %s", rel)
	}
}

func posOf(t *testing.T, text, needle string, delta int) analysis.Position {
	t.Helper()
	idx := strings.Index(text, needle)
	reqT(t, idx >= 0, "needle %q not found in:\n%s", needle, text)
	snap := wt.Must(source.New("file:///pos.yaml", 1, text))
	p := wt.Must(snap.Position(idx + delta))
	return analysis.Position{Line: p.Line, Character: p.UTF16Column}
}

func openBuf(t *testing.T, state *workspaceIndex, buffers map[string]buffer, path, text string, ver int) string {
	t.Helper()
	uri := workspace.FileURI(path)
	var snap source.Snapshot
	if old, open := state.documents.Snapshot(source.URI(uri)); open {
		snap = wt.Must(state.documents.Change(source.URI(uri), old.Revision(), []source.Change{{Range: source.Span{End: len(old.Text())}, Text: text}}))
	} else {
		snap = wt.Must(state.documents.Open(source.URI(uri), text))
	}
	buffers[uri] = buffer{
		uri:      uri,
		path:     path,
		snapshot: snap,
		version:  ver,
		revision: snap.Revision(),
	}
	return uri
}

func drainIndexBufs(t *testing.T, ctx context.Context, state *workspaceIndex, root string, buffers map[string]buffer, events workspaceEvents) completed {
	t.Helper()
	for {
		latest := state.advance(ctx, 1, []string{root}, buffers, "", events)
		events = workspaceEvents{}
		reqT(t, ctx.Err() == nil && len(latest.failures) == 0, "index failed: %v %v", ctx.Err(), latest.failures)
		if !latest.more {
			return latest
		}
	}
}

func runDefinitionQuery(t *testing.T, ctx context.Context, state *workspaceIndex, latest, local completed, buffers map[string]buffer, root, filePath string, pos analysis.Position) ([]analysis.Location, *readProof) {
	t.Helper()
	uri := workspace.FileURI(filePath)
	params, err := json.Marshal(M{
		"textDocument": M{"uri": uri},
		"position":     pos,
	})
	reqT(t, err == nil, "marshal params: %v", err)
	req := message{Method: "textDocument/definition", Params: params}
	fresh := state.query(ctx, req, latest, local, buffers, []string{root}, "", 1)
	reqT(t, fresh.err == nil, "query failed: %v", fresh.err)
	ans, code, why, _ := readRequest(ctx, req, fresh, 1, []string{root})
	reqT(t, code == 0, "readRequest failed: %d %s", code, why)
	locs, ok := ans.([]analysis.Location)
	if !ok {
		if empty, okEmpty := ans.([]any); okEmpty && len(empty) == 0 {
			locs = nil
		} else {
			t.Fatalf("unexpected definition answer type %T: %#v", ans, ans)
		}
	}
	proof := newReadProof(req, fresh, maps.Clone(buffers), []string{root}, "", map[string]uint64{root: 0})
	return locs, proof
}

func parseWorkMetrics(t *testing.T, logText string) map[string]int64 {
	t.Helper()
	metrics := map[string]int64{}
	for _, line := range strings.Split(logText, "\n") {
		body, ok := strings.CutPrefix(line, "argocd-work ")
		if !ok {
			continue
		}
		var rec struct {
			Event string           `json:"event"`
			Work  map[string]int64 `json:"work"`
		}
		if json.Unmarshal([]byte(body), &rec) == nil && len(rec.Work) > 0 {
			for k, v := range rec.Work {
				metrics[k] = v
			}
		}
	}
	return metrics
}

func TestHelmUnrenderedDefinitionChartAndWorkspaceAppProject(t *testing.T) {
	const appTpl = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: {{ printf "%s-app" .Release.Name | quote }}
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
    namespace: {{ .Release.Namespace | default "default" }}
`
	const chartProjPlain = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: team
  namespace: argocd
spec:
  sourceRepos: ['*']
`
	const outsideProjPlain = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: team
  namespace: argocd
spec:
  sourceRepos: ['*']
`
	root, err := filepath.EvalSymlinks(t.TempDir())
	reqT(t, err == nil, "eval tempdir: %v", err)
	writeTreeFiles(t, root, map[string]string{
		".argocd-ls.yaml":              testCfg,
		"chart/Chart.yaml":             "apiVersion: v2\nname: demo\nversion: 0.1.0\n",
		"chart/templates/app.yaml":     appTpl,
		"chart/templates/project.yaml": chartProjPlain,
		"external/project.yaml":        outsideProjPlain,
	})
	state := newWorkspaceIndex()
	t.Cleanup(state.close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	appPath := filepath.Join(root, "chart", "templates", "app.yaml")
	chartProjPath := filepath.Join(root, "chart", "templates", "project.yaml")
	outsideProjPath := filepath.Join(root, "external", "project.yaml")

	buffers := map[string]buffer{}
	openBuf(t, state, buffers, appPath, appTpl, 1)
	latest := drainIndexBufs(t, ctx, state, root, buffers, workspaceEvents{})

	// 1. F12 on spec.project hits both Chart-local and external workspace plain AppProject,
	// with Chart-local ordered first and deduplicated.
	locs, proof := runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, appPath, posOf(t, appTpl, "project: team", len("project: ")))
	reqT(t, proof != nil && proof.valid(buffers, []string{root}, "", map[string]uint64{root: 0}), "proof must be valid")
	reqT(t, len(locs) == 2 && locs[0].URI == workspace.FileURI(chartProjPath) && locs[1].URI == workspace.FileURI(outsideProjPath), "expected chart then external project, got %+v", locs)

	// 2. F12 on $values jumps to same-file ref: values.
	refLocs, _ := runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, appPath, posOf(t, appTpl, "$values/apps", 2))
	reqT(t, len(refLocs) == 1 && refLocs[0].URI == workspace.FileURI(appPath) && refLocs[0].Range.Start == posOf(t, appTpl, "ref: values", len("ref: ")), "same-file $values ref got %+v", refLocs)
}

func TestChartAppProjectTemplateScanAndOverlayAndSymlinkSafety(t *testing.T) {
	const appTpl = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: {{ .Release.Name | quote }}
spec:
  project: team
  source:
    repoURL: https://example.org/repo
    targetRevision: {{ .Values.rev | default "main" }}
  destination:
    server: https://kubernetes.default.svc
    namespace: default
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
	const complexIfProj = `{{- if .Values.createProject }}
apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: team
  namespace: argocd
spec: {}
{{- end }}
`
	const dynNameProj = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: {{ .Values.projectName | default "team" }}
  namespace: argocd
spec: {}
`
	const dynNsProj = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: team
  namespace: {{ .Release.Namespace | default "argocd" }}
spec: {}
`
	const rangeTpl = `{{- range .Values.apps }}
apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: {{ .name }}
spec: {}
{{- end }}
`
	const wrongNsProj = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: team
  namespace: other
spec:
  description: {{ .Values.description | quote }}
`
	const cmTpl = `apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-cm
data:
  key: value
`
	const helpersTpl = `{{- define "demo.fullname" -}}{{ .Release.Name }}{{- end -}}`

	parent := t.TempDir()
	root := filepath.Join(parent, "ws")
	reqT(t, os.MkdirAll(root, 0o755) == nil, "mkdir ws")
	root, err := filepath.EvalSymlinks(root)
	reqT(t, err == nil, "eval ws")

	// Note: intentionally NO chart/values.yaml!
	writeTreeFiles(t, root, map[string]string{
		".argocd-ls.yaml":                 testCfg,
		"chart/Chart.yaml":                "apiVersion: v2\nname: demo\nversion: 0.1.0\n",
		"chart/templates/_helpers.tpl":    helpersTpl,
		"chart/templates/app.yaml":        appTpl,
		"chart/templates/project.yaml":    projTpl,
		"chart/templates/if-project.yaml": complexIfProj,
		"chart/templates/range-proj.yaml": rangeTpl,
		"chart/templates/wrong-ns.yaml":   wrongNsProj,
		"chart/templates/dyn-name.yaml":   dynNameProj,
		"chart/templates/dyn-ns.yaml":     dynNsProj,
		"chart/templates/configmap.yaml":  cmTpl,
	})
	symlinkTarget := filepath.Join(parent, "external-proj.yaml")
	reqT(t, os.WriteFile(symlinkTarget, []byte(projTpl), 0o600) == nil, "write symlink target")
	if runtime.GOOS != "windows" {
		_ = os.Symlink(symlinkTarget, filepath.Join(root, "chart", "templates", "symlink-proj.yaml"))
	}

	state := newWorkspaceIndex()
	t.Cleanup(state.close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	appPath := filepath.Join(root, "chart", "templates", "app.yaml")
	projPath := filepath.Join(root, "chart", "templates", "project.yaml")
	buffers := map[string]buffer{}
	openBuf(t, state, buffers, appPath, appTpl, 1)
	latest := drainIndexBufs(t, ctx, state, root, buffers, workspaceEvents{})

	// 1. Finds static-name AppProject template on disk, skips _helpers.tpl, if-project, dyn-name, dyn-ns, ConfigMap, symlink.
	projPos := posOf(t, appTpl, "project: team", len("project: "))
	locs, proof := runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, appPath, projPos)
	reqT(t, proof != nil && proof.diskLocal && proof.valid(buffers, []string{root}, "", map[string]uint64{root: 0}), "diskLocal proof invalid")
	reqT(t, !proof.valid(buffers, []string{root}, "", map[string]uint64{root: 1}), "diskGeneration bump must invalidate diskLocal proof")
	reqT(t, len(locs) == 1 && locs[0].URI == workspace.FileURI(projPath), "expected only chart/templates/project.yaml, got %+v", locs)
	reqT(t, locs[0].Range.Start == posOf(t, projTpl, "name: team", len("name: ")), "exact range mismatch: %+v", locs[0].Range)

	// 2. Open buffer overlay takes precedence over disk without saving to disk.
	shiftedProj := "# extra comment line\n# second comment line\n" + projTpl
	openBuf(t, state, buffers, projPath, shiftedProj, 1)
	locsOverlay, overlayProof := runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, appPath, projPos)
	reqT(t, overlayProof != nil && overlayProof.valid(buffers, []string{root}, "", map[string]uint64{root: 0}), "overlay proof invalid")
	reqT(t, len(locsOverlay) == 1 && locsOverlay[0].URI == workspace.FileURI(projPath) && locsOverlay[0].Range.Start.Line == locs[0].Range.Start.Line+2, "overlay range not used: %+v", locsOverlay)

	// Editing the open buffer to another project name invalidates stale match immediately.
	renamedProj := strings.Replace(shiftedProj, "name: team", "name: other", 1)
	openBuf(t, state, buffers, projPath, renamedProj, 2)
	reqT(t, !overlayProof.valid(buffers, []string{root}, "", map[string]uint64{root: 0}), "overlay edit must invalidate prior proof")
	locsAfterRename, _ := runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, appPath, projPos)
	reqT(t, len(locsAfterRename) == 0, "renamed open AppProject must not match: %+v", locsAfterRename)
}

func TestValuesLocalFileDefinitionMultiSingleAndHelmTemplate(t *testing.T) {
	const cfgWithRepos = `schemaVersion: 1
targetVersion: "3.5.6"
controlPlaneNamespace: argocd
repositories:
  - repoURL: https://example.org/values
    targetRevision: main
    path: repos/values
  - repoURL: https://example.org/apps
    targetRevision: main
    path: repos/apps
`
	const multiApp = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: payments
spec:
  project: default
  sources:
    - repoURL: https://example.org/values
      targetRevision: main
      ref: values
    - repoURL: https://example.org/apps
      targetRevision: main
      path: charts/payments
      helm:
        valueFiles:
          - $values/apps/payments/values-prod.yaml
          - $values/apps/payments/missing.yaml
          - values-local.yaml
          - https://example.org/remote.yaml
          - ../../../outside.yaml
          - sub
        fileParameters:
          - name: cfg
            path: $values/apps/payments/config.json
          - name: local
            path: configs/local.json
  destination: {server: https://kubernetes.default.svc, namespace: default}
`
	const singleApp = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: single-payments
spec:
  project: default
  source:
    repoURL: https://example.org/apps
    targetRevision: main
    path: charts/payments
    helm:
      valueFiles:
        - values-local.yaml
        - https://example.org/remote.yaml
        - ../../../outside.yaml
        - escape-link.yaml
        - sub
      fileParameters:
        - name: local
          path: configs/local.json
  destination: {server: https://kubernetes.default.svc, namespace: default}
`
	const helmApp = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: {{ .Release.Name | quote }}
spec:
  project: default
  source:
    repoURL: https://example.org/apps
    targetRevision: main
    path: charts/payments
    helm:
      valueFiles:
        - values-local.yaml
  destination:
    server: https://kubernetes.default.svc
    namespace: {{ .Values.ns | default "default" }}
`
	const helmAppSet = `apiVersion: argoproj.io/v1alpha1
kind: ApplicationSet
metadata:
  name: {{ printf "%s-set" .Release.Name | quote }}
spec:
  generators:
    - list:
        elements:
          - env: prod
  template:
    metadata:
      name: "{{env}}-payments"
    spec:
      project: default
      sources:
        - repoURL: https://example.org/values
          targetRevision: main
          ref: values
        - repoURL: https://example.org/apps
          targetRevision: main
          path: charts/payments
          helm:
            valueFiles:
              - $values/apps/payments/values-prod.yaml
              - values-local.yaml
            fileParameters:
              - name: cfg
                path: $values/apps/payments/config.json
      destination:
        server: https://kubernetes.default.svc
        namespace: {{ .Values.ns | default "default" }}
`
	parent := t.TempDir()
	outsideFile := filepath.Join(parent, "outside.yaml")
	reqT(t, os.WriteFile(outsideFile, []byte("secret: true\n"), 0o600) == nil, "write outside")
	root := filepath.Join(parent, "ws")
	reqT(t, os.MkdirAll(root, 0o755) == nil, "mkdir ws")
	root, err := filepath.EvalSymlinks(root)
	reqT(t, err == nil, "eval ws")

	writeTreeFiles(t, root, map[string]string{
		".argocd-ls.yaml":                                   cfgWithRepos,
		"multi.yaml":                                        multiApp,
		"single.yaml":                                       singleApp,
		"chart/Chart.yaml":                                  "apiVersion: v2\nname: demo\nversion: 0.1.0\n",
		"chart/templates/app.yaml":                          helmApp,
		"chart/templates/appset.yaml":                       helmAppSet,
		"repos/values/apps/payments/values-prod.yaml":       "env: prod\n",
		"repos/values/apps/payments/config.json":            "{}\n",
		"repos/apps/charts/payments/values-local.yaml":      "local: true\n",
		"repos/apps/charts/payments/configs/local.json":     "{}\n",
		"repos/apps/charts/payments/sub/placeholder.yaml":   "a: 1\n",
	})
	if runtime.GOOS != "windows" {
		_ = os.Symlink(outsideFile, filepath.Join(root, "repos", "apps", "charts", "payments", "escape-link.yaml"))
	}

	state := newWorkspaceIndex()
	t.Cleanup(state.close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	multiPath := filepath.Join(root, "multi.yaml")
	singlePath := filepath.Join(root, "single.yaml")
	helmPath := filepath.Join(root, "chart", "templates", "app.yaml")
	helmAppSetPath := filepath.Join(root, "chart", "templates", "appset.yaml")
	valuesProdURI := workspace.FileURI(filepath.Join(root, "repos", "values", "apps", "payments", "values-prod.yaml"))
	valuesCfgURI := workspace.FileURI(filepath.Join(root, "repos", "values", "apps", "payments", "config.json"))
	localValuesURI := workspace.FileURI(filepath.Join(root, "repos", "apps", "charts", "payments", "values-local.yaml"))
	localCfgURI := workspace.FileURI(filepath.Join(root, "repos", "apps", "charts", "payments", "configs", "local.json"))

	buffers := map[string]buffer{}
	openBuf(t, state, buffers, multiPath, multiApp, 1)
	openBuf(t, state, buffers, singlePath, singleApp, 1)
	openBuf(t, state, buffers, helmPath, helmApp, 1)
	openBuf(t, state, buffers, helmAppSetPath, helmAppSet, 1)
	latest := drainIndexBufs(t, ctx, state, root, buffers, workspaceEvents{})

	wantRefStart := posOf(t, multiApp, "ref: values", len("ref: "))
	wantRefEnd := posOf(t, multiApp, "ref: values", len("ref: values"))
	wantRefLoc := analysis.Location{URI: workspace.FileURI(multiPath), Range: analysis.Range{Start: wantRefStart, End: wantRefEnd}}

	// Multi-source $values prefix -> ref: values.
	locs, _ := runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, multiPath, posOf(t, multiApp, "$values/apps/payments/values-prod.yaml", 3))
	reqT(t, len(locs) == 1 && locs[0] == wantRefLoc, "multi prefix got %+v", locs)

	// Multi-source /subpath -> local values-prod.yaml (0:0..0:0).
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, multiPath, posOf(t, multiApp, "$values/apps/payments/values-prod.yaml", len("$values/")+4))
	reqT(t, len(locs) == 1 && locs[0] == (analysis.Location{URI: valuesProdURI}), "multi subpath got %+v", locs)

	// Multi-source fileParameters[].path /subpath -> local config.json (0:0..0:0).
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, multiPath, posOf(t, multiApp, "$values/apps/payments/config.json", len("$values/")+4))
	reqT(t, len(locs) == 1 && locs[0] == (analysis.Location{URI: valuesCfgURI}), "multi fileParam subpath got %+v", locs)

	// Missing local file on /subpath -> falls back to ref: values.
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, multiPath, posOf(t, multiApp, "$values/apps/payments/missing.yaml", len("$values/")+4))
	reqT(t, len(locs) == 1 && locs[0] == wantRefLoc, "missing file fallback got %+v", locs)

	// Multi-source non-$ relative valueFile & fileParameter -> local file.
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, multiPath, posOf(t, multiApp, "values-local.yaml", 3))
	reqT(t, len(locs) == 1 && locs[0] == (analysis.Location{URI: localValuesURI}), "multi rel valueFile got %+v", locs)
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, multiPath, posOf(t, multiApp, "configs/local.json", 3))
	reqT(t, len(locs) == 1 && locs[0] == (analysis.Location{URI: localCfgURI}), "multi rel fileParam got %+v", locs)

	// Single-source valueFile & fileParameter -> local file.
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, singlePath, posOf(t, singleApp, "values-local.yaml", 3))
	reqT(t, len(locs) == 1 && locs[0] == (analysis.Location{URI: localValuesURI}), "single valueFile got %+v", locs)
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, singlePath, posOf(t, singleApp, "configs/local.json", 3))
	reqT(t, len(locs) == 1 && locs[0] == (analysis.Location{URI: localCfgURI}), "single fileParam got %+v", locs)

	// Unsafe single-source paths (URL, .., symlink escape, directory) -> empty.
	for _, bad := range []string{"https://example.org/remote.yaml", "../../../outside.yaml", "escape-link.yaml", "sub"} {
		locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, singlePath, posOf(t, singleApp, bad, 1))
		reqT(t, len(locs) == 0, "single unsafe %q must return empty, got %+v", bad, locs)
	}

	// Unrendered Helm template with static valueFile matching repositories -> local file.
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, helmPath, posOf(t, helmApp, "values-local.yaml", 3))
	reqT(t, len(locs) == 1 && locs[0] == (analysis.Location{URI: localValuesURI}), "helm valueFile got %+v", locs)

	// Unrendered Helm ApplicationSet template: $values prefix -> ref, /subpath -> local file, relative -> local file.
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, helmAppSetPath, posOf(t, helmAppSet, "$values/apps/payments/values-prod.yaml", 2))
	reqT(t, len(locs) == 1 && locs[0].URI == workspace.FileURI(helmAppSetPath) && locs[0].Range.Start == posOf(t, helmAppSet, "ref: values", len("ref: ")), "helm appset prefix got %+v", locs)
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, helmAppSetPath, posOf(t, helmAppSet, "$values/apps/payments/values-prod.yaml", len("$values/")+4))
	reqT(t, len(locs) == 1 && locs[0] == (analysis.Location{URI: valuesProdURI}), "helm appset subpath got %+v", locs)
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, helmAppSetPath, posOf(t, helmAppSet, "$values/apps/payments/config.json", len("$values/")+4))
	reqT(t, len(locs) == 1 && locs[0] == (analysis.Location{URI: valuesCfgURI}), "helm appset fileParam got %+v", locs)
	locs, _ = runDefinitionQuery(t, ctx, state, latest, completed{}, buffers, root, helmAppSetPath, posOf(t, helmAppSet, "values-local.yaml", 3))
	reqT(t, len(locs) == 1 && locs[0] == (analysis.Location{URI: localValuesURI}), "helm appset rel valueFile got %+v", locs)

	// Without repositories configured: single-source returns empty; multi-source /subpath falls back to ref: values.
	noRepoRoot, err := filepath.EvalSymlinks(t.TempDir())
	reqT(t, err == nil, "eval no-repo tempdir")
	writeTreeFiles(t, noRepoRoot, map[string]string{
		".argocd-ls.yaml": testCfg,
		"single.yaml":     singleApp,
		"multi.yaml":      multiApp,
	})
	noRepoState := newWorkspaceIndex()
	t.Cleanup(noRepoState.close)
	noRepoSingle := filepath.Join(noRepoRoot, "single.yaml")
	noRepoMulti := filepath.Join(noRepoRoot, "multi.yaml")
	noRepoBufs := map[string]buffer{}
	openBuf(t, noRepoState, noRepoBufs, noRepoSingle, singleApp, 1)
	openBuf(t, noRepoState, noRepoBufs, noRepoMulti, multiApp, 1)
	noRepoLatest, _, _ := finishIndexBufs(t, ctx, noRepoState, noRepoRoot, noRepoBufs, workspaceEvents{})
	locs, _ = runDefinitionQuery(t, ctx, noRepoState, noRepoLatest, completed{}, noRepoBufs, noRepoRoot, noRepoSingle, posOf(t, singleApp, "values-local.yaml", 3))
	reqT(t, len(locs) == 0, "single-source without repos must return empty, got %+v", locs)
	locs, _ = runDefinitionQuery(t, ctx, noRepoState, noRepoLatest, completed{}, noRepoBufs, noRepoRoot, noRepoMulti, posOf(t, multiApp, "$values/apps/payments/values-prod.yaml", len("$values/")+4))
	reqT(t, len(locs) == 1 && locs[0].URI == workspace.FileURI(noRepoMulti) && locs[0].Range.Start == wantRefStart, "multi-source without repos must fall back to ref, got %+v", locs)
}

func TestDefinitionPerformanceGuardrailsWorktrace(t *testing.T) {
	const appTpl = `apiVersion: argoproj.io/v1alpha1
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
          - $values/apps/payments/values-prod.yaml
  destination: {server: https://kubernetes.default.svc, namespace: default}
`
	const projTpl = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: team
  namespace: argocd
spec:
  description: {{ .Values.description | quote }}
`
	const rangeTpl = `{{- range .Values.apps }}
apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: {{ .name }}
spec: {}
{{- end }}
`
	const wrongNsProj = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: team
  namespace: other
spec:
  description: {{ .Values.description | quote }}
`
	const cmTpl = `apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-cm-%02d
data:
  key: {{ .Values.v | default "x" }}
`
	const plainApp = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: plain-app
spec:
  project: default
  sources:
    - repoURL: https://example.org/values
      targetRevision: main
      ref: values
    - repoURL: https://example.org/chart
      helm:
        valueFiles:
          - $values/apps/payments/values-prod.yaml
  destination: {server: https://kubernetes.default.svc, namespace: default}
`

	// 1. Chart AppProject scan: zero extra reads when cursor is off spec.project;
	// zero YAML parses on non-AppProject templates when cursor is on spec.project.
	t.Run("chart-scan-zero-parse-prescreen", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		reqT(t, err == nil, "eval tempdir")
		files := map[string]string{
			".argocd-ls.yaml":              testCfg,
			"chart/Chart.yaml":             "apiVersion: v2\nname: demo\nversion: 0.1.0\n",
			"chart/templates/_helpers.tpl": "{{- define \"demo.x\" -}}x{{- end -}}\n",
			"chart/templates/app.yaml":     appTpl,
			"chart/templates/project.yaml": projTpl,
		}
		for i := range 15 {
			files[fmt.Sprintf("chart/templates/cm-%02d.yaml", i)] = fmt.Sprintf(cmTpl, i)
		}
		writeTreeFiles(t, root, files)
		state := newWorkspaceIndex()
		t.Cleanup(state.close)
		baseCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)

		appPath := filepath.Join(root, "chart", "templates", "app.yaml")
		projPath := filepath.Join(root, "chart", "templates", "project.yaml")
		buffers := map[string]buffer{}
		openBuf(t, state, buffers, appPath, appTpl, 1)
		latest := drainIndexBufs(t, baseCtx, state, root, buffers, workspaceEvents{})

		// Off spec.project (cursor on repoURL): ZERO disk reads, ZERO chart scan, ONLY 1 parse (app.yaml).
		var offBuf bytes.Buffer
		offCtx, offRec := wt.New(baseCtx, &offBuf, 1, "test", "textDocument/definition", nil, time.Now())
		offRec.Start()
		locs, _ := runDefinitionQuery(t, offCtx, state, latest, completed{}, buffers, root, appPath, posOf(t, appTpl, "https://example.org/chart", 4))
		offRec.Finish()
		offRec.Complete("finished")
		offMetrics := parseWorkMetrics(t, offBuf.String())
		reqT(t, len(locs) == 0 && offMetrics["readAttempts"] == 0 && offMetrics["readFiles"] == 0 && offMetrics["chartProjectScanFiles"] == 0 && offMetrics["helmParseCalls"] == 1, "off-project worktrace mismatch: %+v", offMetrics)

		// On spec.project: _helpers.tpl skipped, 15 ConfigMaps pre-screened without YAML parsing.
		var onBuf bytes.Buffer
		onCtx, onRec := wt.New(baseCtx, &onBuf, 2, "test", "textDocument/definition", nil, time.Now())
		onRec.Start()
		locs, _ = runDefinitionQuery(t, onCtx, state, latest, completed{}, buffers, root, appPath, posOf(t, appTpl, "project: team", len("project: ")))
		onRec.Finish()
		onRec.Complete("finished")
		onMetrics := parseWorkMetrics(t, onBuf.String())
		reqT(t, len(locs) == 1 && locs[0].URI == workspace.FileURI(projPath), "expected chart project hit, got %+v", locs)
		reqT(t, onMetrics["chartProjectScanFiles"] == 16 && onMetrics["chartProjectScanHits"] == 1 && onMetrics["helmParseCalls"] == 2 && onMetrics["projectionCalls"] == 2, "on-project worktrace violated zero-parse pre-screen: %+v", onMetrics)

		// Non-definition requests (hover, completion) on the chart template trigger zero chart scan and zero local value lookups.
		for _, method := range []string{"textDocument/hover", "textDocument/completion"} {
			var ndBuf bytes.Buffer
			ndCtx, ndRec := wt.New(baseCtx, &ndBuf, 3, "test", method, nil, time.Now())
			ndRec.Start()
			params, _ := json.Marshal(M{"textDocument": M{"uri": workspace.FileURI(appPath)}, "position": posOf(t, appTpl, "project: team", len("project: "))})
			req := message{Method: method, Params: params}
			fresh := state.query(ndCtx, req, latest, completed{}, buffers, []string{root}, "", 1)
			reqT(t, fresh.err == nil, "%s query failed: %v", method, fresh.err)
			ndRec.Finish()
			ndRec.Complete("finished")
			ndMetrics := parseWorkMetrics(t, ndBuf.String())
			reqT(t, ndMetrics["readAttempts"] == 0 && ndMetrics["readFiles"] == 0 && ndMetrics["parseCalls"] == 0 && ndMetrics["chartProjectScanFiles"] == 0 && ndMetrics["localValueLookups"] == 0, "%s worktrace must do zero chart/value work: %+v", method, ndMetrics)
		}
	})

	// 2. Local values jump: zero disk reads and zero parses when repositories absent or present.
	t.Run("values-local-file-strict-O1", func(t *testing.T) {
		for _, withRepos := range []bool{false, true} {
			name := "without-repos"
			cfg := testCfg
			if withRepos {
				name = "with-repos"
				cfg = testCfg + "repositories:\n  - repoURL: https://example.org/values\n    targetRevision: main\n    path: repos/values\n"
			}
			t.Run(name, func(t *testing.T) {
				root, err := filepath.EvalSymlinks(t.TempDir())
				reqT(t, err == nil, "eval tempdir")
				files := map[string]string{
					".argocd-ls.yaml":                             cfg,
					"app.yaml":                                    plainApp,
					"repos/values/apps/payments/values-prod.yaml": "replicas: 3\n",
				}
				for i := range 30 {
					files[fmt.Sprintf("repos/values/apps/extra/file-%02d.yaml", i)] = fmt.Sprintf("k: %d\n", i)
				}
				writeTreeFiles(t, root, files)
				state := newWorkspaceIndex()
				t.Cleanup(state.close)
				baseCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				t.Cleanup(cancel)

				appPath := filepath.Join(root, "app.yaml")
				buffers := map[string]buffer{}
				openBuf(t, state, buffers, appPath, plainApp, 1)
				latest, _, _ := finishIndexBufs(t, baseCtx, state, root, buffers, workspaceEvents{})
				local := analyzeDocuments(baseCtx, 1, []string{root}, buffers, "", completed{}, "")

				// Cursor on $values prefix: ZERO disk reads, ZERO localValueLookups.
				var preBuf bytes.Buffer
				preCtx, preRec := wt.New(baseCtx, &preBuf, 1, "test", "textDocument/definition", nil, time.Now())
				preRec.Start()
				locs, _ := runDefinitionQuery(t, preCtx, state, latest, local, buffers, root, appPath, posOf(t, plainApp, "$values/apps", 2))
				preRec.Finish()
				preRec.Complete("finished")
				preMetrics := parseWorkMetrics(t, preBuf.String())
				reqT(t, len(locs) == 1 && locs[0].URI == workspace.FileURI(appPath), "prefix got %+v", locs)
				reqT(t, preMetrics["readAttempts"] == 0 && preMetrics["readFiles"] == 0 && preMetrics["parseCalls"] == 0 && preMetrics["localValueLookups"] == 0, "prefix worktrace: %+v", preMetrics)

				// Cursor on /apps/payments/values-prod.yaml:
				// NEVER reads or parses values-prod.yaml or the 30 repo files;
				// localValueLookups == 0 without repos, == 1 with repos.
				var subBuf bytes.Buffer
				subCtx, subRec := wt.New(baseCtx, &subBuf, 2, "test", "textDocument/definition", nil, time.Now())
				subRec.Start()
				locs, _ = runDefinitionQuery(t, subCtx, state, latest, local, buffers, root, appPath, posOf(t, plainApp, "$values/apps/payments/values-prod.yaml", len("$values/")+5))
				subRec.Finish()
				subRec.Complete("finished")
				subMetrics := parseWorkMetrics(t, subBuf.String())
				wantLookups := int64(0)
				wantURI := workspace.FileURI(appPath)
				if withRepos {
					wantLookups = 1
					wantURI = workspace.FileURI(filepath.Join(root, "repos", "values", "apps", "payments", "values-prod.yaml"))
				}
				reqT(t, len(locs) == 1 && locs[0].URI == wantURI, "subpath got %+v want %s", locs, wantURI)
				reqT(t, subMetrics["readAttempts"] == 0 && subMetrics["readFiles"] == 0 && subMetrics["parseCalls"] == 0 && subMetrics["projectionCalls"] == 0 && subMetrics["localValueLookups"] == wantLookups, "subpath worktrace: %+v", subMetrics)
			})
		}
	})
}

func TestLSPServerDefinitionEndToEndHelmAndLocalValues(t *testing.T) {
	const cfg = `schemaVersion: 1
targetVersion: "3.5.6"
controlPlaneNamespace: argocd
repositories:
  - repoURL: https://example.org/values
    targetRevision: main
    path: repos/values
`
	const appTpl = `apiVersion: argoproj.io/v1alpha1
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
      targetRevision: {{ .Values.rev | default "main" }}
      helm:
        valueFiles:
          - $values/apps/payments/values-prod.yaml
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`
	const projTpl = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: team
  namespace: argocd
spec:
  description: {{ .Values.desc | quote }}
`
	const badTpl = `{{- if .Values.enabled }}
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: bad
spec:
  project: team
{{- end }}
`
	const dynProjTpl = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: {{ .Release.Name | quote }}
spec:
  project: {{ .Values.project }}
`

	root, err := filepath.EvalSymlinks(t.TempDir())
	reqT(t, err == nil, "eval tempdir")
	writeTreeFiles(t, root, map[string]string{
		".argocd-ls.yaml":                             cfg,
		"chart/Chart.yaml":                            "apiVersion: v2\nname: demo\nversion: 0.1.0\n",
		"chart/templates/_helpers.tpl":                "{{- define \"demo.x\" -}}x{{- end -}}\n",
		"chart/templates/app.yaml":                    appTpl,
		"chart/templates/project.yaml":                projTpl,
		"chart/templates/bad.yaml":                    badTpl,
		"chart/templates/dyn-proj.yaml":               dynProjTpl,
		"repos/values/apps/payments/values-prod.yaml": "replicas: 2\n",
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var errBuf bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- RunWithOptions(inR, outW, &errBuf, Options{})
		_ = outW.Close()
	}()
	defer func() {
		_ = inW.Close()
		_ = outR.Close()
	}()

	send := func(payload any) {
		t.Helper()
		_, wErr := inW.Write(frameLSP(t, payload))
		reqT(t, wErr == nil, "write lsp: %v", wErr)
	}
	reader := bufio.NewReader(outR)
	waitResp := func(wantID string) (M, []M) {
		t.Helper()
		var diags []M
		for {
			m, rErr := readMessage(reader)
			reqT(t, rErr == nil, "read lsp: %v", rErr)
			if m.Method == "textDocument/publishDiagnostics" {
				var p M
				_ = json.Unmarshal(m.Params, &p)
				diags = append(diags, p)
				continue
			}
			if string(m.ID) == wantID {
				var env M
				b, _ := json.Marshal(m)
				_ = json.Unmarshal(b, &env)
				return env, diags
			}
		}
	}

	appPath := filepath.Join(root, "chart", "templates", "app.yaml")
	projPath := filepath.Join(root, "chart", "templates", "project.yaml")
	badPath := filepath.Join(root, "chart", "templates", "bad.yaml")
	dynPath := filepath.Join(root, "chart", "templates", "dyn-proj.yaml")
	valuesProdURI := workspace.FileURI(filepath.Join(root, "repos", "values", "apps", "payments", "values-prod.yaml"))

	send(M{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": M{"rootUri": workspace.FileURI(root)}})
	_, _ = waitResp("1")
	send(M{"jsonrpc": "2.0", "method": "initialized", "params": M{}})

	// Open templates and wait for workspace diagnostics: only HELM_UNRENDERED, no false errors.
	for _, item := range []struct{ path, text string }{
		{appPath, appTpl},
		{badPath, badTpl},
		{dynPath, dynProjTpl},
	} {
		send(M{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": M{
			"textDocument": M{"uri": workspace.FileURI(item.path), "languageId": "yaml", "version": 1, "text": item.text},
		}})
	}
	wantDiagURIs := map[string]bool{
		workspace.FileURI(appPath): true,
		workspace.FileURI(badPath): true,
		workspace.FileURI(dynPath): true,
	}
	seenWorkspace := map[string][]analysis.Diagnostic{}
	for len(seenWorkspace) < len(wantDiagURIs) {
		m, rErr := readMessage(reader)
		reqT(t, rErr == nil, "read diag: %v", rErr)
		if m.Method != "textDocument/publishDiagnostics" {
			continue
		}
		var p publishDiagnosticsParams
		reqT(t, json.Unmarshal(m.Params, &p) == nil, "unmarshal diag")
		if p.AnalysisScope == "workspace" && wantDiagURIs[p.URI] {
			seenWorkspace[p.URI] = p.Diagnostics
		}
	}
	for u := range wantDiagURIs {
		ds := seenWorkspace[u]
		reqT(t, len(ds) == 1 && ds[0].Code == "HELM_UNRENDERED", "unexpected diagnostics for %s: %+v", u, ds)
	}
	appDiags := seenWorkspace[workspace.FileURI(appPath)]

	sendDef := func(id int, path string, pos analysis.Position) []analysis.Location {
		t.Helper()
		send(M{"jsonrpc": "2.0", "id": id, "method": "textDocument/definition", "params": M{
			"textDocument": M{"uri": workspace.FileURI(path)},
			"position":     pos,
		}})
		for {
			length := -1
			for {
				line, rErr := reader.ReadString('\n')
				reqT(t, rErr == nil, "read header: %v", rErr)
				trimmed := strings.TrimSpace(line)
				if trimmed == "" {
					break
				}
				if v, ok := strings.CutPrefix(trimmed, "Content-Length:"); ok {
					_, _ = fmt.Sscanf(strings.TrimSpace(v), "%d", &length)
				}
			}
			body := make([]byte, length)
			_, rErr := io.ReadFull(reader, body)
			reqT(t, rErr == nil, "read body: %v", rErr)
			var env struct {
				ID     json.RawMessage     `json:"id"`
				Result []analysis.Location `json:"result"`
				Error  *rpcErrorPayload    `json:"error"`
			}
			reqT(t, json.Unmarshal(body, &env) == nil, "unmarshal resp: %s", string(body))
			if string(env.ID) != fmt.Sprint(id) {
				continue
			}
			reqT(t, env.Error == nil, "def %d error: %+v", id, env.Error)
			return env.Result
		}
	}

	// 1. spec.project -> chart/templates/project.yaml
	resProj := sendDef(10, appPath, posOf(t, appTpl, "project: team", len("project: ")))
	reqT(t, len(resProj) == 1 && resProj[0].URI == workspace.FileURI(projPath) && resProj[0].Range.Start == posOf(t, projTpl, "name: team", len("name: ")), "e2e project def: %+v", resProj)

	// 2. $values prefix -> same-file ref: values
	resRef := sendDef(11, appPath, posOf(t, appTpl, "$values/apps", 2))
	reqT(t, len(resRef) == 1 && resRef[0].URI == workspace.FileURI(appPath) && resRef[0].Range.Start == posOf(t, appTpl, "ref: values", len("ref: ")), "e2e ref def: %+v", resRef)

	// 3. /apps/payments/values-prod.yaml -> local values file
	resVal := sendDef(12, appPath, posOf(t, appTpl, "$values/apps/payments/values-prod.yaml", len("$values/")+6))
	reqT(t, len(resVal) == 1 && resVal[0] == (analysis.Location{URI: valuesProdURI}), "e2e local values def: %+v", resVal)

	// 4. Conservative refusals: if/range template and dynamic spec.project return empty.
	resBad := sendDef(13, badPath, posOf(t, badTpl, "project: team", len("project: ")))
	reqT(t, len(resBad) == 0, "if-gated template must return empty: %+v", resBad)
	resDyn := sendDef(14, dynPath, posOf(t, dynProjTpl, "{{ .Values.project }}", 4))
	reqT(t, len(resDyn) == 0, "dynamic spec.project must return empty: %+v", resDyn)

	// Verify HelmSourceOwned was not broken for if-gated template.
	reqT(t, slices.ContainsFunc(appDiags, func(d analysis.Diagnostic) bool { return d.Code == "HELM_UNRENDERED" }), "HELM_UNRENDERED missing")

	send(M{"jsonrpc": "2.0", "id": 99, "method": "shutdown"})
	_, _ = waitResp("99")
	send(M{"jsonrpc": "2.0", "method": "exit"})
	select {
	case code := <-done:
		reqT(t, code == 0, "server exit code %d, stderr=%s", code, errBuf.String())
	case <-time.After(5 * time.Second):
		t.Fatal("server did not shut down cleanly")
	}
}
