package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
)

type cliHookContext struct {
	context.Context
	mu   sync.Mutex
	hook func()
}

func (c *cliHookContext) Err() error {
	c.mu.Lock()
	h := c.hook
	c.mu.Unlock()
	if h != nil {
		h()
	}
	return c.Context.Err()
}

// TestFormalRenderWorkflowRegression enforces the invariants proved by
// formal/tla/RenderWorkflow.tla:
//   - F-12a: openCustomRenderOutput acquires an exclusive .argocd-render.lock
//            so concurrent render-check runs cannot share and tear the same
//            custom --output directory, and releases it cleanly on close().
//   - F-12b: customRenderOutput.write uses atomic Link for fresh artifacts and
//            verifyArtifact detects any external content tampering.
func TestFormalRenderWorkflowRegression(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "custom-out")
	chartDir := filepath.Join(t.TempDir(), "chart")
	if err := os.MkdirAll(chartDir, 0755); err != nil {
		t.Fatal(err)
	}

	first, err := openCustomRenderOutput(outDir, chartDir)
	if err != nil {
		t.Fatalf("first openCustomRenderOutput: %v", err)
	}

	// Second concurrent open on the same custom output directory must fail fast.
	if second, err := openCustomRenderOutput(outDir, chartDir); err == nil {
		_ = second.close()
		t.Fatalf("F-12a regression: concurrent openCustomRenderOutput succeeded on locked directory")
	}

	// Write generated.yaml and verify content matches.
	payload := []byte("apiVersion: argoproj.io/v1alpha1\nkind: Application\n")
	if err := first.write("generated.yaml", payload); err != nil {
		_ = first.close()
		t.Fatalf("write generated.yaml: %v", err)
	}
	if err := first.verifyArtifact("generated.yaml", payload); err != nil {
		_ = first.close()
		t.Fatalf("verifyArtifact on intact file failed: %v", err)
	}

	// Simulate external overwrite of generated.yaml: verifyArtifact must detect tampering!
	if err := os.WriteFile(filepath.Join(outDir, "generated.yaml"), []byte("tampered: true\n"), 0644); err != nil {
		_ = first.close()
		t.Fatal(err)
	}
	if err := first.verifyArtifact("generated.yaml", payload); err == nil {
		_ = first.close()
		t.Fatalf("F-12b regression: verifyArtifact failed to detect external overwrite of generated.yaml")
	}

	if err := first.close(); err != nil {
		t.Fatalf("first close: %v", err)
	}

	// Sequential reuse of the same directory after close() must succeed.
	reused, err := openCustomRenderOutput(outDir, chartDir)
	if err != nil {
		t.Fatalf("sequential openCustomRenderOutput after close failed: %v", err)
	}
	defer func() { _ = reused.close() }()
	if err := reused.write("generated.yaml", payload); err != nil {
		t.Fatalf("sequential overwrite of generated.yaml failed: %v", err)
	}
}

// TestAudit4CustomOutputNoTornCleanReport reproduces Defect 4:
// executeRender used to call persist(rep) with a clean report.json BEFORE running
// checkUnchanged and custom.verifyArtifact("generated.yaml", rendered), leaving a
// torn clean report.json alongside a tampered generated.yaml if the later overwrite failed.
func TestAudit4CustomOutputNoTornCleanReport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake helm requires POSIX /bin/sh")
	}
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	chartDir := filepath.Join(realRoot, "charts", "demo")
	tplDir := filepath.Join(chartDir, "templates")
	if err := os.MkdirAll(tplDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("apiVersion: v2\nname: demo\nversion: 0.1.0\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chartDir, "values.yaml"), []byte("project: default\n"), 0644); err != nil {
		t.Fatal(err)
	}
	tplFile := filepath.Join(tplDir, "app.yaml")
	if err := os.WriteFile(tplFile, []byte("apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Release.Name }}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	helmPath := filepath.Join(t.TempDir(), "fake-helm")
	helmScript := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then\n  echo \"v3.16.0\"\n  exit 0\nfi\ncat <<'EOF'\napiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: demo\n  namespace: argocd\nspec:\n  project: default\n  source:\n    repoURL: https://example.com/repo.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\nEOF\n"
	if err := os.WriteFile(helmPath, []byte(helmScript), 0755); err != nil {
		t.Fatal(err)
	}

	req, err := workspace.ResolveRenderRequest(context.Background(), workspace.RenderOptions{
		Root:  realRoot,
		File:  tplFile,
		Roots: []string{realRoot},
	})
	if err != nil {
		t.Fatalf("ResolveRenderRequest: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "custom-out")
	genPath := filepath.Join(outDir, "generated.yaml")
	repPath := filepath.Join(outDir, "report.json")
	lockPath := filepath.Join(outDir, customRenderLockName)

	tampered := false
	sawCleanReportWhileTampered := false
	hCtx := &cliHookContext{Context: context.Background()}
	hCtx.hook = func() {
		if !tampered {
			if _, err := os.Stat(genPath); err == nil {
				tampered = true
				_ = os.WriteFile(genPath, []byte("tampered: true\n"), 0644)
			}
			return
		}
		if raw, err := os.ReadFile(repPath); err == nil {
			var r report
			if json.Unmarshal(raw, &r) == nil && len(r.ConfigurationErrors) == 0 && r.AnalysisComplete {
				sawCleanReportWhileTampered = true
				// Simulate lock loss / failed second persist so any premature clean report stays on disk.
				_ = os.Remove(lockPath)
			}
		}
	}

	_, exitCode, runErr := executeRender(hCtx, req, helmPath, outDir, false)
	if runErr != nil {
		t.Fatalf("executeRender returned unexpected hard error: %v", runErr)
	}
	if !tampered {
		t.Fatalf("test harness did not observe generated.yaml to tamper it")
	}
	if exitCode == 0 {
		t.Fatalf("expected non-zero exit code after generated.yaml tampering, got 0")
	}
	if sawCleanReportWhileTampered {
		t.Fatalf("Defect 4 regression: clean report.json was persisted to custom --output BEFORE verifyArtifact detected tampered generated.yaml")
	}
	if raw, err := os.ReadFile(repPath); err == nil {
		var diskRep report
		if err := json.Unmarshal(raw, &diskRep); err != nil {
			t.Fatalf("unmarshal report.json: %v", err)
		}
		if len(diskRep.ConfigurationErrors) == 0 && diskRep.AnalysisComplete {
			t.Fatalf("Defect 4 regression: custom --output left clean report.json on disk paired with tampered generated.yaml")
		}
	}
}

// TestCLIExitProtocolMatrix directly verifies CLI exit codes (0/1/2/3) and
// AnalysisComplete invariants across check and render failure paths
// (replaces tautological CLIExitProtocol.tla).
func TestCLIExitProtocolMatrix(t *testing.T) {
	cleanYAML := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: clean\n  namespace: argocd\nspec:\n  project: default\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n"
	sev1YAML := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: bad\n  namespace: argocd\nspec:\n  project: default\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    name: in-cluster\n    namespace: default\n"
	sev2YAML := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: warn\n  namespace: argocd\nspec:\n  project: default\n  source:\n    repoURL: https://example.com/r.git\n    path: apps\n  sources:\n    - repoURL: https://example.com/r.git\n      path: apps\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n"

	makeWorkspace := func(t *testing.T, cfg, app string) string {
		t.Helper()
		dir := t.TempDir()
		if cfg != "" {
			if err := os.WriteFile(filepath.Join(dir, ".argocd-ls.yaml"), []byte(cfg), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if app != "" {
			if err := os.WriteFile(filepath.Join(dir, "app.yaml"), []byte(app), 0644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	// Exit 0: complete and clean.
	t.Run("Exit0_CompleteClean", func(t *testing.T) {
		dir := makeWorkspace(t, "", cleanYAML)
		rep, code := checkReportContextWithBuffers(context.Background(), dir, "", "", "3.5.0", false, Options{}, nil)
		if code != 0 || !rep.AnalysisComplete {
			t.Fatalf("expected exit 0 with AnalysisComplete=true, got code=%d complete=%t cfgErr=%v diags=%v", code, rep.AnalysisComplete, rep.ConfigurationErrors, rep.Diagnostics)
		}
	})

	// Exit 1: complete with severity-1 finding.
	t.Run("Exit1_CompleteSev1", func(t *testing.T) {
		dir := makeWorkspace(t, "", sev1YAML)
		rep, code := checkReportContextWithBuffers(context.Background(), dir, "", "", "3.5.0", false, Options{}, nil)
		if code != 1 || !rep.AnalysisComplete {
			t.Fatalf("expected exit 1 with AnalysisComplete=true, got code=%d complete=%t", code, rep.AnalysisComplete)
		}
	})

	// Exit 0 vs 1 for severity-2 warning depending on warningsAsErrors.
	t.Run("Exit0vs1_WarningsAsErrors", func(t *testing.T) {
		dir := makeWorkspace(t, "schemaVersion: 2\ncontrolPlaneNamespace: argocd\nreferencePolicy: open\n", sev2YAML)
		repNoWarnErr, code0 := checkReportContextWithBuffers(context.Background(), dir, "", "", "3.5.0", false, Options{}, nil)
		repWarnErr, code1 := checkReportContextWithBuffers(context.Background(), dir, "", "", "3.5.0", true, Options{}, nil)
		hasSev2 := false
		for _, d := range repNoWarnErr.Diagnostics {
			if d.Severity == 2 {
				hasSev2 = true
			}
		}
		if !hasSev2 {
			t.Fatalf("expected severity-2 warning in test fixture, got diags=%v", repNoWarnErr.Diagnostics)
		}
		if code0 != 0 || !repNoWarnErr.AnalysisComplete {
			t.Fatalf("expected exit 0 with warningsAsErrors=false, got code=%d complete=%t", code0, repNoWarnErr.AnalysisComplete)
		}
		if code1 != 1 || !repWarnErr.AnalysisComplete {
			t.Fatalf("expected exit 1 with warningsAsErrors=true, got code=%d complete=%t", code1, repWarnErr.AnalysisComplete)
		}
	})

	// Exit 2: incomplete / broken config without context cancellation.
	t.Run("Exit2_IncompleteConfigError", func(t *testing.T) {
		dir := makeWorkspace(t, "schemaVersion: 999\n", cleanYAML)
		rep, code := checkReportContextWithBuffers(context.Background(), dir, "", "", "3.5.0", false, Options{}, nil)
		if code != 2 || rep.AnalysisComplete {
			t.Fatalf("expected exit 2 with AnalysisComplete=false, got code=%d complete=%t", code, rep.AnalysisComplete)
		}
	})

	// Exit 3: context canceled or deadline exceeded (both check and renderFailureReport).
	t.Run("Exit3_ContextCanceledAndDeadline", func(t *testing.T) {
		dir := makeWorkspace(t, "", cleanYAML)
		cCtx, cancel := context.WithCancel(context.Background())
		cancel()
		repC, codeC := checkReportContextWithBuffers(cCtx, dir, "", "", "3.5.0", false, Options{}, nil)
		if codeC != 3 || repC.AnalysisComplete {
			t.Fatalf("expected exit 3 on canceled ctx, got code=%d complete=%t", codeC, repC.AnalysisComplete)
		}
		dCtx, dCancel := context.WithDeadline(context.Background(), timeNowPast())
		defer dCancel()
		repD, codeD := checkReportContextWithBuffers(dCtx, dir, "", "", "3.5.0", false, Options{}, nil)
		if codeD != 3 || repD.AnalysisComplete {
			t.Fatalf("expected exit 3 on deadline ctx, got code=%d complete=%t", codeD, repD.AnalysisComplete)
		}
		rRepC, rCodeC := renderFailureReport(cCtx, context.Canceled, nil, "helm-generated")
		if rCodeC != 3 || rRepC.AnalysisComplete {
			t.Fatalf("expected renderFailureReport exit 3 on canceled ctx, got code=%d complete=%t", rCodeC, rRepC.AnalysisComplete)
		}
		rRepD, rCodeD := renderFailureReport(dCtx, context.DeadlineExceeded, nil, "helm-generated")
		if rCodeD != 3 || rRepD.AnalysisComplete {
			t.Fatalf("expected renderFailureReport exit 3 on deadline ctx, got code=%d complete=%t", rCodeD, rRepD.AnalysisComplete)
		}
	})
}

func timeNowPast() (t0 time.Time) {
	return time.Now().Add(-time.Second)
}
