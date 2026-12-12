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

// TestAudit3CrashOrphanRecovery reproduces Defect 3 (3 permanent crash-orphan directories)
// while verifying that non-owned files are never deleted.
func TestAudit3CrashOrphanRecovery(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", tmp)
	t.Setenv("HOME", tmp)

	// 3a: Crash after writeMarkerForRemove creates .write-<nonce> before Rename.
	for _, tc := range []struct {
		name  string
		write func(expected []byte) []byte
	}{
		{"empty_temp", func(expected []byte) []byte { return nil }},
		{"partial_temp", func(expected []byte) []byte { return expected[:len(expected)/2] }},
		{"full_temp", func(expected []byte) []byte { return expected }},
	} {
		t.Run("WriteTemp_"+tc.name, func(t *testing.T) {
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
			_ = st.Close()

			rawMarker, err := os.ReadFile(filepath.Join(dir, MarkerName))
			if err != nil {
				t.Fatal(err)
			}
			var m manifest
			if err := json.Unmarshal(rawMarker, &m); err != nil {
				t.Fatal(err)
			}
			m.Removing = true
			expected, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			expected = append(expected, '\n')

			nonce, err := randomNonce()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".write-"+nonce), tc.write(expected), 0600); err != nil {
				t.Fatal(err)
			}
			if err := Remove(dir); err != nil {
				t.Fatalf("Defect 3a regression (%s): Remove failed with leftover .write-<nonce>: %v", tc.name, err)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("Defect 3a regression (%s): directory %s still exists", tc.name, dir)
			}
		})
	}

	// 3a security control: a foreign file named .write-<nonce> with arbitrary user data must be refused.
	t.Run("ForeignWriteTempRefused", func(t *testing.T) {
		st, err := Create()
		if err != nil {
			t.Fatal(err)
		}
		dir := st.Directory
		if err := st.Write("generated.yaml", []byte("kind: Application\n")); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		if err := st.Seal(); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		_ = st.Close()
		nonce, _ := randomNonce()
		foreignPath := filepath.Join(dir, ".write-"+nonce)
		if err := os.WriteFile(foreignPath, []byte("precious user data"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Remove(dir); err == nil {
			t.Fatalf("security violation: Remove deleted directory containing foreign .write-<nonce> content")
		}
		if got, err := os.ReadFile(foreignPath); err != nil || string(got) != "precious user data" {
			t.Fatalf("security violation: foreign file damaged: err=%v got=%q", err, string(got))
		}
	})

	// 3b: Store.Abort() must persist Removing=true before unlinking artifacts so mid-abort
	// crashes are recoverable via Remove().
	t.Run("MidAbortRecovery", func(t *testing.T) {
		st, err := Create()
		if err != nil {
			t.Fatal(err)
		}
		dir := st.Directory
		if err := st.Write("generated.yaml", []byte("kind: Application\n")); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		if err := st.Write("helm.stdout", []byte("stdout\n")); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		// Remove helm.stdout externally to interrupt Abort() midway through its unlink loop.
		if err := os.Remove(filepath.Join(dir, "helm.stdout")); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		_ = st.Abort()

		// Retry via Remove(dir) must succeed because Abort() marked Removing=true first.
		if err := Remove(dir); err != nil {
			t.Fatalf("Defect 3b regression: Remove failed on mid-Abort unsealed remnant: %v", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("Defect 3b regression: directory %s still exists after retry Remove", dir)
		}
	})

	// 3c: Crash between removing cache-manifest.json and removing the empty entry directory.
	t.Run("EmptyOrphanDirAfterMarkerRemoval", func(t *testing.T) {
		st, err := Create()
		if err != nil {
			t.Fatal(err)
		}
		dir := st.Directory
		if err := st.Write("generated.yaml", []byte("kind: Application\n")); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		if err := st.Seal(); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		_ = st.Close()
		if err := os.Remove(filepath.Join(dir, "generated.yaml")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, MarkerName)); err != nil {
			t.Fatal(err)
		}
		if err := Remove(dir); err != nil {
			t.Fatalf("Defect 3c regression: Remove failed on empty markerless chart directory: %v", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("Defect 3c regression: empty directory %s still exists", dir)
		}
	})

	// 3c security control: a markerless directory containing any file must NEVER be deleted.
	t.Run("NonEmptyMarkerlessDirRefused", func(t *testing.T) {
		st, err := Create()
		if err != nil {
			t.Fatal(err)
		}
		dir := st.Directory
		_ = st.Close()
		if err := os.Remove(filepath.Join(dir, MarkerName)); err != nil {
			t.Fatal(err)
		}
		foreign := filepath.Join(dir, "user.txt")
		if err := os.WriteFile(foreign, []byte("keep me"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Remove(dir); err == nil {
			t.Fatalf("security violation: Remove deleted non-empty markerless directory")
		}
		if got, err := os.ReadFile(foreign); err != nil || string(got) != "keep me" {
			t.Fatalf("security violation: foreign file damaged: err=%v got=%q", err, string(got))
		}
	})
}
