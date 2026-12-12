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

	// 3c: Honest fail-closed boundary after cache-manifest.json has been unlinked:
	// without a manifest on disk, an empty chart-<32hex> directory is indistinguishable
	// from an externally created directory, so List() must report Owned=false and
	// Remove() must fail closed rather than bypassing manifest-backed ownership.
	t.Run("EmptyMarkerlessDirFailsClosed", func(t *testing.T) {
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
		entries, err := List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		for _, e := range entries {
			if e.Directory == dir && e.Owned {
				t.Fatalf("ownership bypass: List() reported markerless empty dir %s as Owned=true", dir)
			}
		}
		if err := Remove(dir); err == nil {
			t.Fatalf("ownership bypass: Remove() deleted markerless empty directory %s", dir)
		}
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("expected markerless empty directory %s to be preserved, stat err=%v", dir, err)
		}
		_ = os.Remove(dir)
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

// TestRound2Defect2EmptyDirOwnershipAndSealRecovery reproduces Round 2 Defect 2:
// (a) Empty markerless chart-<32hex> directories were unconditionally marked Owned=true
//     by inspect()/List() and deleted by Remove(), bypassing manifest ownership and racing
//     with non-staged Create().
// (b) A crash after Store.Seal() finished writing a complete Sealed=true .write-<nonce>
//     temp file (before Rename to cache-manifest.json) was rejected by inspect()/Remove().
func TestRound2Defect2EmptyDirOwnershipAndSealRecovery(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", tmp)
	t.Setenv("HOME", tmp)

	// Ensure cache base directory exists via a normal Create + Close.
	seed, err := Create()
	if err != nil {
		t.Fatalf("seed Create: %v", err)
	}
	baseDir := filepath.Dir(seed.Directory)
	_ = seed.Close()

	t.Run("ExternalEmptyChartDirNotOwnedOrRemoved", func(t *testing.T) {
		nonce, err := randomNonce()
		if err != nil {
			t.Fatal(err)
		}
		extDir := filepath.Join(baseDir, "chart-"+nonce)
		if err := os.Mkdir(extDir, 0700); err != nil {
			t.Fatal(err)
		}
		entries, err := List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		found := false
		for _, e := range entries {
			if e.Directory == extDir {
				found = true
				if e.Owned {
					t.Fatalf("Round 2 Defect 2 regression: List() reported external empty markerless %s as Owned=true", extDir)
				}
			}
		}
		if !found {
			t.Fatalf("expected List() to include external dir %s", extDir)
		}
		if err := Remove(extDir); err == nil {
			t.Fatalf("Round 2 Defect 2 regression: Remove() deleted external empty markerless directory %s without manifest proof", extDir)
		}
		if st, err := os.Lstat(extDir); err != nil || !st.IsDir() {
			t.Fatalf("Round 2 Defect 2 regression: external empty directory %s was damaged or removed: err=%v", extDir, err)
		}
		_ = os.Remove(extDir)
	})

	t.Run("SealPreRenameTempCrashRecovery", func(t *testing.T) {
		st, err := Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		dir := st.Directory
		if err := st.Write("generated.yaml", []byte("kind: Application\n")); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		sealedMeta := st.metadata
		sealedMeta.Sealed = true
		sealedMeta.Files = []File{st.files["generated.yaml"].record}
		_ = st.Close()

		encoded, err := json.Marshal(sealedMeta)
		if err != nil {
			t.Fatal(err)
		}
		nonce, err := randomNonce()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".write-"+nonce), append(encoded, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Remove(dir); err != nil {
			t.Fatalf("Round 2 Defect 2 regression: Remove() rejected Store.Seal() pre-rename Sealed=true temp remnant: %v", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected directory %s to be removed after Seal temp recovery, stat err=%v", dir, err)
		}
	})

	t.Run("SealPreRenameTempMidRemovalCrashRecovery", func(t *testing.T) {
		// Regression discovered by RenderCacheFS.tla TLC check: if Remove() renamed
		// cache-manifest.json to Sealed=true,Removing=true and crashed before unlinking
		// the leftover Sealed=true,Removing=false .write-* temp from Store.Seal(), retry
		// Remove() must still accept and remove the entry cleanly.
		st, err := Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		dir := st.Directory
		if err := st.Write("generated.yaml", []byte("kind: Application\n")); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		sealedMeta := st.metadata
		sealedMeta.Sealed = true
		sealedMeta.Files = []File{st.files["generated.yaml"].record}
		_ = st.Close()

		removingMeta := sealedMeta
		removingMeta.Removing = true
		encRemoving, err := json.Marshal(removingMeta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, MarkerName), append(encRemoving, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		encSealed, err := json.Marshal(sealedMeta)
		if err != nil {
			t.Fatal(err)
		}
		nonce, err := randomNonce()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".write-"+nonce), append(encSealed, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Remove(dir); err != nil {
			t.Fatalf("mid-removal Seal temp recovery failed: %v", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected directory %s to be removed, stat err=%v", dir, err)
		}
	})

	t.Run("SealPreRenameTempWithTamperedArtifactRefused", func(t *testing.T) {
		st, err := Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		dir := st.Directory
		if err := st.Write("generated.yaml", []byte("kind: Application\n")); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		sealedMeta := st.metadata
		sealedMeta.Sealed = true
		sealedMeta.Files = []File{st.files["generated.yaml"].record}
		_ = st.Close()

		encoded, err := json.Marshal(sealedMeta)
		if err != nil {
			t.Fatal(err)
		}
		nonce, err := randomNonce()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".write-"+nonce), append(encoded, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		// Tamper with generated.yaml after Seal temp was written.
		if err := os.WriteFile(filepath.Join(dir, "generated.yaml"), []byte("kind: Tampered\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Remove(dir); err == nil {
			t.Fatalf("security violation: Remove() accepted Seal pre-rename temp despite tampered generated.yaml")
		}
	})

	t.Run("PartialUnsealedWriteTempFailsClosed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body []byte
		}{
			{"empty", nil},
			{"partial_json", []byte(`{"schemaVersion":1,"product":"argocd-ls"`)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				st, err := Create()
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				dir := st.Directory
				if err := st.Write("generated.yaml", []byte("kind: Application\n")); err != nil {
					_ = st.Close()
					t.Fatal(err)
				}
				_ = st.Close()
				nonce, err := randomNonce()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".write-"+nonce), tc.body, 0600); err != nil {
					t.Fatal(err)
				}
				if err := Remove(dir); err == nil {
					t.Fatalf("ZeroUnsealedDeletion violation: Remove() deleted unsealed entry with %s .write-* temp", tc.name)
				}
			})
		}
	})

	t.Run("CreateStagesBeforeAtomicRenameAndResistsConcurrentRemove", func(t *testing.T) {
		freshTmp := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", freshTmp)
		t.Setenv("HOME", freshTmp)
		freshBase := filepath.Join(freshTmp, product, "render")

		sawStage := false
		sawStageMarker := false
		sawPublish := false
		defer func() { traceStepHook = nil }()
		traceStepHook = func(step string, ok bool) error {
			ents, rerr := os.ReadDir(freshBase)
			if rerr != nil {
				t.Fatalf("ReadDir at %s: %v", step, rerr)
			}
			switch step {
			case "writerCreateStage":
				sawStage = true
				for _, e := range ents {
					if filepath.Ext(e.Name()) == "" && len(e.Name()) > 6 && e.Name()[:6] == "chart-" {
						t.Fatalf("Create exposed chart-* before staging completed: %s", e.Name())
					}
					full := filepath.Join(freshBase, e.Name())
					if err := Remove(full); err == nil {
						t.Fatalf("Remove deleted active staging dir %s", full)
					}
				}
			case "writerWriteStageMarker":
				sawStageMarker = true
				listEnts, lerr := List()
				if lerr != nil {
					t.Fatalf("List during staging: %v", lerr)
				}
				for _, le := range listEnts {
					if le.Owned {
						t.Fatalf("List reported staging dir %s as Owned=true", le.Directory)
					}
				}
			case "writerPublishDir":
				sawPublish = true
				if len(ents) != 1 || len(ents[0].Name()) <= 6 || ents[0].Name()[:6] != "chart-" {
					t.Fatalf("expected single published chart-* dir, got %v", ents)
				}
				pubDir := filepath.Join(freshBase, ents[0].Name())
				if _, serr := os.Lstat(filepath.Join(pubDir, MarkerName)); serr != nil {
					t.Fatalf("published chart-* missing marker: %v", serr)
				}
				if err := Remove(pubDir); err == nil {
					t.Fatalf("Remove deleted freshly published unsealed dir %s", pubDir)
				}
			}
			return nil
		}
		st, err := Create()
		if err != nil {
			t.Fatalf("Create with staging hook: %v", err)
		}
		traceStepHook = nil
		if !sawStage || !sawStageMarker || !sawPublish {
			t.Fatalf("expected all staging steps, got stage=%v marker=%v publish=%v", sawStage, sawStageMarker, sawPublish)
		}
		if err := st.Abort(); err != nil {
			t.Fatalf("Abort after staged Create: %v", err)
		}
	})
}
