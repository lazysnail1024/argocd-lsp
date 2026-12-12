package cli

import (
	"os"
	"path/filepath"
	"testing"
)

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
