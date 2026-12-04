package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestLocalSourceRenameSymbolsAndBackpressure(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", nil)

	const sourceYAML = "# \u5f53\u524d \U0001f600\n" +
		"apiVersion: argoproj.io/v1alpha1\n" +
		"kind: Application\n" +
		"metadata:\n" +
		"  name: source-app\n" +
		"spec:\n" +
		"  project: team\n" +
		"  sources:\n" +
		"    - repoURL: https://example.org/values\n" +
		"      ref: values\n" +
		"    - repoURL: https://example.org/chart\n" +
		"      path: chart\n" +
		"      ref: charts\n" +
		"      helm:\n" +
		"        valueFiles: [\"$values/values.yaml\", '$values/\u8def\u5f84\U0001f600.yaml']\n" +
		"        fileParameters:\n" +
		"          - name: config\n" +
		"            path: \"$values/config.json\"\n" +
		"  destination: {server: x, namespace: default}\n"

	t.Run("versioned-local-rename-and-symbols", func(t *testing.T) {
		ws := realTempDir(t)
		writeFile(t, ws, ".argocd-ls.yaml", fixtureConfig)
		writeFile(t, ws, "project.yaml", fixtureProj)
		neighbor := strings.ReplaceAll(strings.Replace(sourceYAML, "source-app", "neighbor-app", 1), "values", "neighbor")
		text := strings.ReplaceAll(sourceYAML+"---\n"+neighbor, "\n", "\r\n")
		appPath := writeFile(t, ws, "app.yaml", text)

		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(appPath, text, 1)
		client.WaitDiagnostics(appPath, 1, "workspace")

		posAt := func(s, needle string, delta int) map[string]any {
			return positionUTF16(s, strings.Index(s, needle)+delta)
		}
		prep := client.RequestSettled("textDocument/prepareRename", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appPath)},
			"position":     posAt(text, "ref: values", 5),
		})["result"].(map[string]any)
		if prep["placeholder"] != "values" {
			t.Fatalf("prepareRename placeholder=%v want=values", prep["placeholder"])
		}
		if r := client.RequestSettled("textDocument/prepareRename", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appPath)},
			"position":     posAt(text, "config.json", 0),
		}); r["result"] != nil {
			t.Fatalf("prepareRename on non-ref should be nil, got %v", r)
		}

		// Conflict and invalid name refused.
		for _, badName := range []string{"charts", "bad name"} {
			r := client.RequestSettled("textDocument/rename", map[string]any{
				"textDocument": map[string]any{"uri": fileURI(appPath)},
				"position":     posAt(text, "ref: values", 5),
				"newName":      badName,
			})
			if r["error"] == nil {
				t.Fatalf("expected rename error for %q, got %v", badName, r)
			}
		}

		// Valid rename updates all 4 occurrences with exact CRLF/UTF-16 ranges and leaves neighbor untouched.
		ren := client.RequestSettled("textDocument/rename", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appPath)},
			"position":     posAt(text, "ref: values", 5),
			"newName":      "settings",
		})
		docChanges := mapSlice(ren["result"].(map[string]any)["documentChanges"])
		if len(docChanges) != 1 || intFromAny(docChanges[0]["textDocument"].(map[string]any)["version"]) != 1 {
			t.Fatalf("unexpected documentChanges: %v", docChanges)
		}
		edits := mapSlice(docChanges[0]["edits"])
		if len(edits) != 4 {
			t.Fatalf("expected 4 edits, got %d", len(edits))
		}
		updated := applyTextEdits(text, edits)
		parts := strings.Split(updated, "---\r\n")
		if len(parts) != 2 || strings.Contains(parts[0], "$values/") || strings.Count(parts[0], "$settings/") != 3 ||
			parts[1] != strings.ReplaceAll(neighbor, "\n", "\r\n") {
			t.Fatalf("rename corrupted document or neighbor:\n%s", updated)
		}
		client.Change(appPath, updated, 2)
		for _, d := range client.WaitDiagnostics(appPath, 2, "workspace") {
			if intFromAny(d["severity"]) == 1 {
				t.Fatalf("unexpected error after rename: %v", d)
			}
		}

		syms := mapSlice(client.RequestSettled("workspace/symbol", map[string]any{"query": ""})["result"])
		var names []string
		for _, s := range syms {
			names = append(names, s["name"].(string))
		}
		sort.Strings(names)
		if !reflect.DeepEqual(names, []string{"neighbor-app", "source-app", "team"}) {
			t.Fatalf("workspace/symbol names=%v", names)
		}

		// Duplicate ref and YAML-alias-derived ref must refuse rename.
		dupRef := strings.Replace(sourceYAML, "ref: charts", "ref: values", 1)
		aliasRef := strings.Replace(strings.Replace(sourceYAML, "name: source-app", "name: source-app\n  annotations: {copy: &shared values}", 1), "ref: values", "ref: *shared", 1)
		for i, badText := range []string{dupRef, aliasRef} {
			ver := 3 + i
			client.Change(appPath, badText, ver)
			client.WaitDiagnostics(appPath, ver, "workspace")
			denied := client.RequestSettled("textDocument/rename", map[string]any{
				"textDocument": map[string]any{"uri": fileURI(appPath)},
				"position":     posAt(badText, "$values/", 1),
				"newName":      "settings",
			})
			if denied["error"] == nil || denied["result"] != nil {
				t.Fatalf("expected ambiguous/derived rename refusal at v%d, got %v", ver, denied)
			}
		}
		if code := client.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}
	})

	t.Run("bounded-inflight-and-recovery", func(t *testing.T) {
		ws := realTempDir(t)
		writeFile(t, ws, ".argocd-ls.yaml", fixtureConfig)
		writeFile(t, ws, "project.yaml", fixtureProj)
		firstPath := writeFile(t, ws, "a.yaml", fixtureApp)
		var sb strings.Builder
		sb.WriteString(fixtureApp)
		sb.WriteString("  info:\n")
		for i := 0; i < 1800; i++ {
			fmt.Fprintf(&sb, "    - {name: item-%d, value: value-%d}\n", i, i)
		}
		heavyText := sb.String()
		heavyPath := writeFile(t, ws, "app.yaml", heavyText)

		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(firstPath, fixtureApp, 1)
		client.WaitDiagnostics(firstPath, 1, "workspace")
		client.Open(heavyPath, heavyText, 1)
		client.WaitDiagnostics(heavyPath, 1, "workspace")

		pos := positionUTF16(heavyText, strings.Index(heavyText, "project: team"))
		params := map[string]any{"textDocument": map[string]any{"uri": fileURI(heavyPath)}, "position": pos}
		const burstCount = 128
		for id := 10000; id < 10000+burstCount; id++ {
			client.sendRaw("textDocument/hover", params, id)
		}
		received := map[int]map[string]any{}
		for len(received) < burstCount {
			m, err := client.Wait(func(msg map[string]any) bool {
				id := intFromAny(msg["id"])
				return id >= 10000 && id < 10000+burstCount
			}, 25*time.Second)
			if err != nil {
				t.Fatalf("burst wait: %v", err)
			}
			received[intFromAny(m["id"])] = m
		}
		busy := 0
		useful := 0
		for _, r := range received {
			if errObj, ok := r["error"].(map[string]any); ok && intFromAny(errObj["code"]) == -32803 {
				busy++
			} else if r["result"] != nil {
				useful++
			}
		}
		if useful == 0 || busy+useful != burstCount {
			t.Fatalf("burst accounting unexpected: busy=%d useful=%d total=%d", busy, useful, burstCount)
		}
		healthy := client.RequestSettled("textDocument/hover", params)
		if healthy["result"] == nil {
			t.Fatalf("server did not recover after burst: %v", healthy)
		}
		if code := client.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}
	})
}

func TestProjectRenameAllScenarios(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", map[string]any{"scenarios": 15})

	const (
		cfg356  = "schemaVersion: 1\ntargetVersion: \"3.5.6\"\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
		setYAML = "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata: {name: set}\nspec:\n  generators: []\n  template:\n    metadata: {name: child}\n    spec:\n      project: team\n      source: {repoURL: https://example.org/repo}\n      destination: {server: https://kubernetes.default.svc, namespace: default}\n"
	)
	genYAML := strings.Replace(
		strings.Replace(setYAML, "  generators: []\n", "  generators:\n    - list:\n        elements: [{name: child}]\n        template:\n          spec:\n            project: team\n", 1),
		"\n    spec:\n      project: team\n",
		"\n    spec:\n      project: ignored-base\n", 1,
	)

	allCases := []string{
		"three-file-dirty", "from-application", "appset-generator",
		"duplicate", "alias", "dynamic", "new-name-declared",
		"new-name-unresolved-reference", "namespace-boundary", "scope-boundary",
		"closed-reference", "invalid-name", "open-policy", "default-project", "new-default-name",
	}
	negative := map[string]bool{
		"duplicate": true, "alias": true, "dynamic": true, "new-name-declared": true,
		"new-name-unresolved-reference": true, "closed-reference": true, "invalid-name": true,
		"open-policy": true, "default-project": true, "new-default-name": true,
	}

	for _, name := range allCases {
		name := name
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ws := realTempDir(t)
			prefix := ""
			if name == "scope-boundary" {
				prefix = "left/"
			}
			files := map[string]string{
				prefix + "project.yaml": fixtureProj,
				prefix + "app.yaml":     fixtureApp,
				prefix + "set.yaml":     setYAML,
			}
			buffers := map[string]string{
				prefix + "project.yaml": fixtureProj,
				prefix + "app.yaml":     fixtureApp,
				prefix + "set.yaml":     setYAML,
			}
			cfg := cfg356
			selected := prefix + "project.yaml"
			needle := "name: team"
			token := "team"
			newName := "platform"

			switch name {
			case "three-file-dirty":
				files[prefix+"app.yaml"] = strings.Replace(fixtureApp, "project: team", "project: disk-only", 1)
				buffers[prefix+"app.yaml"] += "# unsaved editor content\n"
			case "from-application":
				selected, needle = prefix+"app.yaml", "project: team"
			case "appset-generator":
				files[prefix+"set.yaml"] = genYAML
				buffers[prefix+"set.yaml"] = genYAML
				selected, needle = prefix+"set.yaml", "project: team"
			case "duplicate":
				files["duplicate.yaml"] = fixtureProj
				buffers["duplicate.yaml"] = fixtureProj
			case "alias":
				tAlias := strings.Replace(strings.Replace(fixtureApp, "  name: app\n", "  name: app\n  annotations: {project: &binding team}\n", 1), "project: team\n", "project: *binding\n", 1)
				files[prefix+"app.yaml"] = tAlias
				buffers[prefix+"app.yaml"] = tAlias
			case "dynamic":
				tDyn := strings.Replace(setYAML, "project: team", "project: \"{{project}}\"", 1)
				files[prefix+"set.yaml"] = tDyn
				buffers[prefix+"set.yaml"] = tDyn
			case "new-name-declared":
				files["existing.yaml"] = strings.Replace(fixtureProj, "name: team", "name: platform", 1)
			case "new-name-unresolved-reference":
				files["orphan.yaml"] = strings.Replace(strings.Replace(fixtureApp, "name: app", "name: orphan", 1), "project: team", "project: platform", 1)
			case "namespace-boundary":
				files["other-namespace.yaml"] = strings.Replace(fixtureProj, "namespace: argocd", "namespace: unrelated", 1)
			case "scope-boundary":
				cfg += "scopes:\n  - name: left\n    include: [\"left/*.yaml\"]\n  - name: right\n    include: [\"right/*.yaml\"]\n"
				files["right/project.yaml"] = fixtureProj
				files["right/app.yaml"] = fixtureApp
			case "invalid-name":
				newName = "bad name"
			case "open-policy":
				cfg = strings.Replace(cfg, "referencePolicy: closed", "referencePolicy: open", 1)
			case "default-project":
				for k := range buffers {
					updated := strings.ReplaceAll(strings.ReplaceAll(files[k], "name: team", "name: default"), "project: team", "project: default")
					files[k] = updated
					buffers[k] = updated
				}
				needle, token = "name: default", "default"
			case "new-default-name":
				newName = "default"
			}

			for rel, body := range files {
				writeFile(t, ws, rel, body)
			}
			writeFile(t, ws, ".argocd-ls.yaml", cfg)

			client := newInProcLSP(t, []string{ws}, lspClientOpts{})
			versions := map[string]int{}
			bufKeys := make([]string, 0, len(buffers))
			for k := range buffers {
				bufKeys = append(bufKeys, k)
			}
			sort.Strings(bufKeys)
			for i, rel := range bufKeys {
				if name == "closed-reference" && strings.HasSuffix(rel, "set.yaml") {
					continue
				}
				ver := 7 + i*2
				versions[rel] = ver
				p := filepath.Join(ws, filepath.FromSlash(rel))
				client.Open(p, buffers[rel], ver)
				client.WaitDiagnostics(p, ver, "workspace")
			}

			selText := buffers[selected]
			start := strings.Index(selText, needle) + len(needle) - len(token)
			selPath := filepath.Join(ws, filepath.FromSlash(selected))
			params := map[string]any{
				"textDocument": map[string]any{"uri": fileURI(selPath)},
				"position":     positionUTF16(selText, start),
			}
			prep := client.RequestSettled("textDocument/prepareRename", params)
			renParams := map[string]any{"textDocument": params["textDocument"], "position": params["position"], "newName": newName}
			ren := client.RequestSettled("textDocument/rename", renParams)

			if negative[name] {
				if ren["error"] == nil || ren["result"] != nil {
					t.Fatalf("%s expected refusal without edits, got %v", name, ren)
				}
			} else {
				if prep["result"].(map[string]any)["placeholder"] != token {
					t.Fatalf("%s prepareRename mismatch: %v", name, prep)
				}
				changes := mapSlice(ren["result"].(map[string]any)["documentChanges"])
				if len(changes) != 3 {
					t.Fatalf("%s expected 3 file changes, got %d (%v)", name, len(changes), changes)
				}
				applied := map[string]string{}
				for _, ch := range changes {
					td := ch["textDocument"].(map[string]any)
					uri := td["uri"].(string)
					var matchedRel string
					for rel := range buffers {
						if fileURI(filepath.Join(ws, filepath.FromSlash(rel))) == uri {
							matchedRel = rel
							break
						}
					}
					if matchedRel == "" || intFromAny(td["version"]) != versions[matchedRel] {
						t.Fatalf("%s unexpected change target %v", name, td)
					}
					after := applyTextEdits(buffers[matchedRel], mapSlice(ch["edits"]))
					var want string
					if strings.HasSuffix(matchedRel, "project.yaml") {
						want = strings.Replace(buffers[matchedRel], "name: team", "name: \"platform\"", 1)
					} else {
						want = strings.Replace(buffers[matchedRel], "project: team", "project: \"platform\"", 1)
					}
					if after != want {
						t.Fatalf("%s %s bytes mismatch:\ngot:  %q\nwant: %q", name, matchedRel, after, want)
					}
					applied[matchedRel] = after
				}
				var lastRel string
				for rel, text := range applied {
					versions[rel]++
					client.Change(filepath.Join(ws, filepath.FromSlash(rel)), text, versions[rel])
					lastRel = rel
				}
				afterDiags := client.WaitDiagnostics(filepath.Join(ws, filepath.FromSlash(lastRel)), versions[lastRel], "workspace")
				for _, d := range afterDiags {
					if intFromAny(d["severity"]) == 1 && (d["code"] == "CD_PROJECT_UNRESOLVED" || d["code"] == "CD_APPSET_STATIC_FIELD") {
						t.Fatalf("%s broken reference after rename: %v", name, d)
					}
				}
				appAfter := applied[prefix+"app.yaml"]
				at := strings.Index(appAfter, "project: \"platform\"") + len("project: \"")
				def := mapSlice(client.RequestSettled("textDocument/definition", map[string]any{
					"textDocument": map[string]any{"uri": fileURI(filepath.Join(ws, filepath.FromSlash(prefix+"app.yaml")))},
					"position":     positionUTF16(appAfter, at),
				})["result"])
				if len(def) != 1 || def[0]["uri"] != fileURI(filepath.Join(ws, filepath.FromSlash(prefix+"project.yaml"))) {
					t.Fatalf("%s definition after rename failed: %v", name, def)
				}
			}

			// Verify disk files were never mutated.
			for rel, body := range files {
				got, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel)))
				if err != nil || string(got) != body {
					t.Fatalf("%s disk file %s modified", name, rel)
				}
			}
			if code := client.Close(); code != 0 {
				t.Fatalf("%s close exit=%d", name, code)
			}
		})
	}
}

func TestAnalysisStatusAndCompatibility(t *testing.T) {
	t.Parallel()
	recordTest(t, "hybrid-cli-lsp", map[string]any{"fixture": "tests/fixtures/compatibility-check-before.json"})

	const (
		cfg356      = "schemaVersion: 1\ntargetVersion: \"3.5.6\"\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
		openCfg     = "schemaVersion: 1\nreferencePolicy: open\n"
		compatLabel = "candidates under modeled static constraints"
	)

	// 1. Analysis status guard reasons, open-file recovery, proven-zero, and stale explain action.
	t.Run("analysis-status-guards", func(t *testing.T) {
		scenarios := []struct {
			name   string
			config string
			extra  string
			want   string
		}{
			{"closed-file", cfg356, "", "AFFECTED_FILE_NOT_OPEN"},
			{"incomplete", cfg356, "broken", "INDEX_INCOMPLETE"},
			{"ambiguous", cfg356, "duplicate", "AMBIGUOUS_BINDING"},
			{"dynamic", cfg356, "dynamic", "DYNAMIC_REFERENCE"},
			{"namespace", strings.Replace(cfg356, "controlPlaneNamespace: argocd\n", "", 1), "", "TARGET_UNKNOWN"},
			{"open-policy", strings.Replace(cfg356, "referencePolicy: closed", "referencePolicy: open", 1), "", "REFERENCE_SCOPE_OPEN"},
			{"isolated", cfg356 + "exclude: [\"excluded/**\"]\n", "", "ISOLATED_DOCUMENT"},
		}
		for _, sc := range scenarios {
			ws := realTempDir(t)
			writeFile(t, ws, ".argocd-ls.yaml", sc.config)
			projPath := writeFile(t, ws, "project.yaml", fixtureProj)
			appRel := "app.yaml"
			if sc.name == "isolated" {
				appRel = "excluded/app.yaml"
			}
			appPath := writeFile(t, ws, appRel, fixtureApp)
			if sc.extra == "broken" {
				writeFile(t, ws, "broken.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata: [\n")
			}
			if sc.extra == "duplicate" {
				writeFile(t, ws, "duplicate.yaml", fixtureProj)
			}
			if sc.extra == "dynamic" {
				writeFile(t, ws, "dynamic.yaml", strings.Replace(strings.Replace(fixtureApp, "name: app", "name: dynamic", 1), "project: team", "project: \"{{project}}\"", 1))
			}

			client := newInProcLSP(t, []string{ws}, lspClientOpts{CodeActionLiterals: boolPtr(true)})
			bufText := fixtureApp + "# current unsaved buffer\n"
			client.Open(appPath, bufText, 7)
			client.WaitDiagnostics(appPath, 7, "workspace")

			q := map[string]any{
				"textDocument": map[string]any{"uri": fileURI(appPath)},
				"position":     positionUTF16(bufText, strings.Index(bufText, "team")),
			}
			status := client.RequestSettled("argocd/analysisStatus", q)["result"].(map[string]any)
			var renameOp map[string]any
			for _, op := range mapSlice(status["operations"]) {
				if op["operation"] == "rename" {
					renameOp = op
					break
				}
			}
			if renameOp == nil || renameOp["allowed"] != false || renameOp["reasonCode"] != sc.want {
				t.Fatalf("%s rename availability=%v want=%s", sc.name, renameOp, sc.want)
			}
			ren := client.RequestSettled("textDocument/rename", map[string]any{
				"textDocument": q["textDocument"],
				"position":     q["position"],
				"newName":      "platform",
			})
			refusal := ren["error"].(map[string]any)["data"].(map[string]any)
			if refusal["reasonCode"] != sc.want || refusal["nextStep"] == "" {
				t.Fatalf("%s rename refusal=%v want=%s", sc.name, refusal, sc.want)
			}

			if sc.name == "closed-file" {
				// Opening project.yaml recovers rename availability.
				client.Open(projPath, fixtureProj, 3)
				client.WaitDiagnostics(projPath, 3, "workspace")
				recov := client.RequestSettled("argocd/analysisStatus", q)["result"].(map[string]any)
				allowed := false
				for _, op := range mapSlice(recov["operations"]) {
					if op["operation"] == "rename" && op["allowed"] == true {
						allowed = true
					}
				}
				if !allowed {
					t.Fatalf("open-file-recovery did not unlock rename: %v", recov)
				}
				// Proven zero references on unused project.
				unusedText := strings.Replace(fixtureProj, "name: team", "name: unused", 1)
				unusedPath := writeFile(t, ws, "unused.yaml", unusedText)
				client.Open(unusedPath, unusedText, 1)
				client.WaitDiagnostics(unusedPath, 1, "workspace")
				zeroStatus := client.RequestSettled("argocd/analysisStatus", map[string]any{
					"textDocument": map[string]any{"uri": fileURI(unusedPath)},
					"position":     positionUTF16(unusedText, strings.Index(unusedText, "unused")),
				})["result"].(map[string]any)
				zeroOK := false
				for _, op := range mapSlice(zeroStatus["operations"]) {
					if op["operation"] == "references" && op["allowed"] == true && intFromAny(op["resultCount"]) == 0 {
						zeroOK = true
					}
				}
				if !zeroOK {
					t.Fatalf("proven-zero-references failed: %v", zeroStatus)
				}
			}
			if code := client.Close(); code != 0 {
				t.Fatalf("%s close exit=%d", sc.name, code)
			}
		}
	})

	// 2. Compatibility explanation CLI + LSP + frozen check oracle + compat-metadata verification.
	t.Run("compatibility-explanation-and-frozen-oracle", func(t *testing.T) {
		const (
			appBase = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: app}\nspec:\n  project: default\n  source: {repoURL: https://example.org/repo}\n  destination: {server: https://kubernetes.default.svc, namespace: default}\n"
		)
		conflict := strings.Replace(appBase, "  source: {repoURL: https://example.org/repo}", "  sources:\n  - {repoURL: https://example.org/repo, ref: bad.ref, tagPrefix: component/}", 1)
		selfRef := strings.Replace(appBase, "  source: {repoURL: https://example.org/repo}", "  sources:\n  - repoURL: https://example.org/repo\n    ref: values\n    helm: {valueFiles: ['$values/values.yaml']}", 1)
		schemaConflict := strings.Replace(appBase, "  source: {repoURL: https://example.org/repo}", "  source: {repoURL: https://example.org/repo, ksonnet: {environment: dev}}\n  syncPolicy: {automated: {enabled: true}}", 1)

		// Empty intersection of non-empty schema and opposing semantic candidates.
		ws := realTempDir(t)
		writeFile(t, ws, ".argocd-ls.yaml", openCfg)
		inPath := writeFile(t, ws, "input.yaml", conflict)
		ec, out, _ := runCLISubprocess(t, "", nil, "explain-compatibility", "--root", ws, "--file", inPath, "--target-version", "auto")
		if ec != 0 {
			t.Fatalf("explain-compatibility exit=%d", ec)
		}
		var rep map[string]any
		if err := json.Unmarshal(out, &rep); err != nil {
			t.Fatal(err)
		}
		res := mapSlice(rep["resources"])[0]
		if rep["label"] != compatLabel || len(mapSlice(res["schemaExclusions"])) == 0 || len(res["schemaCandidates"].([]any)) == 0 || len(res["candidates"].([]any)) != 0 {
			t.Fatalf("schema-semantic-empty-intersection unexpected: %v", res)
		}

		// Verify frozen pre-feature ordinary check oracle (tests/fixtures/compatibility-check-before.json).
		frozenBytes, err := os.ReadFile(filepath.Join(repoRoot, "tests", "fixtures", "compatibility-check-before.json"))
		if err != nil {
			t.Fatal(err)
		}
		var frozen struct {
			Cases map[string]struct {
				Exit   int            `json:"exit"`
				Report map[string]any `json:"report"`
			} `json:"cases"`
		}
		if err := json.Unmarshal(frozenBytes, &frozen); err != nil {
			t.Fatal(err)
		}
		baselines := map[string]string{
			"valid":           appBase,
			"intersection":    conflict,
			"self-ref":        selfRef,
			"schema-conflict": schemaConflict,
		}
		for bName, bText := range baselines {
			for _, ver := range []string{"auto", "3.4.13", "3.5.0", "3.6.1"} {
				key := bName + "/" + ver
				bWS := realTempDir(t)
				writeFile(t, bWS, ".argocd-ls.yaml", openCfg)
				fPath := writeFile(t, bWS, "input.yaml", bText)
				cExit, cOut, _ := runCLIInProc("check", "--root", bWS, "--file", fPath, "--target-version", ver, "--format", "json")
				var got map[string]any
				if err := json.Unmarshal(cOut, &got); err != nil {
					t.Fatal(err)
				}
				delete(got, "elapsedMilliseconds")
				delete(got, "toolVersion")
				normBytes, _ := json.Marshal(got)
				normStr := strings.ReplaceAll(string(normBytes), fileURI(bWS), "file://$ROOT")
				escapedRoot, _ := json.Marshal(bWS)
				normStr = strings.ReplaceAll(normStr, strings.Trim(string(escapedRoot), `"`), "$ROOT")
				var norm map[string]any
				_ = json.Unmarshal([]byte(normStr), &norm)
				wantCase := frozen.Cases[key]
				if cExit != wantCase.Exit || !reflect.DeepEqual(norm, wantCase.Report) {
					t.Fatalf("frozen oracle mismatch for %s: exit=%d(want %d)", key, cExit, wantCase.Exit)
				}
			}
		}

		// Verify devtool compat-metadata --check passes and rejects an unreviewed mutated upstreamCommit.
		chkCmd := exec.Command(devtoolBin, "compat-metadata", "--check", "--root", repoRoot)
		if out, err := chkCmd.CombinedOutput(); err != nil {
			t.Fatalf("devtool compat-metadata --check failed: %v\n%s", err, string(out))
		}
		mutDir := realTempDir(t)
		for _, rel := range []string{"internal/assets/catalog.json", "compat/rule-evolution.json", "compat/local-rules-sources.json"} {
			srcB, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, mutDir, rel, string(srcB))
		}
		var mutCat map[string]any
		_ = json.Unmarshal([]byte(mustRead(t, filepath.Join(mutDir, "internal/assets/catalog.json"))), &mutCat)
		mutCat["versions"].([]any)[0].(map[string]any)["upstreamCommit"] = strings.Repeat("0", 40)
		mutBytes, _ := json.Marshal(mutCat)
		writeFile(t, mutDir, "internal/assets/catalog.json", string(mutBytes))
		mutCmd := exec.Command(devtoolBin, "compat-metadata", "--root", mutDir)
		mutOut, mutErr := mutCmd.CombinedOutput()
		if mutErr == nil || !bytes.Contains(mutOut, []byte("semantic model inventory pins changed")) {
			t.Fatalf("mutated catalog pin should fail compat-metadata: err=%v out=%s", mutErr, string(mutOut))
		}

		// LSP unsaved buffer compatibility action + stale refusal.
		lspWS := realTempDir(t)
		writeFile(t, lspWS, ".argocd-ls.yaml", openCfg)
		lspApp := writeFile(t, lspWS, "app.yaml", appBase)
		client := newInProcLSP(t, []string{lspWS}, lspClientOpts{CodeActionLiterals: boolPtr(true)})
		client.Open(lspApp, conflict, 7)
		client.WaitDiagnostics(lspApp, 7, "workspace")
		acts := mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(lspApp)},
			"range":        map[string]any{"start": map[string]any{"line": 0, "character": 0}, "end": map[string]any{"line": 0, "character": 0}},
			"context":      map[string]any{"diagnostics": []any{}, "only": []string{"source.argocd.explainCompatibility"}},
		})["result"])
		if len(acts) != 1 {
			t.Fatalf("expected 1 explainCompatibility action, got %v", acts)
		}
		execRes := client.RequestSettled("workspace/executeCommand", acts[0]["command"])
		if execRes["result"].(map[string]any)["label"] != compatLabel {
			t.Fatalf("unexpected executeCommand result: %v", execRes)
		}
		client.Change(lspApp, appBase, 8)
		client.WaitDiagnostics(lspApp, 8, "workspace")
		stale := client.Request("workspace/executeCommand", acts[0]["command"])
		if stale["error"] == nil || stale["error"].(map[string]any)["data"].(map[string]any)["reasonCode"] != "STALE_INPUT" {
			t.Fatalf("stale compatibility command not rejected: %v", stale)
		}
		if code := client.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}
	})
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReferenceCandidatesAndVersionPins(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", nil)

	// 1. Unbound AppProject reference candidates: showDocument, read-only host, no-showDocument fallback, stale guards.
	t.Run("reference-candidates-and-showDocument", func(t *testing.T) {
		const (
			unboundCfg = "schemaVersion: 1\ntargetVersion: \"3.0.0\"\nreferencePolicy: closed\n"
			candKind   = "source.openReferenceCandidate"
			candCmd    = "argocd.openReferenceCandidate"
		)
		projDoc := func(ns, name string) string {
			return "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata: {annotations: {description: \"\U0001f600\"}, name: " + name + ", namespace: " + ns + "}\nspec:\n  sourceRepos: [\"*\"]\n  destinations: [{server: \"*\", namespace: \"*\"}]\n"
		}

		ws := realTempDir(t)
		writeFile(t, ws, ".argocd-ls.yaml", unboundCfg)
		p0 := writeFile(t, ws, "project-0.yaml", projDoc("one", "team"))
		p1 := writeFile(t, ws, "project-1.yaml", projDoc("two", "team"))
		appPath := writeFile(t, ws, "app.yaml", fixtureApp)

		var shown []map[string]any
		client := newInProcLSP(t, []string{ws}, lspClientOpts{
			DocumentChanges:    boolPtr(false), // verify read-only host still receives candidate open actions
			ShowDocument:       boolPtr(true),
			CodeActionLiterals: boolPtr(true),
			ServerRequest: func(msg map[string]any) (any, error) {
				if msg["method"] == "window/showDocument" {
					shown = append(shown, msg["params"].(map[string]any))
					return map[string]any{"success": true}, nil
				}
				return nil, fmt.Errorf("unexpected server request: %s", msg["method"])
			},
		})
		client.Open(appPath, fixtureApp, 1)
		client.WaitDiagnostics(appPath, 1, "workspace")

		start := strings.Index(fixtureApp, "project: team") + len("project: ")
		pos := positionUTF16(fixtureApp, start+1)
		acts := mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appPath)},
			"range":        map[string]any{"start": pos, "end": pos},
			"context":      map[string]any{"diagnostics": []any{}, "only": []string{candKind}},
		})["result"])
		if len(acts) != 2 {
			t.Fatalf("expected 2 candidate actions, got %d (%v)", len(acts), acts)
		}
		for _, a := range acts {
			if a["command"].(map[string]any)["command"] != candCmd || a["edit"] != nil {
				t.Fatalf("invalid candidate action: %v", a)
			}
			// codeAction/resolve must have zero side effects.
			res := client.Request("codeAction/resolve", a)
			if res["error"] != nil {
				t.Fatalf("resolve failed: %v", res)
			}
		}
		if len(shown) != 0 {
			t.Fatalf("codeAction/resolve must not invoke window/showDocument")
		}
		for _, a := range acts {
			ex := client.Request("workspace/executeCommand", a["command"])
			if ex["error"] != nil {
				t.Fatalf("execute candidate failed: %v", ex)
			}
		}
		_ = client.RequestSettled("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": fileURI(appPath)}})
		if len(shown) != 2 {
			t.Fatalf("expected 2 window/showDocument calls, got %d", len(shown))
		}
		gotURIs := []string{shown[0]["uri"].(string), shown[1]["uri"].(string)}
		wantURIs := []string{fileURI(p0), fileURI(p1)}
		sort.Strings(gotURIs)
		sort.Strings(wantURIs)
		if !reflect.DeepEqual(gotURIs, wantURIs) {
			t.Fatalf("showDocument URIs=%v want=%v", gotURIs, wantURIs)
		}

		// Mutate source buffer; old action must fail with STALE_INPUT.
		client.Change(appPath, fixtureApp+"# edited\n", 2)
		client.WaitDiagnostics(appPath, 2, "workspace")
		stale := client.Request("workspace/executeCommand", acts[0]["command"])
		if stale["error"] == nil || stale["error"].(map[string]any)["data"].(map[string]any)["reasonCode"] != "STALE_INPUT" {
			t.Fatalf("expected STALE_INPUT on mutated source, got %v", stale)
		}
		if code := client.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}

		// Host without window/showDocument support returns explicit fallback message.
		cNoShow := newInProcLSP(t, []string{ws}, lspClientOpts{
			DocumentChanges:    boolPtr(false),
			ShowDocument:       boolPtr(false),
			CodeActionLiterals: boolPtr(true),
		})
		cNoShow.Open(appPath, fixtureApp, 1)
		cNoShow.WaitDiagnostics(appPath, 1, "workspace")
		noShowActs := mapSlice(cNoShow.RequestSettled("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appPath)},
			"range":        map[string]any{"start": pos, "end": pos},
			"context":      map[string]any{"diagnostics": []any{}, "only": []string{candKind}},
		})["result"])
		if len(noShowActs) == 0 {
			t.Fatalf("expected candidate action on no-showDocument host")
		}
		ex := cNoShow.Request("workspace/executeCommand", noShowActs[0]["command"])
		resObj := ex["result"].(map[string]any)
		if resObj["location"] == nil || !strings.Contains(fmt.Sprint(resObj["message"]), "Candidate binding is unproven") {
			t.Fatalf("unexpected fallback result: %v", resObj)
		}
		if code := cNoShow.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}
	})

	// 2. Configuration version pins (v1 CRLF/emoji + v2 renderProfiles byte preservation + forged/stale/closed refusals).
	t.Run("configuration-version-pins-v1-and-v2", func(t *testing.T) {
		ws := realTempDir(t)
		appPath := writeFile(t, ws, "app.yaml", fixtureApp)
		cfgPath := writeFile(t, ws, ".argocd-ls.yaml", fixtureConfig)

		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(appPath, fixtureApp, 1)
		client.WaitDiagnostics(appPath, 1, "workspace")

		// v2 config with renderProfiles and comment: only targetVersion scalar changes.
		v2Text := "schemaVersion: 2\ntargetVersion: \"3.5.6\" # retain target comment\nrenderProfiles:\n  dev:\n    chart: charts/demo\n    values: [env/common.yaml, env/dev.yaml, env/common.yaml] # exact order\n    releaseName: sample\n    apiVersions: [example.org/v1/Widget]\n"
		client.Notify("workspace/didChangeConfiguration", map[string]any{"settings": map[string]any{"targetVersion": "3.0.0"}})
		client.Open(cfgPath, v2Text, 7)
		client.WaitDiagnostics(cfgPath, 7, "workspace")

		var pinAction map[string]any
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			acts := mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
				"textDocument": map[string]any{"uri": fileURI(cfgPath)},
				"range":        map[string]any{"start": map[string]any{"line": 1, "character": 0}, "end": map[string]any{"line": 2, "character": 0}},
				"context":      map[string]any{"diagnostics": []any{}},
			})["result"])
			for _, a := range acts {
				if data, ok := a["data"].(map[string]any); ok && data["fixCode"] == "FIX_PIN_VERSION" {
					pinAction = a
					break
				}
			}
			if pinAction != nil {
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
		if pinAction == nil {
			t.Fatalf("expected FIX_PIN_VERSION on v2 config")
		}
		// Forged targetVersion must be refused.
		forged := deepCloneMap(pinAction)
		forged["data"].(map[string]any)["newText"] = "targetVersion: \"99.0.0\"\n"
		if fResp := client.Request("codeAction/resolve", forged); fResp["error"] == nil || intFromAny(fResp["error"].(map[string]any)["code"]) != -32801 {
			t.Fatalf("forged pin action must fail with -32801: %v", fResp)
		}
		resolved := client.Request("codeAction/resolve", pinAction)["result"].(map[string]any)
		dc := mapSlice(resolved["edit"].(map[string]any)["documentChanges"])[0]
		if intFromAny(dc["textDocument"].(map[string]any)["version"]) != 7 {
			t.Fatalf("pin edit bound to wrong version: %v", dc)
		}
		edited := applyTextEdits(v2Text, mapSlice(dc["edits"]))
		want := strings.Replace(v2Text, "\"3.5.6\"", "\"3.0.0\"", 1)
		if edited != want {
			t.Fatalf("v2 pin edit did not preserve exact bytes:\ngot:  %q\nwant: %q", edited, want)
		}
		// Closing buffer must refuse old pin action.
		client.CloseDoc(cfgPath)
		if closedResp := client.Request("codeAction/resolve", pinAction); closedResp["error"] == nil || intFromAny(closedResp["error"].(map[string]any)["code"]) != -32801 {
			t.Fatalf("closed config pin resolve expected -32801, got %v", closedResp)
		}
		if code := client.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}
	})
}
