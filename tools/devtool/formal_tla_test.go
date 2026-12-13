package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
)

func TestFormalTLAFailsClosedOnBadJarChecksums(t *testing.T) {
	root := findRepoRoot("")
	tmp := t.TempDir()
	fakeTLA := filepath.Join(tmp, "tla2tools.jar")
	fakeComm := filepath.Join(tmp, "CommunityModules-deps.jar")
	if err := os.WriteFile(fakeTLA, []byte("not-a-valid-tla2tools-jar"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeComm, []byte("not-a-valid-community-jar"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := cmdFormalTLA([]string{"--root", root, "--jar", fakeTLA, "--community-jar", fakeComm})
	if err == nil {
		t.Fatal("expected cmdFormalTLA to fail closed on mismatched tla2tools.jar SHA-256")
	}
	if !strings.Contains(err.Error(), "tla2tools.jar SHA-256 mismatch") {
		t.Fatalf("expected tla2tools.jar SHA-256 mismatch error, got: %v", err)
	}
}

func TestFormalTLAFailsClosedOnBadCommunityJarChecksum(t *testing.T) {
	root := findRepoRoot("")
	tmp := t.TempDir()
	fakeTLABytes := []byte("valid-for-test-tla2tools-jar")
	fakeTLA := filepath.Join(tmp, "tla2tools.jar")
	fakeComm := filepath.Join(tmp, "CommunityModules-deps.jar")
	if err := os.WriteFile(fakeTLA, fakeTLABytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeComm, []byte("tampered-community-modules-jar"), 0o600); err != nil {
		t.Fatal(err)
	}
	origPinned := pinnedTLA2ToolsSHA256
	pinnedTLA2ToolsSHA256 = wt.SHA256Hex(fakeTLABytes)
	t.Cleanup(func() { pinnedTLA2ToolsSHA256 = origPinned })

	err := cmdFormalTLA([]string{"--root", root, "--jar", fakeTLA, "--community-jar", fakeComm})
	if err == nil {
		t.Fatal("expected cmdFormalTLA to fail closed on mismatched CommunityModules-deps.jar SHA-256")
	}
	if !strings.Contains(err.Error(), "CommunityModules-deps.jar SHA-256 mismatch") {
		t.Fatalf("expected CommunityModules-deps.jar SHA-256 mismatch error, got: %v", err)
	}
}

func TestParseTLCStates(t *testing.T) {
	t.Run("ValidOutput", func(t *testing.T) {
		out := "188940 states generated, 75854 distinct states found, 0 states left on queue."
		gen, dist, left, ok := parseTLCStates(out)
		if !ok || gen != 188940 || dist != 75854 || left != 0 {
			t.Fatalf("unexpected parse result: gen=%d dist=%d left=%d ok=%v", gen, dist, left, ok)
		}
	})
	t.Run("MissingSummaryLine", func(t *testing.T) {
		if _, _, _, ok := parseTLCStates("Model checking completed. No error has been found."); ok {
			t.Fatal("expected parseTLCStates to fail when state summary line is missing")
		}
	})
	t.Run("ZeroDistinctReported", func(t *testing.T) {
		gen, dist, left, ok := parseTLCStates("0 states generated, 0 distinct states found, 0 states left on queue.")
		if !ok || gen != 0 || dist != 0 || left != 0 {
			t.Fatalf("expected parsed zeros, got gen=%d dist=%d left=%d ok=%v", gen, dist, left, ok)
		}
	})
}

func TestExtractTLCWarnings(t *testing.T) {
	t.Run("CleanOutput", func(t *testing.T) {
		out := "Model checking completed. No error has been found.\n10 states generated, 5 distinct states found, 0 states left on queue.\n"
		if got := extractTLCWarnings(out); len(got) != 0 {
			t.Fatalf("expected no warnings, got %v", got)
		}
	})
	t.Run("DetectsTLCAndSANYWarnings", func(t *testing.T) {
		out := strings.Join([]string{
			"Warning: Temporal properties were checked under symmetry.",
			"*** Warnings: 1",
			"Model checking completed. No error has been found.",
		}, "\n")
		got := extractTLCWarnings(out)
		if len(got) != 2 {
			t.Fatalf("expected 2 warning lines, got %d: %v", len(got), got)
		}
	})
}
