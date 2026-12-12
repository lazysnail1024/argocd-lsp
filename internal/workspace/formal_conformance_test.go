package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFormalWorkspaceOwnerAndLoadRegression enforces invariants proved by
// formal/tla/WorkspaceConfig.tla and formal/tla/WorkspaceLoad.tla:
//   - Longest-prefix multi-root Owner determinism.
//   - F-10 (SerialParallelParity): parallel disk load (>= 4 files) returns the
//     exact same error code as serial execution (e.g. INPUT_INCOMPLETE on an
//     earlier unreadable file even when later files would exceed remaining budget).
func TestFormalWorkspaceOwnerAndLoadRegression(t *testing.T) {
	outer := filepath.Join(t.TempDir(), "outer")
	inner := filepath.Join(outer, "inner")
	file := filepath.Join(inner, "app.yaml")
	if Owner([]string{outer, inner}, file) != inner {
		t.Fatalf("outer-first Owner failed longest-prefix invariant")
	}
	if Owner([]string{inner, outer}, file) != inner {
		t.Fatalf("inner-first Owner failed longest-prefix invariant")
	}

	// Budget overflow parity for >= 4 disk files.
	root := t.TempDir()
	for _, name := range []string{"a.yaml", "b.yaml", "c.yaml", "d.yaml"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(strings.Repeat("x", 32)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	rem := 50
	_, err := LoadBuffers(context.Background(), root, "", nil, nil, nil, &rem)
	if err == nil {
		t.Fatalf("expected budget failure when 4x32B > 50B")
	}
	we, ok := err.(*Error)
	if !ok || we.Code != "INPUT_BUDGET_EXCEEDED" {
		t.Fatalf("expected INPUT_BUDGET_EXCEEDED, got %v", err)
	}

	// F-10 SerialParallelParity: 4 files [a(32B), b(non-regular/oversize -> INPUT_INCOMPLETE), c(32B), d(32B)]
	// with remaining budget 50B. Serial order reads a (32B <= 50B, rem=18B) then hits b's non-regular error
	// (INPUT_INCOMPLETE). Parallel workers must agree deterministically across repeated runs!
	parityRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(parityRoot, "01-a.yaml"), []byte(strings.Repeat("a", 32)), 0644); err != nil {
		t.Fatal(err)
	}
	// Make 02-b.yaml a broken symlink or unreadable/exceeding MaxFileText? A file > MaxFileText returns
	// fmt.Errorf("file exceeds input budget") which wraps as INPUT_INCOMPLETE in load.go:245!
	if err := os.WriteFile(filepath.Join(parityRoot, "02-b.yaml"), []byte(strings.Repeat("b", MaxFileText+1)), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parityRoot, "03-c.yaml"), []byte(strings.Repeat("c", 32)), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parityRoot, "04-d.yaml"), []byte(strings.Repeat("d", 32)), 0644); err != nil {
		t.Fatal(err)
	}
	for iter := 0; iter < 20; iter++ {
		r := 50
		_, pErr := LoadBuffers(context.Background(), parityRoot, "", nil, nil, nil, &r)
		pwe, ok := pErr.(*Error)
		if !ok || pwe.Code != "INPUT_INCOMPLETE" {
			t.Fatalf("F-10 regression (iter %d): expected deterministic INPUT_INCOMPLETE matching serial order, got %v", iter, pErr)
		}
	}
}
