package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
