package rendercache

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func observeCacheDir(t *testing.T, entryDir string) (entryExists bool, markerState string, genExists bool, tempCount int, foreignExists bool, inspectAccepts bool) {
	t.Helper()
	markerState = "none"
	info, err := os.Lstat(entryDir)
	if err != nil || !info.IsDir() {
		return false, "none", false, 0, false, false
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
				markerState = "sealed:h0"
			case meta.Sealed && meta.Removing:
				markerState = "removing:h0"
			case !meta.Sealed && meta.Removing:
				markerState = "abort_removing:h0"
			}
		case name == "generated.yaml":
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
	return entryExists, markerState, genExists, tempCount, foreignExists, inspectAccepts
}

func appendCacheObs(t *testing.T, records *[]map[string]any, entryDir, op, wPC, rPC string, extra map[string]any) {
	t.Helper()
	entryExists, markerState, genExists, tempCount, foreignExists, inspectAccepts := observeCacheDir(t, entryDir)
	rec := map[string]any{
		"op":             op,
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

func TestEmitRenderCacheTLATraces(t *testing.T) {
	outDir := os.Getenv("ARGOCD_TLA_TRACE_DIR")
	if outDir == "" {
		outDir = t.TempDir()
	}

	initRec := func() map[string]any {
		return map[string]any{
			"op":               "init",
			"maxInodeId":       12,
			"allowSameUIDSwap": true,
		}
	}

	// Scenario 1: Sealed -> Remove crashes after creating .write-* -> Recovery Remove cleans temp, gen, marker, dir.
	t.Run("WriteTempCrashRecovery", func(t *testing.T) {
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		records := []map[string]any{initRec()}
		wPC, rPC := "Idle", "Idle"
		st, err := Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		dir := st.Directory
		wPC = "Created"
		appendCacheObs(t, &records, dir, "writerCreate", wPC, rPC, nil)

		if err := st.Write("generated.yaml", []byte("kind: ConfigMap\n")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		wPC = "WroteGen"
		appendCacheObs(t, &records, dir, "writerWriteGen", wPC, rPC, nil)

		if err := st.Seal(); err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		wPC = "Sealed"
		appendCacheObs(t, &records, dir, "writerSeal", wPC, rPC, nil)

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
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerCreateWriteTemp":
				rPC = "CreatedWriteTemp"
				appendCacheObs(t, &records, dir, step, wPC, rPC, map[string]any{"tContent": "removing:h0"})
				if !crashedOnce {
					crashedOnce = true
					return errTraceCrash
				}
			case "removerRenameWriteTemp":
				rPC = "MarkedRemoving"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerVerifyTemp":
				rPC = "VerifiedTemp"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerRemoveTemp":
				rPC = "RemovedTemp"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerVerifyGen":
				rPC = "VerifiedGen"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerRemoveGen":
				rPC = "RemovedGen"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerVerifyMarker":
				rPC = "VerifiedMarker"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerRemoveMarker":
				rPC = "RemovedMarker"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerCheckEmptyAndClose":
				rPC = "CheckedEmpty"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerRemoveEntryDir":
				rPC = "Done"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			}
			return nil
		}

		err = Remove(dir)
		if !errors.Is(err, errTraceCrash) {
			t.Fatalf("expected simulated crash after write temp, got %v", err)
		}
		rPC = "Idle"
		appendCacheObs(t, &records, dir, "removerCrashAfterWriteTemp", wPC, rPC, nil)

		if err := Remove(dir); err != nil {
			t.Fatalf("recovery Remove after write temp crash failed: %v", err)
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_writetemp_crash.ndjson"), records)
	})

	// Scenario 2: Sealed -> Remove crashes after removing marker -> Recovery Remove cleans empty markerless dir.
	t.Run("MarkerCrashRecovery", func(t *testing.T) {
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		records := []map[string]any{initRec()}
		wPC, rPC := "Idle", "Idle"
		st, err := Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		dir := st.Directory
		wPC = "Created"
		appendCacheObs(t, &records, dir, "writerCreate", wPC, rPC, nil)

		if err := st.Write("generated.yaml", []byte("kind: ConfigMap\n")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		wPC = "WroteGen"
		appendCacheObs(t, &records, dir, "writerWriteGen", wPC, rPC, nil)

		if err := st.Seal(); err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		wPC = "Sealed"
		appendCacheObs(t, &records, dir, "writerSeal", wPC, rPC, nil)

		crashedOnce := false
		defer func() { traceStepHook = nil }()
		traceStepHook = func(step string, ok bool) error {
			switch step {
			case "removerInspect":
				if !ok {
					rPC = "Failed"
				} else if crashedOnce {
					rPC = "CheckedEmpty"
				} else {
					rPC = "Inspected"
				}
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerCreateWriteTemp":
				rPC = "CreatedWriteTemp"
				appendCacheObs(t, &records, dir, step, wPC, rPC, map[string]any{"tContent": "removing:h0"})
			case "removerRenameWriteTemp":
				rPC = "RemovedTemp"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerVerifyGen":
				rPC = "VerifiedGen"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerRemoveGen":
				rPC = "RemovedGen"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerVerifyMarker":
				rPC = "VerifiedMarker"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			case "removerRemoveMarker":
				rPC = "RemovedMarker"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
				if !crashedOnce {
					crashedOnce = true
					return errTraceCrash
				}
			case "removerRemoveEntryDir":
				rPC = "Done"
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			}
			return nil
		}

		err = Remove(dir)
		if !errors.Is(err, errTraceCrash) {
			t.Fatalf("expected simulated crash after marker removal, got %v", err)
		}
		rPC = "Idle"
		appendCacheObs(t, &records, dir, "removerCrashAfterMarker", wPC, rPC, nil)

		if err := Remove(dir); err != nil {
			t.Fatalf("recovery Remove after marker crash failed: %v", err)
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_marker_crash.ndjson"), records)
	})

	// Scenario 3: Create -> Write -> Abort (marks Removing=true before unlinking) + negative control.
	t.Run("AbortLifecycle", func(t *testing.T) {
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		records := []map[string]any{initRec()}
		wPC, rPC := "Idle", "Idle"
		st, err := Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		dir := st.Directory
		wPC = "Created"
		appendCacheObs(t, &records, dir, "writerCreate", wPC, rPC, nil)

		if err := st.Write("generated.yaml", []byte("kind: ConfigMap\n")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		wPC = "WroteGen"
		appendCacheObs(t, &records, dir, "writerWriteGen", wPC, rPC, nil)

		defer func() { traceStepHook = nil }()
		traceStepHook = func(step string, ok bool) error {
			switch step {
			case "writerAbortCreateTemp":
				wPC = "AbortTemp"
			case "writerAbortRenameTemp":
				wPC = "AbortMarked"
			case "writerAbortRemoveGen":
				wPC = "AbortRemovedGen"
			case "writerAbortRemoveMarker":
				wPC = "AbortRemovedMarker"
			case "writerAbortRemoveDir":
				wPC = "Aborted"
			}
			appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
			return nil
		}
		if err := st.Abort(); err != nil {
			t.Fatalf("Abort: %v", err)
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_abort.ndjson"), records)

		// Negative control: swap AbortRemoveMarker before AbortRemoveGen (illegal transition -> TLC must reject).
		bad := cloneTraceRecords(records)
		for i := range bad {
			if bad[i]["op"] == "writerAbortRemoveGen" && i+1 < len(bad) && bad[i+1]["op"] == "writerAbortRemoveMarker" {
				bad[i], bad[i+1] = bad[i+1], bad[i]
				break
			}
		}
		writeTraceFile(t, filepath.Join(outDir, "rendercache_bad_illegal_order.ndjson"), bad)
	})

	// Scenario 4: Foreign file dropped -> Remove refuses and preserves user.txt + negative control.
	t.Run("ForeignFileRefusal", func(t *testing.T) {
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		records := []map[string]any{initRec()}
		wPC, rPC := "Idle", "Idle"
		st, err := Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		dir := st.Directory
		wPC = "Created"
		appendCacheObs(t, &records, dir, "writerCreate", wPC, rPC, nil)

		if err := st.Write("generated.yaml", []byte("kind: ConfigMap\n")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		wPC = "WroteGen"
		appendCacheObs(t, &records, dir, "writerWriteGen", wPC, rPC, nil)

		if err := st.Seal(); err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		wPC = "Sealed"
		appendCacheObs(t, &records, dir, "writerSeal", wPC, rPC, nil)

		if err := os.WriteFile(filepath.Join(dir, "user.txt"), []byte("precious"), 0o600); err != nil {
			t.Fatalf("write foreign file: %v", err)
		}
		appendCacheObs(t, &records, dir, "advDropForeignFile", wPC, rPC, nil)

		defer func() { traceStepHook = nil }()
		traceStepHook = func(step string, ok bool) error {
			if step == "removerInspect" {
				if ok {
					rPC = "Inspected"
				} else {
					rPC = "Failed"
				}
				appendCacheObs(t, &records, dir, step, wPC, rPC, nil)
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
}
