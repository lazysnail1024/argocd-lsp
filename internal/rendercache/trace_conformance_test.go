package rendercache

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
)

const traceGenPayload = "kind: ConfigMap\n"

func manifestGenMatchesHash(meta manifest, expectedHash string) bool {
	if len(meta.Files) != 1 {
		return false
	}
	f := meta.Files[0]
	return f.Name == "generated.yaml" && f.SHA256 == expectedHash && f.Size == int64(len(traceGenPayload))
}

func observeCacheBase(t *testing.T, cacheHome, expectedGenHash string) (stageExists, entryExists bool, markerState string, genExists bool, tempCount int, foreignExists bool, inspectAccepts bool) {
	t.Helper()
	markerState = "none"
	baseDir := filepath.Join(cacheHome, product, "render")
	topEntries, err := os.ReadDir(baseDir)
	if err != nil {
		return false, false, "none", false, 0, false, false
	}
	var entryDir string
	for _, te := range topEntries {
		if strings.HasPrefix(te.Name(), ".creating-") {
			stageExists = true
		} else if strings.HasPrefix(te.Name(), "chart-") {
			entryDir = filepath.Join(baseDir, te.Name())
		}
	}
	if entryDir == "" {
		return stageExists, false, "none", false, 0, false, false
	}
	info, err := os.Lstat(entryDir)
	if err != nil || !info.IsDir() {
		return stageExists, false, "none", false, 0, false, false
	}
	entryExists = true
	entries, err := os.ReadDir(entryDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", entryDir, err)
	}
	for _, e := range entries {
		name := e.Name()
		switch {
		case name == MarkerName:
			data, rerr := os.ReadFile(filepath.Join(entryDir, MarkerName))
			if rerr != nil {
				markerState = "tampered"
				continue
			}
			var meta manifest
			if jerr := json.Unmarshal(data, &meta); jerr != nil {
				markerState = "tampered"
				continue
			}
			switch {
			case !meta.Sealed && !meta.Removing:
				markerState = "unsealed"
			case meta.Sealed && !meta.Removing:
				if manifestGenMatchesHash(meta, expectedGenHash) {
					markerState = "sealed:h0"
				} else {
					markerState = "sealed:hash_mismatch"
				}
			case meta.Sealed && meta.Removing:
				if manifestGenMatchesHash(meta, expectedGenHash) {
					markerState = "removing:h0"
				} else {
					markerState = "removing:hash_mismatch"
				}
			case !meta.Sealed && meta.Removing:
				if manifestGenMatchesHash(meta, expectedGenHash) {
					markerState = "abort_removing:h0"
				} else {
					markerState = "abort_removing:hash_mismatch"
				}
			}
		case name == "generated.yaml":
			raw, rerr := os.ReadFile(filepath.Join(entryDir, name))
			if rerr != nil {
				t.Fatalf("read generated.yaml: %v", rerr)
			}
			if wt.SHA256Hex(raw) != expectedGenHash {
				t.Fatalf("generated.yaml hash mismatch: got %s want %s", wt.SHA256Hex(raw), expectedGenHash)
			}
			genExists = true
		case name == "user.txt":
			foreignExists = true
		case strings.HasPrefix(name, ".write-"):
			tempCount++
		}
	}
	n, nerr := openNamespace(false)
	if nerr == nil {
		defer n.close()
		v, ierr := inspect(n, filepath.Base(entryDir))
		if ierr == nil {
			inspectAccepts = true
			_ = v.root.Close()
		}
	}
	return stageExists, entryExists, markerState, genExists, tempCount, foreignExists, inspectAccepts
}

func appendCacheObs(t *testing.T, records *[]map[string]any, cacheHome, expectedGenHash, op, wPC, rPC string, extra map[string]any) {
	t.Helper()
	stageExists, entryExists, markerState, genExists, tempCount, foreignExists, inspectAccepts := observeCacheBase(t, cacheHome, expectedGenHash)
	rec := map[string]any{
		"op":             op,
		"stageExists":    stageExists,
		"entryExists":    entryExists,
		"markerState":    markerState,
		"genExists":      genExists,
		"tempCount":      tempCount,
		"foreignExists":  foreignExists,
		"inspectAccepts": inspectAccepts,
		"wPC":            wPC,
		"rPC":            rPC,
	}
	for k, v := range extra {
		rec[k] = v
	}
	*records = append(*records, rec)
}

func writeTraceFile(t *testing.T, path string, records []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for i, rec := range records {
		if err := enc.Encode(rec); err != nil {
			t.Fatalf("encode step %d: %v", i, err)
		}
	}
}

func cloneTraceRecords(src []map[string]any) []map[string]any {
	out := make([]map[string]any, len(src))
	for i, rec := range src {
		b, err := json.Marshal(rec)
		if err != nil {
			panic(err)
		}
		var cp map[string]any
		if err := json.Unmarshal(b, &cp); err != nil {
			panic(err)
		}
		out[i] = cp
	}
	return out
}

func verifyWriteTempManifestTag(t *testing.T, entryDir, expectedGenHash string) string {
	t.Helper()
	ents, err := os.ReadDir(entryDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", entryDir, err)
	}
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), ".write-") {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(entryDir, e.Name()))
		if rerr != nil {
			continue
		}
		var meta manifest
		if json.Unmarshal(raw, &meta) != nil {
			continue
		}
		if !manifestGenMatchesHash(meta, expectedGenHash) {
			return "hash_mismatch"
		}
		switch {
		case meta.Sealed && !meta.Removing:
			return "sealed:h0"
		case meta.Sealed && meta.Removing:
			return "removing:h0"
		case !meta.Sealed && meta.Removing:
			return "abort_removing:h0"
		}
	}
	return "missing"
}

func TestEmitRenderCacheTLATraces(t *testing.T) {
	outDir := os.Getenv("ARGOCD_TLA_TRACE_DIR")
	if outDir == "" {
		outDir = t.TempDir()
	}
	expectedGenHash := wt.SHA256Hex([]byte(traceGenPayload))

	initRec := func() map[string]any {
		return map[string]any{
			"op":               "init",
			"maxInodeId":       14,
			"allowSameUIDSwap": true,
		}
	}

	// Helper to run staged Create() -> Write("generated.yaml") -> optionally split Seal(),
	// recording every granular step via traceStepHook.
	runStagedCreateAndWrite := func(t *testing.T, cacheHome string, records *[]map[string]any, wPC, rPC *string, seal bool, crashOnSealTemp bool) (*Store, string, error) {
		t.Helper()
		var createdDir string
		traceStepHook = func(step string, ok bool) error {
			switch step {
			case "writerCreateStage":
				*wPC = "CreatingDir"
				appendCacheObs(t, records, cacheHome, expectedGenHash, step, *wPC, *rPC, nil)
			case "writerWriteStageMarker":
				*wPC = "CreatingMarker"
				appendCacheObs(t, records, cacheHome, expectedGenHash, step, *wPC, *rPC, nil)
			case "writerPublishDir":
				*wPC = "Created"
				appendCacheObs(t, records, cacheHome, expectedGenHash, step, *wPC, *rPC, nil)
			case "writerSealCreateTemp":
				*wPC = "SealTemp"
				tag := verifyWriteTempManifestTag(t, createdDir, expectedGenHash)
				appendCacheObs(t, records, cacheHome, expectedGenHash, step, *wPC, *rPC, map[string]any{"tContent": tag})
				if crashOnSealTemp {
					return errTraceCrash
				}
			case "writerSealRenameTemp":
				*wPC = "Sealed"
				appendCacheObs(t, records, cacheHome, expectedGenHash, step, *wPC, *rPC, nil)
			}
			return nil
		}
		defer func() { traceStepHook = nil }()

		st, err := Create()
		if err != nil {
			return nil, "", err
		}
		createdDir = st.Directory
		if err := st.Write("generated.yaml", []byte(traceGenPayload)); err != nil {
			_ = st.Close()
			return nil, createdDir, err
		}
		*wPC = "WroteGen"
		appendCacheObs(t, records, cacheHome, expectedGenHash, "writerWriteGen", *wPC, *rPC, nil)
		if seal {
			if err := st.Seal(); err != nil {
				return st, createdDir, err
			}
		}
		return st, createdDir, nil
	}

	// Scenario 1: Staged Create() + concurrent Remove() refusal during staging/unsealed + split Seal.
	t.Run("CreateStageConcurrentRefusal", func(t *testing.T) {
		cacheHome := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", cacheHome)
		records := []map[string]any{initRec()}
		wPC, rPC := "Idle", "Idle"
		baseDir := filepath.Join(cacheHome, product, "render")

		defer func() { traceStepHook = nil }()
		var createdDir string
		traceStepHook = func(step string, ok bool) error {
			switch step {
			case "writerCreateStage":
				wPC = "CreatingDir"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
				// Concurrent Remove() while .creating-* exists must fail without affecting Create().
				ents, rerr := os.ReadDir(baseDir)
				if rerr != nil || len(ents) != 1 || !strings.HasPrefix(ents[0].Name(), ".creating-") {
					t.Fatalf("expected single .creating-* staging dir, got ents=%v err=%v", ents, rerr)
				}
				if err := Remove(filepath.Join(baseDir, ents[0].Name())); err == nil {
					t.Fatalf("concurrent Remove deleted active staging dir")
				}
			case "writerWriteStageMarker":
				wPC = "CreatingMarker"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "writerPublishDir":
				wPC = "Created"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerInspect":
				if ok {
					rPC = "Inspected"
				} else {
					rPC = "Failed"
				}
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "writerSealCreateTemp":
				wPC = "SealTemp"
				tag := verifyWriteTempManifestTag(t, createdDir, expectedGenHash)
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, map[string]any{"tContent": tag})
			case "writerSealRenameTemp":
				wPC = "Sealed"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			}
			return nil
		}

		st, err := Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		createdDir = st.Directory
		// Concurrent Remove() on freshly published unsealed chart-* must refuse (ZeroUnsealedDeletion!).
		// Temporarily pause traceStepHook because rPC already transitioned to Failed during the
		// staging-phase concurrent Remove() probe above.
		savedHook := traceStepHook
		traceStepHook = nil
		if err := Remove(createdDir); err == nil {
			t.Fatalf("expected Remove to refuse freshly published unsealed dir")
		}
		traceStepHook = savedHook
		if err := st.Write("generated.yaml", []byte(traceGenPayload)); err != nil {
			t.Fatalf("Write: %v", err)
		}
		wPC = "WroteGen"
		appendCacheObs(t, &records, cacheHome, expectedGenHash, "writerWriteGen", wPC, rPC, nil)
		if err := st.Seal(); err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_create_stage_concurrent.ndjson"), records)
	})

	// Scenario 2: Store.Seal() crashes after writing complete Sealed=true .write-* -> Remove() recovers!
	t.Run("SealTempCrashRecovery", func(t *testing.T) {
		cacheHome := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", cacheHome)
		records := []map[string]any{initRec()}
		wPC, rPC := "Idle", "Idle"

		st, dir, err := runStagedCreateAndWrite(t, cacheHome, &records, &wPC, &rPC, true, true)
		if !errors.Is(err, errTraceCrash) {
			t.Fatalf("expected simulated Seal temp crash, got %v", err)
		}
		_ = st.Close()
		wPC = "Failed"
		appendCacheObs(t, &records, cacheHome, expectedGenHash, "writerSealCrash", wPC, rPC, nil)

		defer func() { traceStepHook = nil }()
		traceStepHook = func(step string, ok bool) error {
			switch step {
			case "removerInspect":
				if ok {
					rPC = "Inspected"
				} else {
					rPC = "Failed"
				}
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerCreateWriteTemp":
				rPC = "CreatedWriteTemp"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, map[string]any{"tContent": "removing:h0"})
			case "removerRenameWriteTemp":
				rPC = "MarkedRemoving"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerVerifyTemp":
				rPC = "VerifiedTemp"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerRemoveTemp":
				rPC = "RemovedTemp"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerVerifyGen":
				rPC = "VerifiedGen"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerRemoveGen":
				rPC = "RemovedGen"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerVerifyMarker":
				rPC = "VerifiedMarker"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerRemoveMarker":
				rPC = "RemovedMarker"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerCheckEmptyAndClose":
				rPC = "CheckedEmpty"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerRemoveEntryDir":
				rPC = "Done"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			}
			return nil
		}
		if err := Remove(dir); err != nil {
			t.Fatalf("Remove recovery after Seal temp crash failed: %v", err)
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_seal_temp_crash.ndjson"), records)
	})

	// Scenario 3: Sealed -> Remove crashes after creating .write-* -> Recovery Remove cleans temp, gen, marker, dir.
	t.Run("WriteTempCrashRecovery", func(t *testing.T) {
		cacheHome := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", cacheHome)
		records := []map[string]any{initRec()}
		wPC, rPC := "Idle", "Idle"

		st, dir, err := runStagedCreateAndWrite(t, cacheHome, &records, &wPC, &rPC, true, false)
		if err != nil {
			t.Fatalf("staged Create/Write/Seal: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		crashedOnce := false
		defer func() { traceStepHook = nil }()
		traceStepHook = func(step string, ok bool) error {
			switch step {
			case "removerInspect":
				if !ok {
					rPC = "Failed"
				} else {
					rPC = "Inspected"
				}
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerCreateWriteTemp":
				rPC = "CreatedWriteTemp"
				tag := verifyWriteTempManifestTag(t, dir, expectedGenHash)
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, map[string]any{"tContent": tag})
				if !crashedOnce {
					crashedOnce = true
					return errTraceCrash
				}
			case "removerRenameWriteTemp":
				rPC = "MarkedRemoving"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerVerifyTemp":
				rPC = "VerifiedTemp"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerRemoveTemp":
				rPC = "RemovedTemp"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerVerifyGen":
				rPC = "VerifiedGen"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerRemoveGen":
				rPC = "RemovedGen"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerVerifyMarker":
				rPC = "VerifiedMarker"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerRemoveMarker":
				rPC = "RemovedMarker"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerCheckEmptyAndClose":
				rPC = "CheckedEmpty"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			case "removerRemoveEntryDir":
				rPC = "Done"
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			}
			return nil
		}

		err = Remove(dir)
		if !errors.Is(err, errTraceCrash) {
			t.Fatalf("expected simulated crash after write temp, got %v", err)
		}
		rPC = "Idle"
		appendCacheObs(t, &records, cacheHome, expectedGenHash, "removerCrashAfterWriteTemp", wPC, rPC, nil)

		if err := Remove(dir); err != nil {
			t.Fatalf("recovery Remove after write temp crash failed: %v", err)
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_writetemp_crash.ndjson"), records)
	})

	// Scenario 4: Staged Create -> Write -> Abort (marks Removing=true before unlinking) + negative control.
	t.Run("AbortLifecycle", func(t *testing.T) {
		cacheHome := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", cacheHome)
		records := []map[string]any{initRec()}
		wPC, rPC := "Idle", "Idle"

		st, dir, err := runStagedCreateAndWrite(t, cacheHome, &records, &wPC, &rPC, false, false)
		if err != nil {
			t.Fatalf("staged Create/Write: %v", err)
		}

		defer func() { traceStepHook = nil }()
		traceStepHook = func(step string, ok bool) error {
			var extra map[string]any
			switch step {
			case "writerAbortCreateTemp":
				wPC = "AbortTemp"
				tag := verifyWriteTempManifestTag(t, dir, expectedGenHash)
				extra = map[string]any{"tContent": tag}
			case "writerAbortRenameTemp":
				wPC = "AbortMarked"
			case "writerAbortRemoveGen":
				wPC = "AbortRemovedGen"
			case "writerAbortRemoveMarker":
				wPC = "AbortRemovedMarker"
			case "writerAbortRemoveDir":
				wPC = "Aborted"
			}
			appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, extra)
			return nil
		}
		if err := st.Abort(); err != nil {
			t.Fatalf("Abort: %v", err)
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_abort.ndjson"), records)

		// Negative control: swap AbortRemoveMarker before AbortRemoveGen (illegal transition -> TLC must deadlock).
		bad := cloneTraceRecords(records)
		for i := range bad {
			if bad[i]["op"] == "writerAbortRemoveGen" && i+1 < len(bad) && bad[i+1]["op"] == "writerAbortRemoveMarker" {
				bad[i], bad[i+1] = bad[i+1], bad[i]
				break
			}
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_bad_illegal_order.ndjson"), bad)
	})

	// Scenario 5: Foreign file dropped -> Remove refuses and preserves user.txt + negative control.
	t.Run("ForeignFileRefusal", func(t *testing.T) {
		cacheHome := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", cacheHome)
		records := []map[string]any{initRec()}
		wPC, rPC := "Idle", "Idle"

		st, dir, err := runStagedCreateAndWrite(t, cacheHome, &records, &wPC, &rPC, true, false)
		if err != nil {
			t.Fatalf("staged Create/Write/Seal: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		if err := os.WriteFile(filepath.Join(dir, "user.txt"), []byte("precious"), 0o600); err != nil {
			t.Fatalf("write foreign file: %v", err)
		}
		appendCacheObs(t, &records, cacheHome, expectedGenHash, "advDropForeignFile", wPC, rPC, nil)

		defer func() { traceStepHook = nil }()
		traceStepHook = func(step string, ok bool) error {
			if step == "removerInspect" {
				if ok {
					rPC = "Inspected"
				} else {
					rPC = "Failed"
				}
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			}
			return nil
		}
		if err := Remove(dir); err == nil {
			t.Fatalf("expected Remove to refuse entry with foreign file user.txt")
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_foreign_refusal.ndjson"), records)

		// Negative control: lie about inspectAccepts=true despite foreign user.txt -> TLC must violate TraceConformsInv.
		bad := cloneTraceRecords(records)
		for i := range bad {
			if bad[i]["op"] == "advDropForeignFile" {
				bad[i]["inspectAccepts"] = true
				break
			}
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_bad_accept_foreign.ndjson"), bad)
	})

	// Scenario 6: External empty chart-<32hex> directory -> inspect/Remove fail closed + negative control.
	t.Run("ExternalEmptyDirRefusal", func(t *testing.T) {
		cacheHome := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", cacheHome)
		records := []map[string]any{initRec()}
		wPC, rPC := "Idle", "Idle"

		baseDir := filepath.Join(cacheHome, product, "render")
		if err := os.MkdirAll(baseDir, 0o700); err != nil {
			t.Fatalf("mkdir base: %v", err)
		}
		nonce, err := randomNonce()
		if err != nil {
			t.Fatal(err)
		}
		extDir := filepath.Join(baseDir, "chart-"+nonce)
		if err := os.Mkdir(extDir, 0o700); err != nil {
			t.Fatal(err)
		}
		appendCacheObs(t, &records, cacheHome, expectedGenHash, "advCreateExternalEmptyDir", wPC, rPC, nil)

		defer func() { traceStepHook = nil }()
		traceStepHook = func(step string, ok bool) error {
			if step == "removerInspect" {
				if ok {
					rPC = "Inspected"
				} else {
					rPC = "Failed"
				}
				appendCacheObs(t, &records, cacheHome, expectedGenHash, step, wPC, rPC, nil)
			}
			return nil
		}
		if err := Remove(extDir); err == nil {
			t.Fatalf("expected Remove to refuse external empty markerless chart dir")
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_external_empty_refusal.ndjson"), records)

		// Negative control: lie about inspectAccepts=true on external empty dir -> TLC must violate TraceConformsInv.
		bad := cloneTraceRecords(records)
		for i := range bad {
			if bad[i]["op"] == "advCreateExternalEmptyDir" {
				bad[i]["inspectAccepts"] = true
				break
			}
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_bad_accept_empty.ndjson"), bad)
	})
}
