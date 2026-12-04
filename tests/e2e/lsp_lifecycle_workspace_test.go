package e2e_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSubprocessLSPLifecycle25Cases(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-lsp", map[string]any{"cases": 25})

	ws := realTempDir(t)
	cfgPath := writeFile(t, ws, ".argocd-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.0.0\"\n")
	projPath := writeFile(t, ws, "project.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: default\n  namespace: argocd\nspec:\n  sourceRepos: [\"*\"]\n  destinations: [{server: \"*\", namespace: \"*\"}]\n")
	valid := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: sample\nspec:\n  project: default\n"
	invalid := strings.Replace(valid, "project: default", "project: 42", 1)
	appPath := writeFile(t, ws, "app.yaml", valid)

	client := newSubprocessLSP(t, []string{ws}, lspClientOpts{})

	// 1. initialize capabilities
	var initResult map[string]any
	for _, m := range client.Messages() {
		if jsonIDEquals(m["id"], 1) {
			initResult = m["result"].(map[string]any)
			break
		}
	}
	caps := initResult["capabilities"].(map[string]any)
	if caps["renameProvider"].(map[string]any)["prepareProvider"] != true ||
		intFromAny(caps["textDocumentSync"].(map[string]any)["change"]) != 2 {
		t.Fatalf("initialize capabilities mismatch: %v", caps)
	}

	// 2. unsaved-overrides-disk
	client.Open(appPath, invalid, 1)
	d := client.WaitDiagnostics(appPath, 1, "workspace")
	if !hasDiagCode(d, "SCHEMA_TYPE") {
		t.Fatalf("unsaved-overrides-disk missing SCHEMA_TYPE: %v", d)
	}

	// 3. incremental-fix-clears-diagnostic
	client.ChangeRange(appPath, 2, map[string]any{
		"start": map[string]any{"line": 5, "character": 11},
		"end":   map[string]any{"line": 5, "character": 13},
	}, "default")
	d = client.WaitDiagnostics(appPath, 2, "workspace")
	if hasDiagCode(d, "SCHEMA_TYPE") {
		t.Fatalf("incremental-fix-clears-diagnostic kept SCHEMA_TYPE: %v", d)
	}

	// 4. stale-notification-cannot-roll-back
	client.Change(appPath, invalid, 3)
	if !hasDiagCode(client.WaitDiagnostics(appPath, 3, "workspace"), "SCHEMA_TYPE") {
		t.Fatalf("expected SCHEMA_TYPE at v3")
	}
	client.Change(appPath, valid, 2) // stale version ignored
	client.ChangeRange(appPath, 4, map[string]any{
		"start": map[string]any{"line": 5, "character": 11},
		"end":   map[string]any{"line": 5, "character": 13},
	}, "43")
	if !hasDiagCode(client.WaitDiagnostics(appPath, 4, "workspace"), "SCHEMA_TYPE") {
		t.Fatalf("stale-notification-cannot-roll-back failed")
	}

	// 5. unsaved-invalid-config-invalidates-old-results
	client.Open(cfgPath, "schemaVersion: 1\ntargetVersion: \"99.0.0\"\n", 1)
	cfgDiags := client.WaitDiagnostics(cfgPath, 1, "workspace")
	if !hasDiagCode(cfgDiags, "TARGET_UNKNOWN") {
		t.Fatalf("expected TARGET_UNKNOWN on invalid config: %v", cfgDiags)
	}
	if hasDiagCode(client.WaitDiagnostics(appPath, 4, "workspace"), "SCHEMA_TYPE") {
		t.Fatalf("invalid config must invalidate old app diagnostics")
	}

	// 6. unsaved-config-recovery
	client.Change(cfgPath, "schemaVersion: 1\ntargetVersion: \"3.5.6\"\ncontrolPlaneNamespace: argocd\n", 2)
	if !hasDiagCode(client.WaitDiagnostics(appPath, 4, "workspace"), "SCHEMA_TYPE") {
		t.Fatalf("unsaved-config-recovery did not restore SCHEMA_TYPE")
	}

	// 7. gvk-ownership-change-clears
	client.Change(appPath, "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nspec:\n  project: 42\n", 5)
	if ds := client.WaitDiagnostics(appPath, 5, "workspace"); len(ds) != 0 {
		t.Fatalf("gvk-ownership-change-clears expected empty diagnostics, got %v", ds)
	}

	// 8-12. definition, references, documentSymbol, hover, completion
	client.Change(appPath, valid, 6)
	client.WaitDiagnostics(appPath, 6, "workspace")
	defs := mapSlice(client.RequestSettled("textDocument/definition", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(appPath)},
		"position":     map[string]any{"line": 5, "character": 12},
	})["result"])
	if len(defs) != 1 || defs[0]["uri"] != fileURI(projPath) || intFromAny(defs[0]["range"].(map[string]any)["start"].(map[string]any)["line"]) != 3 {
		t.Fatalf("project-definition failed: %v", defs)
	}
	refs := mapSlice(client.RequestSettled("textDocument/references", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(projPath)},
		"position":     map[string]any{"line": 3, "character": 9},
		"context":      map[string]any{"includeDeclaration": false},
	})["result"])
	if len(refs) != 1 || refs[0]["uri"] != fileURI(appPath) {
		t.Fatalf("project-references failed: %v", refs)
	}
	syms := mapSlice(client.RequestSettled("textDocument/documentSymbol", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(appPath)},
	})["result"])
	foundSample := false
	for _, s := range syms {
		if s["name"] == "sample" {
			foundSample = true
		}
	}
	if !foundSample {
		t.Fatalf("resource-symbol missing sample: %v", syms)
	}
	hoverRes := client.RequestSettled("textDocument/hover", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(appPath)},
		"position":     map[string]any{"line": 5, "character": 5},
	})["result"].(map[string]any)
	hoverVal := hoverRes["contents"].(map[string]any)["value"].(string)
	if !strings.Contains(hoverVal, "string") || !strings.Contains(hoverVal, "3.5.6") {
		t.Fatalf("target-schema-hover unexpected: %s", hoverVal)
	}

	// 13-17. prefix completion, versioned field fix, apply, stale reject, undo, unsafe fix blocked
	typo := strings.Replace(valid, "project: default", "proj: default", 1)
	client.Change(appPath, typo, 7)
	client.WaitDiagnostics(appPath, 7, "workspace")
	comps := mapSlice(client.RequestSettled("textDocument/completion", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(appPath)},
		"position":     map[string]any{"line": 5, "character": 6},
	})["result"])
	var projItem map[string]any
	for _, it := range comps {
		if it["label"] == "project" {
			projItem = it
			break
		}
	}
	if projItem == nil {
		t.Fatalf("schema-prefix-completion missing project: %v", comps)
	}
	acts := mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(appPath)},
		"range":        map[string]any{"start": map[string]any{"line": 5, "character": 2}, "end": map[string]any{"line": 5, "character": 6}},
		"context":      map[string]any{"diagnostics": []any{}},
	})["result"])
	var fixAction map[string]any
	for _, a := range acts {
		if data, ok := a["data"].(map[string]any); ok && data["fixCode"] == "FIX_FIELD_NAME" {
			fixAction = a
			break
		}
	}
	if fixAction == nil {
		t.Fatalf("missing FIX_FIELD_NAME action: %v", acts)
	}
	resolved := client.Request("codeAction/resolve", fixAction)["result"].(map[string]any)
	docChange := mapSlice(resolved["edit"].(map[string]any)["documentChanges"])[0]
	td := docChange["textDocument"].(map[string]any)
	edit := mapSlice(docChange["edits"])[0]
	if td["uri"] != fileURI(appPath) || intFromAny(td["version"]) != 7 || edit["newText"] != "project" {
		t.Fatalf("versioned-field-fix mismatch: %v", docChange)
	}
	client.ChangeRange(appPath, 8, edit["range"].(map[string]any), edit["newText"].(string))
	if hasDiagCode(client.WaitDiagnostics(appPath, 8, "workspace"), "SCHEMA_UNKNOWN_FIELD") {
		t.Fatalf("field-fix-applies-through-buffer did not clear SCHEMA_UNKNOWN_FIELD")
	}
	staleResp := client.Request("codeAction/resolve", fixAction)
	if staleResp["error"] == nil || intFromAny(staleResp["error"].(map[string]any)["code"]) != -32801 {
		t.Fatalf("old-fix-rejected expected -32801, got %v", staleResp)
	}
	client.Change(appPath, typo, 9)
	if !hasDiagCode(client.WaitDiagnostics(appPath, 9, "workspace"), "SCHEMA_UNKNOWN_FIELD") {
		t.Fatalf("buffer-undo-restores-diagnostic failed")
	}
	client.Change(appPath, strings.Replace(valid, "project: default", "proj: 42", 1), 10)
	client.WaitDiagnostics(appPath, 10, "workspace")
	unsafeActs := mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(appPath)},
		"range":        map[string]any{"start": map[string]any{"line": 5, "character": 2}, "end": map[string]any{"line": 5, "character": 6}},
		"context":      map[string]any{"diagnostics": []any{}},
	})["result"])
	for _, a := range unsafeActs {
		if data, ok := a["data"].(map[string]any); ok && data["fixCode"] == "FIX_FIELD_NAME" {
			t.Fatalf("fix-cannot-introduce-type-error offered unsafe fix: %v", a)
		}
	}

	// 18-19. removed/added workspace folder
	client.Notify("workspace/didChangeWorkspaceFolders", map[string]any{
		"event": map[string]any{"removed": []map[string]any{{"uri": fileURI(ws), "name": "workspace"}}, "added": []any{}},
	})
	_, err := client.Wait(func(m map[string]any) bool {
		if m["method"] != "textDocument/publishDiagnostics" {
			return false
		}
		p := m["params"].(map[string]any)
		return p["uri"] == fileURI(appPath) && len(mapSlice(p["diagnostics"])) == 0
	}, 10*time.Second)
	if err != nil {
		t.Fatalf("removed-root-clears-diagnostics failed: %v", err)
	}
	client.Notify("workspace/didChangeWorkspaceFolders", map[string]any{
		"event": map[string]any{"removed": []any{}, "added": []map[string]any{{"uri": fileURI(ws), "name": "workspace"}}},
	})
	if !hasDiagCode(client.WaitDiagnostics(appPath, 10, "workspace"), "SCHEMA_UNKNOWN_FIELD") {
		t.Fatalf("added-root-restores-buffer-analysis failed")
	}

	// 20. explicit-project-candidate-fix
	client.Change(appPath, strings.Replace(valid, "project: default", "project: missing", 1), 11)
	if !hasDiagCode(client.WaitDiagnostics(appPath, 11, "workspace"), "CD_PROJECT_UNRESOLVED") {
		t.Fatalf("expected CD_PROJECT_UNRESOLVED at v11")
	}
	refActs := mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(appPath)},
		"range":        map[string]any{"start": map[string]any{"line": 5, "character": 11}, "end": map[string]any{"line": 5, "character": 18}},
		"context":      map[string]any{"diagnostics": []any{}},
	})["result"])
	var candFix map[string]any
	for _, a := range refActs {
		if data, ok := a["data"].(map[string]any); ok && data["fixCode"] == "FIX_REFERENCE_CANDIDATE" {
			candFix = a
			break
		}
	}
	if candFix == nil {
		t.Fatalf("missing FIX_REFERENCE_CANDIDATE: %v", refActs)
	}
	candEdit := mapSlice(mapSlice(client.Request("codeAction/resolve", candFix)["result"].(map[string]any)["edit"].(map[string]any)["documentChanges"])[0]["edits"])[0]
	client.ChangeRange(appPath, 12, candEdit["range"].(map[string]any), candEdit["newText"].(string))
	if hasDiagCode(client.WaitDiagnostics(appPath, 12, "workspace"), "CD_PROJECT_UNRESOLVED") {
		t.Fatalf("explicit-project-candidate-fix did not resolve diagnostic")
	}

	// 21. enum-fix-in-unsaved-new-file
	enumPath := filepath.Join(ws, "enum.yaml")
	enumText := "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata:\n  name: set\nspec:\n  generators: []\n  syncPolicy:\n    applicationsSync: wrong\n  template:\n    metadata:\n      name: child\n    spec:\n      project: default\n      destination: {server: x, namespace: default}\n"
	client.Open(enumPath, enumText, 1)
	if !hasDiagCode(client.WaitDiagnostics(enumPath, 1, "workspace"), "SCHEMA_CONSTRAINT") {
		t.Fatalf("enum-fix-in-unsaved-new-file missing SCHEMA_CONSTRAINT")
	}
	enumActs := mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(enumPath)},
		"range":        map[string]any{"start": map[string]any{"line": 7, "character": 22}, "end": map[string]any{"line": 7, "character": 27}},
		"context":      map[string]any{"diagnostics": []any{}},
	})["result"])
	var enumFix map[string]any
	for _, a := range enumActs {
		if data, ok := a["data"].(map[string]any); ok && data["fixCode"] == "FIX_ENUM_VALUE" && data["newText"] == "\"sync\"" {
			enumFix = a
			break
		}
	}
	if enumFix == nil {
		t.Fatalf("missing FIX_ENUM_VALUE sync: %v", enumActs)
	}
	enumEdit := mapSlice(mapSlice(client.Request("codeAction/resolve", enumFix)["result"].(map[string]any)["edit"].(map[string]any)["documentChanges"])[0]["edits"])[0]
	client.ChangeRange(enumPath, 2, enumEdit["range"].(map[string]any), enumEdit["newText"].(string))
	if hasDiagCode(client.WaitDiagnostics(enumPath, 2, "workspace"), "SCHEMA_CONSTRAINT") {
		t.Fatalf("enum-fix-in-unsaved-new-file did not clear SCHEMA_CONSTRAINT")
	}

	// 22. fix-does-not-borrow-other-document-error
	mixed := valid + "---\n" + strings.Replace(strings.Replace(valid, "name: sample", "name: other", 1), "project: default", "project: missing", 1)
	client.Change(appPath, mixed, 13)
	client.WaitDiagnostics(appPath, 13, "workspace")
	for _, a := range mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(appPath)},
		"range":        map[string]any{"start": map[string]any{"line": 5, "character": 11}, "end": map[string]any{"line": 5, "character": 18}},
		"context":      map[string]any{"diagnostics": []any{}},
	})["result"]) {
		if data, ok := a["data"].(map[string]any); ok && data["fixCode"] == "FIX_REFERENCE_CANDIDATE" {
			t.Fatalf("fix-does-not-borrow-other-document-error leaked candidate: %v", a)
		}
	}

	// 23-24. source-ref definition and references
	sources := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: sources\nspec:\n  project: default\n  sources:\n    - repoURL: https://example.org/values\n      ref: values\n    - repoURL: https://example.org/chart\n      helm:\n        valueFiles:\n          - $values/values.yaml\n  destination: {server: x, namespace: default}\n"
	client.Change(appPath, sources, 14)
	client.WaitDiagnostics(appPath, 14, "workspace")
	sDefs := mapSlice(client.RequestSettled("textDocument/definition", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(appPath)},
		"position":     map[string]any{"line": 12, "character": 16},
	})["result"])
	if len(sDefs) != 1 || intFromAny(sDefs[0]["range"].(map[string]any)["start"].(map[string]any)["line"]) != 8 {
		t.Fatalf("source-ref-definition failed: %v", sDefs)
	}
	sRefs := mapSlice(client.RequestSettled("textDocument/references", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(appPath)},
		"position":     map[string]any{"line": 8, "character": 13},
		"context":      map[string]any{"includeDeclaration": false},
	})["result"])
	if len(sRefs) != 1 || intFromAny(sRefs[0]["range"].(map[string]any)["start"].(map[string]any)["line"]) != 12 {
		t.Fatalf("source-ref-references failed: %v", sRefs)
	}

	// 25. shutdown-exit
	if code := client.Close(); code != 0 {
		t.Fatalf("shutdown-exit failed: exit=%d", code)
	}
}

func TestWorkspaceOwnershipDeliveryAndObservability(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", nil)

	// 1. Nested roots, dynamic watcher registration, and watch-triggered invalidation.
	t.Run("nested-roots-and-watcher-invalidation", func(t *testing.T) {
		parent := realTempDir(t)
		child := filepath.Join(parent, "nested")
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, parent, ".argocd-ls.yaml", fixtureConfig)
		projParent := writeFile(t, parent, "project.yaml", fixtureProj)
		appParent := writeFile(t, parent, "current.yaml", fixtureApp)
		writeFile(t, child, ".argocd-ls.yaml", strings.Replace(fixtureConfig, "3.0.0", "3.6.1", 1))
		projChild := writeFile(t, child, "project.yaml", fixtureProj)
		appChild := writeFile(t, child, "current.yaml", fixtureApp)

		client := newInProcLSP(t, []string{parent, child}, lspClientOpts{
			DynamicWatch: true,
			ServerRequest: func(msg map[string]any) (any, error) {
				return nil, nil
			},
		})
		client.Open(appParent, fixtureApp, 1)
		client.WaitDiagnostics(appParent, 1, "workspace")
		client.Open(appChild, fixtureApp, 1)
		client.WaitDiagnostics(appChild, 1, "workspace")

		// Verify watcher registration request was sent by server.
		registered := false
		for _, r := range client.HostRequests() {
			if r["method"] == "client/registerCapability" {
				registered = true
			}
		}
		if !registered {
			t.Fatalf("expected client/registerCapability for workspace/didChangeWatchedFiles")
		}

		// Verify parent and child resolve to their own AppProject and target version.
		teamOff := strings.Index(fixtureApp, "team")
		defParent := mapSlice(client.RequestSettled("textDocument/definition", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appParent)},
			"position":     positionUTF16(fixtureApp, teamOff),
		})["result"])
		defChild := mapSlice(client.RequestSettled("textDocument/definition", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appChild)},
			"position":     positionUTF16(fixtureApp, teamOff),
		})["result"])
		if len(defParent) != 1 || defParent[0]["uri"] != fileURI(projParent) ||
			len(defChild) != 1 || defChild[0]["uri"] != fileURI(projChild) {
			t.Fatalf("nested root ownership mismatch: parent=%v child=%v", defParent, defChild)
		}

		// Mutate parent project.yaml on disk and notify watched-file change; child must stay intact.
		writeFile(t, parent, "project.yaml", strings.Replace(fixtureProj, "name: team", "name: renamed", 1))
		client.Notify("workspace/didChangeWatchedFiles", map[string]any{
			"changes": []map[string]any{{"uri": fileURI(projParent), "type": 2}},
		})
		deadline := time.Now().Add(8 * time.Second)
		for {
			cur := mapSlice(client.RequestSettled("textDocument/definition", map[string]any{
				"textDocument": map[string]any{"uri": fileURI(appParent)},
				"position":     positionUTF16(fixtureApp, teamOff),
			})["result"])
			if len(cur) == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("parent dependency invalidation did not clear definition: %v", cur)
			}
			time.Sleep(30 * time.Millisecond)
		}
		stillChild := mapSlice(client.RequestSettled("textDocument/definition", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appChild)},
			"position":     positionUTF16(fixtureApp, teamOff),
		})["result"])
		if len(stillChild) != 1 || stillChild[0]["uri"] != fileURI(projChild) {
			t.Fatalf("child root binding affected by parent change: %v", stillChild)
		}
		if code := client.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}
	})

	// 2. Work observability: Trace=true vs Trace=false, cold schema work, warm factsRestored, and $/cancelRequest.
	t.Run("work-observability-and-cancel-release", func(t *testing.T) {
		ws := realTempDir(t)
		writeFile(t, ws, ".argocd-ls.yaml", fixtureConfig+"exclude: [\"heavy.yaml\"]\n")
		projPath := writeFile(t, ws, "project.yaml", strings.ReplaceAll(fixtureProj, "\n", "\r\n"))
		appPath := writeFile(t, ws, "current.yaml", fixtureApp)
		for i := 0; i < 120; i++ {
			writeFile(t, ws, fmt.Sprintf("foreign/%04d.yaml", i), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: ordinary}\n")
		}
		var heavyParts []string
		for i := 0; i < 600; i++ {
			heavyParts = append(heavyParts, strings.Replace(fixtureApp, "name: app", fmt.Sprintf("name: heavy%d", i), 1))
		}
		heavyText := strings.Join(heavyParts, "---\n")
		heavyPath := writeFile(t, ws, "heavy.yaml", heavyText)

		// Trace=false must emit zero argocd-work records.
		cOff := newInProcLSP(t, []string{ws}, lspClientOpts{Trace: false})
		cOff.Open(appPath, fixtureApp, 1)
		cOff.WaitDiagnostics(appPath, 1, "workspace")
		cOff.Close()
		if recs := cOff.WorkRecords(); len(recs) != 0 {
			t.Fatalf("Trace=false emitted %d argocd-work records", len(recs))
		}

		// Trace=true with cold schema cache records real schemaCompiles, warm factsRestored, and cancel release.
		cOn := newInProcLSP(t, []string{ws}, lspClientOpts{Trace: true, ColdSchemas: true})
		cOn.Open(appPath, fixtureApp, 1)
		cOn.WaitDiagnostics(appPath, 1, "workspace")
		repoOff := strings.Index(fixtureApp, "repoURL")
		for i := 0; i < 4; i++ {
			resp := cOn.RequestSettled("textDocument/hover", map[string]any{
				"textDocument": map[string]any{"uri": fileURI(appPath)},
				"position":     positionUTF16(fixtureApp, repoOff),
			})
			if resp["error"] != nil {
				t.Fatalf("warm hover %d error: %v", i, resp["error"])
			}
		}
		_ = cOn.RequestSettled("textDocument/documentSymbol", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(projPath)},
		})

		// Open excluded heavy.yaml and cancel a codeAction request cleanly.
		cOn.Open(heavyPath, heavyText, 1)
		cOn.sendRaw("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(heavyPath)},
			"range":        map[string]any{"start": map[string]any{"line": 5, "character": 2}, "end": map[string]any{"line": 5, "character": 15}},
			"context":      map[string]any{"diagnostics": []any{}},
		}, 700)
		started700 := false
		startDeadline := time.Now().Add(1 * time.Second)
		for time.Now().Before(startDeadline) {
			for _, r := range cOn.WorkRecords() {
				if jsonIDEquals(r["requestId"], 700) && r["event"] == "started" {
					started700 = true
					break
				}
			}
			if started700 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cOn.Notify("$/cancelRequest", map[string]any{"id": 700})
		cancelResp, err := cOn.Wait(func(m map[string]any) bool { return jsonIDEquals(m["id"], 700) }, 5*time.Second)
		if err != nil {
			t.Fatalf("cancel response wait: %v", err)
		}
		// Either cancelled (-32800) or already completed cleanly before cancel arrived; follow-up query must succeed.
		if errObj, ok := cancelResp["error"].(map[string]any); ok && intFromAny(errObj["code"]) != -32800 {
			t.Fatalf("unexpected cancel error: %v", errObj)
		}
		if started700 {
			relDeadline := time.Now().Add(5 * time.Second)
			released := false
			for time.Now().Before(relDeadline) {
				for _, r := range cOn.WorkRecords() {
					if jsonIDEquals(r["requestId"], 700) && (r["event"] == "completed" || r["event"] == "worker-released") {
						released = true
						break
					}
				}
				if released {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !released {
				t.Fatalf("cancelled request 700 did not release worker slot within 5s")
			}
		}
		compatResp := cOn.RequestSettled("argocd/compatibility", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appPath)},
		})
		if compatResp["error"] != nil {
			t.Fatalf("follow-up compatibility after cancel failed: %v", compatResp["error"])
		}
		if code := cOn.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}

		recs := cOn.WorkRecords()
		schemaCompiles := 0
		factsRestored := 0
		for _, r := range recs {
			ev, _ := r["event"].(string)
			if ev != "completed" && ev != "worker-released" {
				continue
			}
			w, _ := r["work"].(map[string]any)
			schemaCompiles += intFromAny(w["schemaCompiles"])
			factsRestored += intFromAny(w["factsRestored"])
		}
		if schemaCompiles == 0 || factsRestored == 0 {
			t.Fatalf("expected non-zero cold schemaCompiles (%d) and warm factsRestored (%d)", schemaCompiles, factsRestored)
		}
	})
}
