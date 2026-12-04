package e2e_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestCLICasesJSON(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-cli", map[string]any{"fixture": "tests/cli-cases.json"})

	raw, err := os.ReadFile(filepath.Join(repoRoot, "tests", "cli-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		ID             string         `json:"id"`
		Args           []string       `json:"args"`
		Exit           int            `json:"exit"`
		Stdout         *string        `json:"stdout"`
		Contains       string         `json:"contains"`
		StderrContains string         `json:"stderrContains"`
		NonEmptyFields []string       `json:"nonEmptyFields"`
		SHA256Fields   []string       `json:"sha256Fields"`
		JSON           map[string]any `json:"json"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("cli-cases.json is empty")
	}
	sha64Re := regexp.MustCompile(`^[0-9a-f]{64}$`)
	ws := realTempDir(t)

	for _, c := range cases {
		t.Run(c.ID, func(t *testing.T) {
			code, stdout, stderr := runCLISubprocess(t, ws, nil, c.Args...)
			if code != c.Exit {
				t.Fatalf("exit=%d want=%d stderr=%s", code, c.Exit, string(stderr))
			}
			if c.Stdout != nil && string(stdout) != *c.Stdout {
				t.Fatalf("stdout=%q want=%q", string(stdout), *c.Stdout)
			}
			if c.Contains != "" && !strings.Contains(string(stdout), c.Contains) {
				t.Fatalf("stdout missing %q: %s", c.Contains, string(stdout))
			}
			if c.StderrContains != "" && !strings.Contains(string(stderr), c.StderrContains) {
				t.Fatalf("stderr missing %q: %s", c.StderrContains, string(stderr))
			}
			if len(c.NonEmptyFields) > 0 || len(c.SHA256Fields) > 0 || len(c.JSON) > 0 {
				var decoded map[string]any
				if err := json.Unmarshal(stdout, &decoded); err != nil {
					t.Fatalf("decode json: %v (stdout=%s)", err, string(stdout))
				}
				for _, k := range c.NonEmptyFields {
					v, ok := decoded[k]
					if !ok || v == nil || v == "" {
						t.Fatalf("missing non-empty field %q in %v", k, decoded)
					}
				}
				for _, k := range c.SHA256Fields {
					s, _ := decoded[k].(string)
					if !sha64Re.MatchString(s) {
						t.Fatalf("field %q=%q is not sha256", k, s)
					}
				}
				for k, want := range c.JSON {
					got, ok := decoded[k]
					if !ok || !reflect.DeepEqual(got, want) {
						t.Fatalf("json[%q]=%#v want=%#v", k, got, want)
					}
				}
			}
		})
	}
}

func TestTargetCasesJSON(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-cli", map[string]any{"fixture": "tests/target-cases.json"})

	raw, err := os.ReadFile(filepath.Join(repoRoot, "tests", "target-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		ID                 string         `json:"id"`
		Args               []string       `json:"args"`
		Exit               int            `json:"exit"`
		Complete           bool           `json:"complete"`
		ConfigurationCodes []string       `json:"configurationCodes"`
		Targets            *[]any         `json:"targets"`
		Target             map[string]any `json:"target"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	ws := realTempDir(t)
	for _, c := range cases {
		t.Run(c.ID, func(t *testing.T) {
			code, stdout, stderr := runCLISubprocess(t, ws, nil, c.Args...)
			if code != c.Exit {
				t.Fatalf("exit=%d want=%d stderr=%s", code, c.Exit, string(stderr))
			}
			var r map[string]any
			if err := json.Unmarshal(stdout, &r); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if r["analysisComplete"] != c.Complete {
				t.Fatalf("analysisComplete=%v want=%v", r["analysisComplete"], c.Complete)
			}
			gotCfgCodes := []string{}
			for _, item := range mapSlice(r["configurationErrors"]) {
				gotCfgCodes = append(gotCfgCodes, item["code"].(string))
			}
			if !reflect.DeepEqual(gotCfgCodes, c.ConfigurationCodes) {
				t.Fatalf("configurationCodes=%v want=%v", gotCfgCodes, c.ConfigurationCodes)
			}
			if intFromAny(r["filesAnalyzed"]) != 0 || intFromAny(r["resourcesAnalyzed"]) != 0 {
				t.Fatalf("expected zero work on empty workspace: %v", r)
			}
			if len(mapSlice(r["diagnostics"])) != 0 {
				t.Fatalf("expected no diagnostics: %v", r["diagnostics"])
			}
			if c.Targets != nil && !reflect.DeepEqual(r["targets"], *c.Targets) {
				t.Fatalf("targets=%#v want=%#v", r["targets"], *c.Targets)
			}
			if c.Target != nil {
				tgts := mapSlice(r["targets"])
				if len(tgts) != 1 {
					t.Fatalf("expected 1 target, got %d", len(tgts))
				}
				for k, want := range c.Target {
					if !reflect.DeepEqual(tgts[0][k], want) {
						t.Fatalf("target[%q]=%#v want=%#v", k, tgts[0][k], want)
					}
				}
			}
		})
	}
}

func TestReadinessAndDefaultAuto(t *testing.T) {
	t.Parallel()
	recordTest(t, "hybrid-cli-lsp", nil)

	// Verify version --json identity and support window against compat/catalog.lock.json.
	catBytes, err := os.ReadFile(filepath.Join(repoRoot, "compat", "catalog.lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cat struct {
		LatestVersion   string `json:"latestVersion"`
		SupportedMajors []int  `json:"supportedMajors"`
		Versions        []struct {
			Version string `json:"version"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(catBytes, &cat); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCLISubprocess(t, "", nil, "version", "--json")
	if code != 0 {
		t.Fatalf("version --json exit=%d stderr=%s", code, string(stderr))
	}
	var identity map[string]any
	if err := json.Unmarshal(stdout, &identity); err != nil {
		t.Fatal(err)
	}
	if identity["analysisReady"] != true || identity["product"] != "argo-cd" || identity["defaultTargetVersion"] != "auto" {
		t.Fatalf("unexpected identity: %v", identity)
	}
	sw, _ := identity["supportedVersions"].(map[string]any)
	if sw["min"] != cat.Versions[0].Version || sw["max"] != cat.LatestVersion || intFromAny(sw["releaseCount"]) != len(cat.Versions) {
		t.Fatalf("support window mismatch: %v", sw)
	}

	const baseCfg = "schemaVersion: 1\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
	type readinessCase struct {
		name           string
		files          map[string]string
		noConfig       bool
		configOverride string
		flags          []string
		wantExit       int
		wantComplete   bool
		wantFiles      int
		wantResources  int
		wantCodes      []string
		wantTargets    map[string]bool
	}
	cases := []readinessCase{
		{name: "clean", files: map[string]string{"app.yaml": fixtureApp, "project.yaml": fixtureProj}, wantExit: 0, wantComplete: true, wantFiles: 3, wantResources: 2, wantCodes: []string{}},
		{name: "schema-error", files: map[string]string{"app.yaml": strings.Replace(fixtureApp, "project: team", "project: 42", 1)}, wantExit: 1, wantComplete: true, wantFiles: 2, wantResources: 1, wantCodes: []string{"SCHEMA_TYPE"}},
		{name: "warning", files: map[string]string{"app.yaml": strings.Replace(fixtureApp, "  project: team", "  mystery: true\n  project: team", 1), "project.yaml": fixtureProj}, wantExit: 0, wantComplete: true, wantFiles: 3, wantResources: 2, wantCodes: []string{"SCHEMA_UNKNOWN_FIELD"}},
		{name: "warning-strict", files: map[string]string{"app.yaml": strings.Replace(fixtureApp, "  project: team", "  mystery: true\n  project: team", 1), "project.yaml": fixtureProj}, flags: []string{"--warnings-as-errors"}, wantExit: 1, wantComplete: true, wantFiles: 3, wantResources: 2, wantCodes: []string{"SCHEMA_UNKNOWN_FIELD"}},
		{name: "domain-error", files: map[string]string{"app.yaml": fixtureApp}, wantExit: 1, wantComplete: true, wantFiles: 2, wantResources: 1, wantCodes: []string{"CD_PROJECT_UNRESOLVED"}},
		{name: "projection", files: map[string]string{"app.yaml": strings.Replace(fixtureApp, "project: team", "project: &x [*x]", 1)}, wantExit: 2, wantComplete: false, wantFiles: 1, wantResources: 0, wantCodes: []string{"YAML_PROJECTION_INCOMPLETE"}},
		{name: "unknown-malformed", files: map[string]string{"app.yaml": "metadata: [\n"}, wantExit: 2, wantComplete: false, wantFiles: 1, wantResources: 0, wantCodes: []string{}},
		{name: "foreign", files: map[string]string{"foreign.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: x}\n"}, wantExit: 0, wantComplete: true, wantFiles: 2, wantResources: 0, wantCodes: []string{}},
		{name: "zero", files: map[string]string{}, noConfig: true, wantExit: 0, wantComplete: true, wantFiles: 0, wantResources: 0, wantCodes: []string{}},
		{name: "mixed", files: map[string]string{"mixed.yaml": fixtureApp + "---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: x}\n", "project.yaml": fixtureProj}, wantExit: 0, wantComplete: true, wantFiles: 3, wantResources: 2, wantCodes: []string{}},
		{name: "file-dependencies", files: map[string]string{"app.yaml": fixtureApp, "project.yaml": fixtureProj}, flags: []string{"--file", "app.yaml"}, wantExit: 0, wantComplete: true, wantFiles: 3, wantResources: 2, wantCodes: []string{}},
		{name: "file-output-filter", files: map[string]string{"app.yaml": fixtureApp, "project.yaml": strings.Replace(fixtureProj, "spec:\n", "spec:\n  mystery: true\n", 1)}, flags: []string{"--file", "app.yaml"}, wantExit: 0, wantComplete: true, wantFiles: 3, wantResources: 2, wantCodes: []string{}},
		{
			name: "scope-partial",
			files: map[string]string{
				"good/app.yaml":     fixtureApp,
				"good/project.yaml": fixtureProj,
				"bad/app.yaml":      strings.Replace(fixtureApp, "project: team", "project: &x [*x]", 1),
			},
			configOverride: baseCfg + "scopes:\n- name: good\n  include: [\"good/**\"]\n- name: bad\n  include: [\"bad/**\"]\n",
			wantExit:       2,
			wantComplete:   false,
			wantFiles:      3,
			wantResources:  2,
			wantCodes:      []string{"YAML_PROJECTION_INCOMPLETE"},
			wantTargets:    map[string]bool{"good": true, "bad": false, "unassigned": true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := realTempDir(t)
			if !tc.noConfig {
				cfg := baseCfg
				if tc.configOverride != "" {
					cfg = tc.configOverride
				}
				writeFile(t, ws, ".argocd-ls.yaml", cfg)
			}
			for rel, body := range tc.files {
				writeFile(t, ws, rel, body)
			}
			args := append([]string{"check", "--root", ws, "--format", "json"}, tc.flags...)
			exitCode, out, errOut := runCLIInProc(args...)
			if exitCode != tc.wantExit {
				t.Fatalf("exit=%d want=%d stderr=%s stdout=%s", exitCode, tc.wantExit, string(errOut), string(out))
			}
			var r map[string]any
			if err := json.Unmarshal(out, &r); err != nil {
				t.Fatal(err)
			}
			if r["analysisComplete"] != tc.wantComplete || intFromAny(r["filesAnalyzed"]) != tc.wantFiles || intFromAny(r["resourcesAnalyzed"]) != tc.wantResources {
				t.Fatalf("envelope mismatch: complete=%v files=%v resources=%v", r["analysisComplete"], r["filesAnalyzed"], r["resourcesAnalyzed"])
			}
			gotCodes := []string{}
			for _, d := range mapSlice(r["diagnostics"]) {
				gotCodes = append(gotCodes, d["code"].(string))
			}
			sort.Strings(gotCodes)
			wantCodes := append([]string{}, tc.wantCodes...)
			sort.Strings(wantCodes)
			if !reflect.DeepEqual(gotCodes, wantCodes) {
				t.Fatalf("codes=%v want=%v", gotCodes, wantCodes)
			}
			wantTargets := tc.wantTargets
			if wantTargets == nil {
				wantTargets = map[string]bool{"root": tc.wantComplete}
			}
			gotTargets := map[string]bool{}
			for _, tgt := range mapSlice(r["targets"]) {
				gotTargets[tgt["scope"].(string)] = tgt["complete"].(bool)
				if tgt["version"] != "auto" || tgt["source"] != "default" {
					t.Fatalf("expected auto/default target, got %v", tgt)
				}
			}
			if !reflect.DeepEqual(gotTargets, wantTargets) {
				t.Fatalf("targets=%v want=%v", gotTargets, wantTargets)
			}
		})
	}

	// Config error cases, explain-config, human summary, and zero-config LSP default auto.
	for _, errCase := range []struct {
		name  string
		files map[string]string
		args  []string
		code  string
	}{
		{"invalid-config", map[string]string{".argocd-ls.yaml": "schemaVersion: 9\n"}, nil, "CONFIG_INVALID"},
		{"unknown-target", nil, []string{"--target-version", "9.9.9"}, "TARGET_UNKNOWN"},
		{"missing-file", nil, []string{"--file", "absent.yaml"}, "INPUT_INCOMPLETE"},
	} {
		t.Run(errCase.name, func(t *testing.T) {
			ws := realTempDir(t)
			for rel, body := range errCase.files {
				writeFile(t, ws, rel, body)
			}
			args := append([]string{"check", "--root", ws, "--format", "json"}, errCase.args...)
			ec, out, _ := runCLIInProc(args...)
			if ec != 2 {
				t.Fatalf("exit=%d want=2", ec)
			}
			var r map[string]any
			if err := json.Unmarshal(out, &r); err != nil {
				t.Fatal(err)
			}
			if r["analysisComplete"] != false || intFromAny(r["resourcesAnalyzed"]) != 0 || intFromAny(r["filesAnalyzed"]) != 0 {
				t.Fatalf("unexpected report: %v", r)
			}
			errs := mapSlice(r["configurationErrors"])
			if len(errs) != 1 || errs[0]["code"] != errCase.code {
				t.Fatalf("configurationErrors=%v want=[%s]", errs, errCase.code)
			}
		})
	}

	ws := realTempDir(t)
	appPath := writeFile(t, ws, "app.yaml", fixtureApp)
	ec, out, _ := runCLIInProc("explain-config", "--root", ws)
	if ec != 0 {
		t.Fatalf("explain-config exit=%d", ec)
	}
	var explain map[string]any
	if err := json.Unmarshal(out, &explain); err != nil {
		t.Fatal(err)
	}
	tgts := mapSlice(explain["targets"])
	if explain["analysisReady"] != true || len(tgts) != 1 || tgts[0]["version"] != "auto" || tgts[0]["source"] != "default" {
		t.Fatalf("unexpected explain-config: %v", explain)
	}

	ec, out, _ = runCLIInProc("check", "--root", ws)
	if ec != 0 || !strings.Contains(string(out), "analysis complete") || strings.Contains(string(out), "analysis incomplete") {
		t.Fatalf("human output unexpected (exit=%d): %s", ec, string(out))
	}

	client := newInProcLSP(t, []string{ws}, lspClientOpts{})
	client.Open(appPath, fixtureApp, 1)
	diags := client.WaitDiagnostics(appPath, 1, "workspace")
	if len(diags) != 1 || intFromAny(diags[0]["severity"]) != 3 {
		t.Fatalf("expected single information diagnostic on zero-config LSP, got %v", diags)
	}
	hover := client.Request("textDocument/hover", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(appPath)},
		"position":     map[string]any{"line": 5, "character": 4},
	})
	hoverBytes, _ := json.Marshal(hover)
	if !strings.Contains(string(hoverBytes), "auto") {
		t.Fatalf("expected auto in hover: %s", string(hoverBytes))
	}
	if code := client.Close(); code != 0 {
		t.Fatalf("LSP close exit=%d", code)
	}
}

func TestWorkspaceScopesAndConfigURIs(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli", nil)

	const app = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: sample\nspec:\n  project: 42\n"
	const cfg = "schemaVersion: 1\ntargetVersion: \"3.0.0\"\nscopes:\n  - name: dev\n    include: [\"dev/**/*.yaml\"]\n    targetVersion: \"3.5.6\"\n  - name: prod\n    include: [\"prod/**/*.yaml\"]\n"

	cases := []struct {
		name        string
		config      string
		args        []string
		wantTargets []string
		wantError   string
		wantDiag    bool
	}{
		{"scope", cfg, []string{"--scope", "dev"}, []string{"3.5.6"}, "", true},
		{"override", cfg, []string{"--scope", "dev", "--target-version", "3.0.0"}, []string{"3.0.0"}, "", true},
		{"file-scope-mismatch", cfg, []string{"--scope", "prod", "--file", "dev/app.yaml"}, nil, "FILE_SCOPE_MISMATCH", false},
		{"unknown-field", cfg + "mystery: true\n", nil, nil, "CONFIG_INVALID", false},
		{"overlap", strings.Replace(cfg, "prod/**/*.yaml", "dev/**/*.yaml", 1), nil, nil, "SCOPE_OVERLAP", false},
		{"unknown-scope", cfg, []string{"--scope", "missing"}, nil, "SCOPE_UNKNOWN", false},
		{"excluded", cfg + "exclude: [\"dev/**\"]\n", []string{"--scope", "dev"}, []string{"3.5.6"}, "", false},
		{"invalid-glob", strings.Replace(cfg, "dev/**/*.yaml", "dev/[", 1), nil, nil, "CONFIG_INVALID", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := realTempDir(t)
			writeFile(t, ws, ".argocd-ls.yaml", tc.config)
			writeFile(t, ws, "dev/app.yaml", app)
			args := append([]string{"check", "--root", ws, "--format", "json"}, tc.args...)
			ec, out, _ := runCLIInProc(args...)
			var r map[string]any
			if err := json.Unmarshal(out, &r); err != nil {
				t.Fatal(err)
			}
			if tc.wantError != "" {
				if ec != 2 || r["analysisComplete"] != false {
					t.Fatalf("expected exit=2 incomplete, got exit=%d report=%v", ec, r)
				}
				errs := mapSlice(r["configurationErrors"])
				if len(errs) == 0 || errs[0]["code"] != tc.wantError {
					t.Fatalf("configurationErrors=%v want=%s", errs, tc.wantError)
				}
				return
			}
			if r["analysisComplete"] != true {
				t.Fatalf("expected complete analysis: %v", r)
			}
			gotVers := []string{}
			for _, tgt := range mapSlice(r["targets"]) {
				gotVers = append(gotVers, tgt["version"].(string))
			}
			if !reflect.DeepEqual(gotVers, tc.wantTargets) {
				t.Fatalf("targets=%v want=%v", gotVers, tc.wantTargets)
			}
			hasSchemaType := hasDiagCode(mapSlice(r["diagnostics"]), "SCHEMA_TYPE")
			if hasSchemaType != tc.wantDiag {
				t.Fatalf("hasSchemaType=%v want=%v diags=%v", hasSchemaType, tc.wantDiag, r["diagnostics"])
			}
		})
	}
}
