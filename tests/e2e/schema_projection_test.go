package e2e_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

type schemaQueryCase struct {
	ID                  string           `json:"id"`
	Text                string           `json:"text"`
	Marker              string           `json:"marker"`
	Method              string           `json:"method"`
	Labels              []string         `json:"labels"`
	ExactLabels         *[]string        `json:"exactLabels"`
	Forbidden           []string         `json:"forbidden"`
	CandidateLabels     []string         `json:"candidateLabels"`
	DiagnosticCodes     []string         `json:"diagnosticCodes"`
	Contains            []string         `json:"contains"`
	Empty               bool             `json:"empty"`
	Apply               string           `json:"apply"`
	Expected            string           `json:"expected"`
	RangeText           *string          `json:"rangeText"`
	ExpectedDiagnostics []map[string]any `json:"expectedDiagnostics"`
}

func runSchemaQueryFixtureFile(t *testing.T, relPath string, checkContract bool) {
	t.Helper()
	casesPath := filepath.Join(repoRoot, filepath.FromSlash(relPath))
	raw, err := os.ReadFile(casesPath)
	if err != nil {
		t.Fatal(err)
	}
	var cases []schemaQueryCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatalf("%s has zero cases", relPath)
	}
	if checkContract {
		cBytes, err := os.ReadFile(filepath.Join(filepath.Dir(casesPath), "contract.json"))
		if err != nil {
			t.Fatal(err)
		}
		var contract struct {
			SchemaVersion int      `json:"schemaVersion"`
			CaseIDs       []string `json:"caseIds"`
		}
		if err := json.Unmarshal(cBytes, &contract); err != nil {
			t.Fatal(err)
		}
		gotIDs := make([]string, len(cases))
		for i, c := range cases {
			gotIDs[i] = c.ID
		}
		if contract.SchemaVersion != 1 || !reflect.DeepEqual(gotIDs, contract.CaseIDs) {
			t.Fatalf("contract caseIds mismatch: got=%v want=%v", gotIDs, contract.CaseIDs)
		}
	}

	commits := map[string]string{
		"3.0.0": "e98f483bfd5781df2592fef1aeed1148f150d9c9",
		"3.5.6": "c2b1e3017e2cec86b122172e861dcd026453ae44",
	}
	versions := []string{"3.0.0", "3.5.6"}
	snippetModes := []bool{false, true}
	if testing.Short() {
		versions = []string{"3.5.6"}
	}

	for _, ver := range versions {
		for _, snippets := range snippetModes {
			ver, snippets := ver, snippets
			modeName := "plain"
			if snippets {
				modeName = "snippets"
			}
			t.Run(ver+"-"+modeName, func(t *testing.T) {
				t.Parallel()
				ws := realTempDir(t)
				writeFile(t, ws, ".argocd-ls.yaml", "schemaVersion: 1\ntargetVersion: \""+ver+"\"\n")
				inputPath := filepath.Join(ws, "input.yaml")
				client := newInProcLSP(t, []string{ws}, lspClientOpts{Snippets: boolPtr(snippets)})
				rev := 0
				for _, c := range cases {
					marker := c.Marker
					if marker == "" {
						marker = "|"
					}
					idx := strings.Index(c.Text, marker)
					if idx < 0 {
						t.Fatalf("%s: marker %q missing", c.ID, marker)
					}
					plain := strings.Replace(c.Text, marker, "", 1)
					rev++
					if rev == 1 {
						client.Open(inputPath, plain, rev)
					} else {
						client.Change(inputPath, plain, rev)
					}
					diags := client.WaitDiagnostics(inputPath, rev, "workspace")
					method := c.Method
					if method == "" {
						method = "completion"
					}
					resp := client.Request("textDocument/"+method, map[string]any{
						"textDocument": map[string]any{"uri": fileURI(inputPath)},
						"position":     positionUTF16(plain, idx),
					})
					if resp["error"] != nil {
						t.Fatalf("%s/%s: error=%v", ver, c.ID, resp["error"])
					}

					if len(c.ExpectedDiagnostics) > 0 {
						obs := make([]map[string]any, 0, len(diags))
						for _, d := range diags {
							item := map[string]any{}
							for _, k := range []string{"uri", "range", "code", "source", "severity"} {
								v := d[k]
								if k == "uri" && v == fileURI(inputPath) {
									v = "$INPUT"
								}
								item[k] = v
							}
							obs = append(obs, item)
						}
						if !reflect.DeepEqual(obs, c.ExpectedDiagnostics) {
							t.Fatalf("%s/%s exactDiagnostics got=%#v want=%#v", ver, c.ID, obs, c.ExpectedDiagnostics)
						}
						// Verify CLI check agrees on analysisComplete and exit code.
						effWS := realTempDir(t)
						writeFile(t, effWS, ".argocd-ls.yaml", "schemaVersion: 1\ntargetVersion: \""+ver+"\"\n")
						writeFile(t, effWS, "input.yaml", plain)
						ec, out, _ := runCLIInProc("check", "--root", effWS, "--format", "json")
						var rep map[string]any
						if err := json.Unmarshal(out, &rep); err != nil {
							t.Fatal(err)
						}
						wantExit := 0
						for _, d := range c.ExpectedDiagnostics {
							if intFromAny(d["severity"]) == 1 {
								wantExit = 1
							}
						}
						if rep["analysisComplete"] != true || intFromAny(rep["resourcesAnalyzed"]) != 1 || ec != wantExit {
							t.Fatalf("%s/%s CLI parity failed: exit=%d want=%d rep=%v", ver, c.ID, ec, wantExit, rep)
						}
					}

					if method == "hover" {
						if c.Empty {
							if resp["result"] != nil {
								t.Fatalf("%s/%s expected nil hover, got %v", ver, c.ID, resp["result"])
							}
							continue
						}
						resMap, _ := resp["result"].(map[string]any)
						val, _ := resMap["contents"].(map[string]any)["value"].(string)
						if strings.Contains(val, "<nil>") {
							t.Fatalf("%s/%s invented <nil> in hover: %s", ver, c.ID, val)
						}
						for _, sub := range c.Contains {
							want := strings.ReplaceAll(strings.ReplaceAll(sub, "$TARGET", ver), "$COMMIT", commits[ver])
							if !strings.Contains(val, want) {
								t.Fatalf("%s/%s hover missing %q: %s", ver, c.ID, want, val)
							}
						}
						continue
					}

					items := mapSlice(resp["result"])
					labelSet := map[string]bool{}
					labels := make([]string, 0, len(items))
					for _, item := range items {
						lbl := item["label"].(string)
						labelSet[lbl] = true
						labels = append(labels, lbl)
						fmtVal := 1
						if v, ok := item["insertTextFormat"]; ok {
							fmtVal = intFromAny(v)
						}
						newText := ""
						if te, ok := item["textEdit"].(map[string]any); ok {
							newText, _ = te["newText"].(string)
						}
						if fmtVal != 1 || strings.Contains(newText, "${") {
							t.Fatalf("%s/%s non-plain completion item: %v", ver, c.ID, item)
						}
					}
					if c.Empty && len(items) != 0 {
						t.Fatalf("%s/%s expected empty completions, got %v", ver, c.ID, labels)
					}
					for _, want := range c.Labels {
						if !labelSet[want] {
							t.Fatalf("%s/%s missing label %q (got=%v)", ver, c.ID, want, labels)
						}
					}
					for _, forbid := range c.Forbidden {
						if labelSet[forbid] {
							t.Fatalf("%s/%s forbidden label %q present", ver, c.ID, forbid)
						}
					}
					if c.ExactLabels != nil {
						wantSorted := append([]string(nil), (*c.ExactLabels)...)
						gotSorted := append([]string(nil), labels...)
						sort.Strings(wantSorted)
						sort.Strings(gotSorted)
						if !reflect.DeepEqual(gotSorted, wantSorted) {
							t.Fatalf("%s/%s exactLabels got=%v want=%v", ver, c.ID, gotSorted, wantSorted)
						}
					}
					for _, dc := range c.DiagnosticCodes {
						if !hasDiagCode(diags, dc) {
							t.Fatalf("%s/%s missing expected diagnostic %s", ver, c.ID, dc)
						}
					}
					if c.Apply != "" {
						var chosen map[string]any
						for _, item := range items {
							if item["label"] == c.Apply {
								chosen = item
								break
							}
						}
						if chosen == nil || chosen["textEdit"] == nil {
							t.Fatalf("%s/%s missing textEdit for %q", ver, c.ID, c.Apply)
						}
						te := chosen["textEdit"].(map[string]any)
						rng := te["range"].(map[string]any)
						a := offsetUTF16(plain, rng["start"].(map[string]any))
						b := offsetUTF16(plain, rng["end"].(map[string]any))
						if c.RangeText != nil && plain[a:b] != *c.RangeText {
							t.Fatalf("%s/%s rangeText got=%q want=%q", ver, c.ID, plain[a:b], *c.RangeText)
						}
						actual := plain[:a] + te["newText"].(string) + plain[b:]
						if actual != c.Expected {
							t.Fatalf("%s/%s applied bytes mismatch:\ngot:  %q\nwant: %q", ver, c.ID, actual, c.Expected)
						}
						rev++
						client.Change(inputPath, actual, rev)
						afterDiags := client.WaitDiagnostics(inputPath, rev, "workspace")
						if hasDiagCode(afterDiags, "YAML_PROJECTION_INCOMPLETE") {
							t.Fatalf("%s/%s applied edit broke projection: %v", ver, c.ID, afterDiags)
						}
					}
				}
				if code := client.Close(); code != 0 {
					t.Fatalf("close exit=%d", code)
				}
			})
		}
	}
}

func TestSchemaQueryContracts(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", map[string]any{"fixtures": []string{
		"tests/fixtures/contracts/schema-query/cases.json",
		"tests/schema-query-repair-cases.json",
		"tests/schema-query-boundary-cases.json",
	}})

	t.Run("core-contract", func(t *testing.T) {
		runSchemaQueryFixtureFile(t, "tests/fixtures/contracts/schema-query/cases.json", true)
	})
	t.Run("repair-cases", func(t *testing.T) {
		runSchemaQueryFixtureFile(t, "tests/schema-query-repair-cases.json", false)
	})
	t.Run("boundary-cases", func(t *testing.T) {
		runSchemaQueryFixtureFile(t, "tests/schema-query-boundary-cases.json", false)
	})
}

func TestAliasProjectionAndDepthRecovery(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", map[string]any{"fixture": "tests/alias-projection-cases.json"})

	// 1. All CLI alias/merge projection cases from tests/alias-projection-cases.json.
	t.Run("alias-projection-cli", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(repoRoot, "tests", "alias-projection-cases.json"))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Cases []struct {
				ID                 string   `json:"id"`
				Text               string   `json:"text"`
				ScalarBytes        int      `json:"scalarBytes"`
				ExpectedCodes      []string `json:"expectedCodes"`
				Resources          int      `json:"resources"`
				ProjectionComplete bool     `json:"projectionComplete"`
			} `json:"cases"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		cfg356 := strings.Replace(fixtureConfig, "3.0.0", "3.5.6", 1)
		for _, tc := range doc.Cases {
			ws := realTempDir(t)
			text := tc.Text
			if tc.ScalarBytes > 0 {
				text = strings.ReplaceAll(text, "SCALAR_BOUNDARY_VALUE", strings.Repeat("x", tc.ScalarBytes))
			}
			writeFile(t, ws, ".argocd-ls.yaml", cfg356)
			writeFile(t, ws, "project.yaml", fixtureProj)
			writeFile(t, ws, "input.yaml", text)
			ec, out, _ := runCLIInProc("check", "--root", ws, "--format", "json")
			var rep map[string]any
			if err := json.Unmarshal(out, &rep); err != nil {
				t.Fatalf("%s unmarshal: %v", tc.ID, err)
			}
			wantExit := 0
			if !tc.ProjectionComplete {
				wantExit = 2
			} else {
				for _, c := range tc.ExpectedCodes {
					if c != "SCHEMA_UNKNOWN_FIELD" {
						wantExit = 1
						break
					}
				}
			}
			wantFiles := 2
			if tc.ProjectionComplete {
				wantFiles = 3
			}
			gotCodes := []string{}
			for _, d := range mapSlice(rep["diagnostics"]) {
				gotCodes = append(gotCodes, d["code"].(string))
			}
			sort.Strings(gotCodes)
			wantCodes := append([]string{}, tc.ExpectedCodes...)
			sort.Strings(wantCodes)
			if ec != wantExit || rep["analysisComplete"] != tc.ProjectionComplete ||
				len(mapSlice(rep["configurationErrors"])) != 0 ||
				intFromAny(rep["resourcesAnalyzed"]) != tc.Resources+1 ||
				intFromAny(rep["filesAnalyzed"]) != wantFiles ||
				!reflect.DeepEqual(gotCodes, wantCodes) {
				t.Fatalf("%s failed: exit=%d(want %d) complete=%v(want %v) res=%v files=%v codes=%v(want %v)",
					tc.ID, ec, wantExit, rep["analysisComplete"], tc.ProjectionComplete, rep["resourcesAnalyzed"], rep["filesAnalyzed"], gotCodes, wantCodes)
			}
		}
	})

	// 2. Derived declaration guards and CRLF/UTF-16 sibling edits over LSP.
	t.Run("alias-provenance-lsp-and-depth-recovery", func(t *testing.T) {
		ws := realTempDir(t)
		writeFile(t, ws, ".argocd-ls.yaml", strings.Replace(fixtureConfig, "3.0.0", "3.5.6", 1))
		writeFile(t, ws, "project.yaml", fixtureProj)
		// CRLF with non-BMP emoji (\U0001f600) and alias-derived project + exact typo sibling.
		aliasText := "# \u4e2d\u6587 \U0001f600\r\napiVersion: argoproj.io/v1alpha1\r\nkind: Application\r\nmetadata:\r\n  name: &p team\r\nspec:\r\n  project: *p\r\n  destin: {server: https://kubernetes.default.svc, namespace: default}\r\n  source: {repoURL: https://example.org/repo}\r\n"
		appPath := writeFile(t, ws, "app.yaml", aliasText)

		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(appPath, aliasText, 1)
		diags := client.WaitDiagnostics(appPath, 1, "workspace")
		if !hasDiagCode(diags, "SCHEMA_UNKNOWN_FIELD") {
			t.Fatalf("expected SCHEMA_UNKNOWN_FIELD on exact sibling, got %v", diags)
		}
		// Exact sibling field-name quickfix should still work and preserve CRLF + emoji.
		off := strings.Index(aliasText, "destin:")
		acts := mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appPath)},
			"range":        map[string]any{"start": positionUTF16(aliasText, off), "end": positionUTF16(aliasText, off+6)},
			"context":      map[string]any{"diagnostics": []any{}},
		})["result"])
		var fix map[string]any
		for _, a := range acts {
			if data, ok := a["data"].(map[string]any); ok && data["fixCode"] == "FIX_FIELD_NAME" {
				fix = a
				break
			}
		}
		if fix == nil {
			t.Fatalf("expected FIX_FIELD_NAME on exact sibling beside alias, got %v", acts)
		}
		resolved := client.Request("codeAction/resolve", fix)["result"].(map[string]any)
		docChange := mapSlice(resolved["edit"].(map[string]any)["documentChanges"])[0]
		updated := applyTextEdits(aliasText, mapSlice(docChange["edits"]))
		wantUpdated := strings.Replace(aliasText, "destin:", "destination:", 1)
		if updated != wantUpdated {
			t.Fatalf("exact CRLF/UTF-16 sibling edit mismatch:\ngot:  %q\nwant: %q", updated, wantUpdated)
		}

		// Deep nesting triggers parser depth budget refusal, then same session recovers cleanly.
		var deep strings.Builder
		deep.WriteString("apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: deep}\nspec:\n")
		for i := 0; i < 300; i++ {
			deep.WriteString(strings.Repeat("  ", i+1))
			deep.WriteString("x:\n")
		}
		client.Change(appPath, deep.String(), 2)
		deepDiags := client.WaitDiagnostics(appPath, 2, "workspace")
		if len(deepDiags) == 0 {
			t.Fatalf("expected depth/incomplete diagnostic on 300-deep YAML")
		}
		client.Change(appPath, fixtureApp, 3)
		recovered := client.WaitDiagnostics(appPath, 3, "workspace")
		if len(recovered) != 0 {
			t.Fatalf("expected clean recovery after deep YAML, got %v", recovered)
		}
		if code := client.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}
	})
}
