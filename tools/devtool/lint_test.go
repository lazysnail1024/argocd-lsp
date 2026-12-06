package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLintRepo(t *testing.T) {
	root := findRepoRoot("")
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Skip("skipping lint-repo outside git checkout")
	}
	if err := cmdLintRepo([]string{"--root", root}); err != nil {
		t.Fatal(err)
	}
}
