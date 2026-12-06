package workspace

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCatalogResolveLocalFileBoundariesAndO1(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "ws")
	outside := filepath.Join(parent, "outside.yaml")
	if err := os.MkdirAll(filepath.Join(root, "repos", "values", "apps", "payments"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "repos", "values", "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("secret: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ws-secret.yaml"), []byte("ws: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prodFile := filepath.Join(root, "repos", "values", "apps", "payments", "values-prod.yaml")
	commonFile := filepath.Join(root, "repos", "values", "shared", "common.yaml")
	if err := os.WriteFile(prodFile, []byte("replicas: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(commonFile, []byte("common: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := `schemaVersion: 1
targetVersion: "3.5.6"
repositories:
  - repoURL: https://example.org/values
    targetRevision: main
    path: repos/values
`
	if err := os.WriteFile(filepath.Join(root, ".argocd-ls.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	cat, err := Prepare(ctx, root, "", nil, []string{root})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	realProd, err := filepath.EvalSymlinks(prodFile)
	if err != nil {
		t.Fatal(err)
	}
	realCommon, err := filepath.EvalSymlinks(commonFile)
	if err != nil {
		t.Fatal(err)
	}

	// Direct $ref subpath resolution (sourcePath == "").
	got, ok := cat.ResolveLocalFile(ctx, "https://example.org/values", "main", "", "apps/payments/values-prod.yaml")
	if !ok || got != FileURI(realProd) {
		t.Fatalf("ResolveLocalFile($ref) = (%q, %v), want (%q, true)", got, ok, FileURI(realProd))
	}

	// Single-source resolution (sourcePath + relPath).
	got, ok = cat.ResolveLocalFile(ctx, "https://example.org/values", "main", "apps/payments", "values-prod.yaml")
	if !ok || got != FileURI(realProd) {
		t.Fatalf("ResolveLocalFile(single) = (%q, %v), want (%q, true)", got, ok, FileURI(realProd))
	}

	// Relative .. staying within the mapped repository is allowed.
	got, ok = cat.ResolveLocalFile(ctx, "https://example.org/values", "main", "apps/payments", "../../shared/common.yaml")
	if !ok || got != FileURI(realCommon) {
		t.Fatalf("ResolveLocalFile(intra-repo ..) = (%q, %v), want (%q, true)", got, ok, FileURI(realCommon))
	}

	// Reject mismatches, missing files, directories, URLs, absolute paths, and traversals.
	rejectCases := []struct {
		name, repo, rev, srcPath, rel string
	}{
		{"wrong-url", "https://example.org/other", "main", "", "apps/payments/values-prod.yaml"},
		{"wrong-rev", "https://example.org/values", "dev", "", "apps/payments/values-prod.yaml"},
		{"missing-file", "https://example.org/values", "main", "", "apps/payments/missing.yaml"},
		{"directory-target", "https://example.org/values", "main", "", "apps/payments"},
		{"dot-directory", "https://example.org/values", "main", "apps/payments", "."},
		{"http-url", "https://example.org/values", "main", "apps/payments", "http://example.org/values.yaml"},
		{"https-url", "https://example.org/values", "main", "apps/payments", "https://example.org/values.yaml"},
		{"abs-path", "https://example.org/values", "main", "apps/payments", prodFile},
		{"template-expr", "https://example.org/values", "main", "apps/payments", "{{ .Values.file }}"},
		{"escape-to-ws-root", "https://example.org/values", "main", "", "../../ws-secret.yaml"},
		{"escape-outside-ws", "https://example.org/values", "main", "", "../../../outside.yaml"},
		{"escape-via-source-path", "https://example.org/values", "main", "../..", "ws-secret.yaml"},
		{"escape-via-rel-from-source", "https://example.org/values", "main", "apps/payments", "../../../../ws-secret.yaml"},
	}
	for _, tc := range rejectCases {
		if u, ok := cat.ResolveLocalFile(ctx, tc.repo, tc.rev, tc.srcPath, tc.rel); ok || u != "" {
			t.Errorf("%s: expected rejected, got (%q, %v)", tc.name, u, ok)
		}
	}

	// Symlink boundary checks (skip only if OS denies creating symlinks).
	if runtime.GOOS != "windows" {
		escapeOutside := filepath.Join(root, "repos", "values", "apps", "payments", "escape-outside.yaml")
		escapeWS := filepath.Join(root, "repos", "values", "apps", "payments", "escape-ws.yaml")
		insideLink := filepath.Join(root, "repos", "values", "apps", "payments", "inside-link.yaml")
		if err := os.Symlink(outside, escapeOutside); err == nil {
			if u, ok := cat.ResolveLocalFile(ctx, "https://example.org/values", "main", "apps/payments", "escape-outside.yaml"); ok || u != "" {
				t.Errorf("symlink escaping workspace root must be rejected, got (%q, %v)", u, ok)
			}
		}
		if err := os.Symlink(filepath.Join(root, "ws-secret.yaml"), escapeWS); err == nil {
			if u, ok := cat.ResolveLocalFile(ctx, "https://example.org/values", "main", "apps/payments", "escape-ws.yaml"); ok || u != "" {
				t.Errorf("symlink escaping mapped repo must be rejected, got (%q, %v)", u, ok)
			}
		}
		if err := os.Symlink(commonFile, insideLink); err == nil {
			if u, ok := cat.ResolveLocalFile(ctx, "https://example.org/values", "main", "apps/payments", "inside-link.yaml"); !ok || u != FileURI(realCommon) {
				t.Errorf("symlink staying inside mapped repo = (%q, %v), want (%q, true)", u, ok, FileURI(realCommon))
			}
		}
	}

	// Cancelled context returns immediately.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if u, ok := cat.ResolveLocalFile(cctx, "https://example.org/values", "main", "", "apps/payments/values-prod.yaml"); ok || u != "" {
		t.Errorf("cancelled ctx must return empty, got (%q, %v)", u, ok)
	}

	// Empty repositories returns immediately.
	emptyCat := &Catalog{Input: Input{Root: cat.Input.Root}}
	if u, ok := emptyCat.ResolveLocalFile(ctx, "https://example.org/values", "main", "", "apps/payments/values-prod.yaml"); ok || u != "" {
		t.Errorf("empty repositories must return empty, got (%q, %v)", u, ok)
	}
}

func TestFindChartTemplates(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	chartDir := filepath.Join(root, "charts", "demo")
	tplDir := filepath.Join(chartDir, "templates")
	subDir := filepath.Join(tplDir, "apps")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("apiVersion: v2\nname: demo\nversion: 0.1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	appFile := filepath.Join(subDir, "app.yaml")
	if err := os.WriteFile(appFile, []byte("kind: Application\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gotChart, gotTpl, ok := FindChartTemplates(root, appFile)
	if !ok || gotChart != chartDir || gotTpl != tplDir {
		t.Fatalf("FindChartTemplates(nested) = (%q, %q, %v), want (%q, %q, true)", gotChart, gotTpl, ok, chartDir, tplDir)
	}
	if _, _, ok := FindChartTemplates(root, filepath.Join(root, "apps", "plain.yaml")); ok {
		t.Fatal("non-chart file should not match FindChartTemplates")
	}
	// Workspace root set directly to templates/ must not inspect parent Chart.yaml outside root.
	if _, _, ok := FindChartTemplates(tplDir, appFile); ok {
		t.Fatal("Chart.yaml outside workspace root must not match FindChartTemplates")
	}
	if runtime.GOOS != "windows" {
		symChart := filepath.Join(root, "charts", "sym")
		if err := os.MkdirAll(symChart, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(symChart, "Chart.yaml"), []byte("apiVersion: v2\nname: sym\nversion: 0.1.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(tplDir, filepath.Join(symChart, "templates")); err == nil {
			if _, _, ok := FindChartTemplates(root, filepath.Join(symChart, "templates", "apps", "app.yaml")); ok {
				t.Fatal("symlinked templates dir must not match FindChartTemplates")
			}
		}
	}
}
