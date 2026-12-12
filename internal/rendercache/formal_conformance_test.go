package rendercache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestFormalRenderCacheRegression enforces the invariants proved by
// formal/tla/RenderCacheFS.tla:
//   - F-11a (NoOrphanedCorruptEntry): Remove() marks Removing=true atomically
//           before unlinking artifacts, so retrying Remove() after a mid-removal
//           interruption completes cleanup cleanly.
//   - F-11b (Abort unsealed): Store.Abort() cleanly removes an unsealed entry
//           on render failure without leaking chart-<nonce> directories.
//   - ZeroUnsealedDeletion: Remove() never deletes unsealed or externally tampered entries.
func TestFormalRenderCacheRegression(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", tmp)
	t.Setenv("HOME", tmp)

	// 1. Simulate a mid-Remove() interruption: marker has Removing=true and
	// generated.yaml was already unlinked before crash. Retry Remove() must succeed!
	st, err := Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	dir := st.Directory
	if err := st.Write("generated.yaml", []byte("kind: Application\n")); err != nil {
		_ = st.Close()
		t.Fatalf("Write: %v", err)
	}
	if err := st.Seal(); err != nil {
		_ = st.Close()
		t.Fatalf("Seal: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	markerPath := filepath.Join(dir, MarkerName)
	rawMarker, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := json.Unmarshal(rawMarker, &m); err != nil {
		t.Fatal(err)
	}
	m.Removing = true
	updated, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath, append(updated, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "generated.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := Remove(dir); err != nil {
		t.Fatalf("F-11a regression: retry Remove() after Removing=true partial deletion failed: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("F-11a regression: expected directory %s to be removed, stat err=%v", dir, err)
	}

	// 2. External tampering on a non-removing sealed entry must still be refused.
	stTamper, err := Create()
	if err != nil {
		t.Fatalf("Create tamper: %v", err)
	}
	tamperDir := stTamper.Directory
	if err := stTamper.Write("generated.yaml", []byte("kind: Application\n")); err != nil {
		_ = stTamper.Close()
		t.Fatal(err)
	}
	if err := stTamper.Seal(); err != nil {
		_ = stTamper.Close()
		t.Fatal(err)
	}
	_ = stTamper.Close()
	if err := os.Remove(filepath.Join(tamperDir, "generated.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := Remove(tamperDir); err == nil {
		t.Fatalf("expected Remove() to refuse externally tampered sealed entry")
	}

	// 3. ZeroUnsealedDeletion: Remove() must never delete an unsealed entry.
	st2, err := Create()
	if err != nil {
		t.Fatalf("Create unsealed: %v", err)
	}
	unsealedDir := st2.Directory
	_ = st2.Write("generated.yaml", []byte("kind: Application\n"))
	_ = st2.Close()
	if err := Remove(unsealedDir); err == nil {
		t.Fatalf("ZeroUnsealedDeletion violated: Remove deleted an unsealed entry")
	}

	// 4. F-11b: Store.Abort() cleanly removes an unsealed entry on render failure.
	st3, err := Create()
	if err != nil {
		t.Fatalf("Create abort: %v", err)
	}
	abortDir := st3.Directory
	if err := st3.Write("generated.yaml", []byte("kind: Application\n")); err != nil {
		t.Fatal(err)
	}
	if err := st3.Abort(); err != nil {
		t.Fatalf("F-11b regression: Store.Abort() failed: %v", err)
	}
	if _, err := os.Stat(abortDir); !os.IsNotExist(err) {
		t.Fatalf("F-11b regression: Store.Abort() leaked unsealed directory %s", abortDir)
	}
}
