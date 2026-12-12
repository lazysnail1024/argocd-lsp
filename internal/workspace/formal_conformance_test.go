package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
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

type cancelAfterNContext struct {
	context.Context
	limit                 int64
	calls                 atomic.Int64
	wastedReadStableCalls atomic.Int64
}

func (c *cancelAfterNContext) Err() error {
	n := c.calls.Add(1)
	if n < c.limit {
		return nil
	}
	if n > c.limit {
		var pcs [6]uintptr
		m := runtime.Callers(2, pcs[:])
		frames := runtime.CallersFrames(pcs[:m])
		inReadStable := false
		for {
			fr, more := frames.Next()
			if strings.Contains(fr.Function, "readStable") {
				inReadStable = true
			} else if inReadStable && strings.HasSuffix(fr.Function, ".load") {
				c.wastedReadStableCalls.Add(1)
				break
			}
			if !more {
				break
			}
		}
	}
	return context.Canceled
}

// TestAudit6CancelNoWastedRetryAndMemoryRelease reproduces Defect 6:
// when ctx cancels before parallel workers attempt reading a file, the sequential
// merge loop previously entered !pf.readAttempted and called readStable anyway,
// incrementing AcquisitionReads after cancellation.
func TestAudit6CancelNoWastedRetryAndMemoryRelease(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"01-a.yaml", "02-b.yaml", "03-c.yaml", "04-d.yaml"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// Sweep cancellation across every ctx.Err() boundary from discovery into the parallel worker loop.
	canceledCount := 0
	for limit := int64(1); limit <= 25; limit++ {
		c := &cancelAfterNContext{Context: context.Background(), limit: limit}
		rem := MaxRetainedText
		inp, err := LoadBuffers(c, root, "", nil, nil, nil, &rem)
		if errors.Is(err, context.Canceled) {
			canceledCount++
			if wasted := c.wastedReadStableCalls.Load(); wasted > 0 {
				t.Fatalf("Defect 6 regression (limit=%d): called readStable %d times AFTER ctx was already canceled (AcquisitionReads=%d)", limit, wasted, inp.AcquisitionReads)
			}
		}
	}
	if canceledCount == 0 {
		t.Fatalf("expected cancellation sweep to trigger context.Canceled at least once")
	}
}
