package e2e_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/cli"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("simulated stdout write error")
}

func pidAlive(pid int) bool {
	if runtime.GOOS == "windows" {
		out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/FO", "CSV", "/NH").Output()
		if err != nil {
			return false
		}
		return strings.Contains(string(out), fmt.Sprintf(`"%d"`, pid))
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "stat=").Output()
	if err != nil {
		return false
	}
	s := strings.TrimSpace(string(out))
	return s != "" && !strings.HasPrefix(s, "Z")
}

func TestSubprocessRenderProcessBoundaries(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-process", nil)

	modes := []string{"parent-exit", "output", "nonzero"}
	if !testing.Short() {
		modes = append(modes, "deadline")
	}
	for _, mode := range modes {
		mode := mode
		t.Run("helper-"+mode, func(t *testing.T) {
			t.Parallel()
			dir := realTempDir(t)
			root := filepath.Join(dir, "workspace")
			chart := filepath.Join(root, "chart")
			writeFile(t, chart, "Chart.yaml", "apiVersion: v2\nname: native-helper\nversion: 0.1.0\n")
			marker := filepath.Join(dir, "child-heartbeat")
			pidsFile := filepath.Join(dir, "pids.json")
			stopFile := filepath.Join(dir, "stop")
			defer func() { _ = os.WriteFile(stopFile, []byte("stop"), 0o600) }()

			env := []string{
				"CD_HELPER_MODE=" + mode,
				"CD_HELPER_CHILD=" + marker,
				"CD_HELPER_PIDS=" + pidsFile,
				"CD_HELPER_STOP=" + stopFile,
			}
			ec, stdout, _ := runCLISubprocess(t, "", env,
				"render-check", "--root", root, "--chart", chart,
				"--helm-binary", nativeHelperBin, "--output", filepath.Join(dir, "generated"), "--format", "json")
			wantExit := 2
			if mode == "deadline" {
				wantExit = 3
			}
			if ec != wantExit {
				t.Fatalf("%s exit=%d want=%d stdout=%s", mode, ec, wantExit, string(stdout))
			}
			var r map[string]any
			if err := json.Unmarshal(stdout, &r); err != nil {
				t.Fatalf("%s unmarshal: %v", mode, err)
			}
			if r["analysisComplete"] != false || len(mapSlice(r["configurationErrors"])) == 0 {
				t.Fatalf("%s expected incomplete with config error: %v", mode, r)
			}
			tool, _ := r["renderer"].(map[string]any)
			if !strings.Contains(fmt.Sprint(tool["stdout"]), "renderer-started") ||
				!strings.Contains(fmt.Sprint(tool["stderr"]), "renderer-stderr") {
				t.Fatalf("%s missing raw renderer output: %v", mode, tool)
			}
			if mode == "nonzero" && intFromAny(tool["exit"]) != 7 {
				t.Fatalf("nonzero exit=%v want=7", tool["exit"])
			}
			before, _ := os.ReadFile(marker)
			time.Sleep(250 * time.Millisecond)
			after, _ := os.ReadFile(marker)
			if !bytes.Equal(before, after) {
				t.Fatalf("%s child process kept writing heartbeat after render-check returned", mode)
			}
			if mode != "nonzero" {
				rawPids, err := os.ReadFile(pidsFile)
				if err != nil {
					t.Fatalf("%s missing pids.json: %v", mode, err)
				}
				var pids []int
				if err := json.Unmarshal(rawPids, &pids); err != nil || len(pids) != 2 {
					t.Fatalf("%s unexpected pids: %s", mode, string(rawPids))
				}
				for _, pid := range pids {
					if pidAlive(pid) {
						t.Fatalf("%s descendant pid %d still alive after cleanup", mode, pid)
					}
				}
			}
		})
	}

	// Render vs direct check parity (JSON + human, warning, warning-strict, schema-error).
	for _, tc := range []struct {
		name     string
		mode     string
		flags    []string
		wantExit int
		wantCode string
	}{
		{"render-warning", "application", nil, 0, "SCHEMA_UNKNOWN_FIELD"},
		{"render-warning-strict", "application", []string{"--warnings-as-errors"}, 1, "SCHEMA_UNKNOWN_FIELD"},
		{"render-schema-error", "application-error", nil, 1, "SCHEMA_TYPE"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := realTempDir(t)
			root := filepath.Join(dir, "workspace")
			chart := filepath.Join(root, "chart")
			writeFile(t, root, ".argocd-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.0.0\"\n")
			writeFile(t, chart, "Chart.yaml", "apiVersion: v2\nname: native-helper\nversion: 0.1.0\n")
			genDir := filepath.Join(dir, "generated")
			genFile := filepath.Join(genDir, "generated.yaml")
			env := []string{
				"CD_HELPER_MODE=" + tc.mode,
				"CD_HELPER_CHILD=" + filepath.Join(dir, "child"),
				"CD_HELPER_PIDS=" + filepath.Join(dir, "pids.json"),
				"CD_HELPER_STOP=" + filepath.Join(dir, "stop"),
			}
			rArgs := append([]string{"render-check", "--root", root, "--chart", chart, "--helm-binary", nativeHelperBin, "--output", genDir, "--format", "json"}, tc.flags...)
			rExit, rOut, rErr := runCLISubprocess(t, "", env, rArgs...)
			cArgs := append([]string{"check", "--root", genDir, "--file", genFile, "--target-version", "3.0.0", "--format", "json"}, tc.flags...)
			cExit, cOut, cErr := runCLISubprocess(t, "", env, cArgs...)
			if rExit != tc.wantExit || cExit != tc.wantExit || len(rErr) != 0 || len(cErr) != 0 {
				t.Fatalf("parity exit mismatch: render=%d check=%d want=%d", rExit, cExit, tc.wantExit)
			}
			var rJSON, cJSON map[string]any
			if err := json.Unmarshal(rOut, &rJSON); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(cOut, &cJSON); err != nil {
				t.Fatal(err)
			}
			if rJSON["inputSource"] != "helm-generated" || cJSON["inputSource"] != "filesystem" {
				t.Fatalf("inputSource mismatch")
			}
			if !hasDiagCode(mapSlice(rJSON["diagnostics"]), tc.wantCode) {
				t.Fatalf("missing expected diagnostic %s", tc.wantCode)
			}
			hArgs := append([]string{"render-check", "--root", root, "--chart", chart, "--helm-binary", nativeHelperBin, "--output", genDir, "--format", "human"}, tc.flags...)
			hExit, hOut, hErr := runCLISubprocess(t, "", env, hArgs...)
			if hExit != tc.wantExit || len(hErr) != 0 || !strings.Contains(string(hOut), tc.wantCode) || !strings.Contains(string(hOut), "analysisComplete=true") {
				t.Fatalf("human render output mismatch: exit=%d out=%s", hExit, string(hOut))
			}
		})
	}

	// Actual stdout write failure must return exit 2 (output_failure_e2e).
	t.Run("stdout-write-failure-exit-2", func(t *testing.T) {
		var inprocStderr bytes.Buffer
		ec := cli.RunWithOptions([]string{"version", "--json"}, failingWriter{}, &inprocStderr, cli.Options{SchemaCache: sharedSchemas})
		if ec != 2 || !strings.Contains(inprocStderr.String(), "simulated stdout write error") {
			t.Fatalf("in-process stdout write failure expected exit 2, got exit=%d stderr=%s", ec, inprocStderr.String())
		}
		if runtime.GOOS == "linux" {
			devFull, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
			if err != nil {
				t.Fatalf("open /dev/full: %v", err)
			}
			defer devFull.Close()
			cmd := exec.Command(e2eBinary, "version", "--json")
			cmd.Stdout = devFull
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			err = cmd.Run()
			ee, ok := err.(*exec.ExitError)
			if !ok || ee.ExitCode() != 2 || !strings.Contains(strings.ToLower(stderr.String()), "no space left on device") {
				t.Fatalf("/dev/full stdout expected exit 2 with no space left on device, got err=%v stderr=%s", err, stderr.String())
			}
		}
	})
}

func TestRetainedInputBudgets(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", nil)

	const (
		fileLimit = 5 * 1024 * 1024
		cfg356    = "schemaVersion: 1\ntargetVersion: \"3.5.6\"\n"
		appBase   = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: item}\nspec:\n  project: default\n  source: {repoURL: https://example.test/repo, path: app}\n  destination: {server: local}\n"
	)

	// Single oversized file (>5 MiB) triggers budget refusal on CLI and LSP, and LSP recovers on replacement/reopen.
	t.Run("single-file-budget-refusal-and-recovery", func(t *testing.T) {
		oversized := appBase + "#" + strings.Repeat("x", fileLimit-len(appBase)+64) + "\n"
		cliWS := realTempDir(t)
		writeFile(t, cliWS, ".argocd-ls.yaml", cfg356)
		bigPath := writeFile(t, cliWS, "big.yaml", oversized)

		ec, out, _ := runCLIInProc("check", "--root", cliWS, "--file", bigPath, "--format", "json")
		if ec != 2 {
			t.Fatalf("oversized CLI file expected exit 2, got %d", ec)
		}
		var rep map[string]any
		if err := json.Unmarshal(out, &rep); err != nil {
			t.Fatal(err)
		}
		errs := mapSlice(rep["configurationErrors"])
		if rep["analysisComplete"] != false || len(errs) != 1 || errs[0]["code"] != "INPUT_INCOMPLETE" || !strings.Contains(fmt.Sprint(errs[0]["message"]), "exceeds input budget") {
			t.Fatalf("unexpected oversized CLI report: %v", rep)
		}

		ws := realTempDir(t)
		writeFile(t, ws, ".argocd-ls.yaml", cfg356)
		appPath := writeFile(t, ws, "app.yaml", appBase)

		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(appPath, appBase, 1)
		client.WaitDiagnostics(appPath, 1, "workspace")
		// Exceeding per-file buffer budget emits INPUT_BUDGET_EXCEEDED and hides old hover.
		client.Change(appPath, oversized, 2)
		ds := client.WaitDiagnostics(appPath, 2, "workspace")
		if !hasDiagCode(ds, "INPUT_BUDGET_EXCEEDED") {
			t.Fatalf("expected INPUT_BUDGET_EXCEEDED on oversized buffer, got %v", ds)
		}
		hoverRefused := client.Request("textDocument/hover", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appPath)},
			"position":     map[string]any{"line": 5, "character": 12},
		})
		if hoverRefused["error"] == nil {
			t.Fatalf("expected refused hover while buffer unavailable, got %v", hoverRefused)
		}
		// Incremental edit cannot restore a refused buffer.
		client.ChangeRange(appPath, 3, map[string]any{
			"start": map[string]any{"line": 0, "character": 0},
			"end":   map[string]any{"line": 0, "character": 0},
		}, "#")
		if !hasDiagCode(client.WaitDiagnostics(appPath, 3, "workspace"), "INPUT_BUDGET_EXCEEDED") {
			t.Fatalf("incremental edit must not restore refused buffer")
		}
		// Full replacement recovers cleanly.
		client.Change(appPath, appBase, 4)
		recovered := client.WaitDiagnostics(appPath, 4, "workspace")
		if hasDiagCode(recovered, "INPUT_BUDGET_EXCEEDED") || !hasDiagCode(recovered, "CD_PROJECT_NAMESPACE_UNBOUND") {
			t.Fatalf("full replacement did not recover: %v", recovered)
		}
		client.CloseDoc(appPath)
		client.Open(appPath, appBase, 20)
		if !hasDiagCode(client.WaitDiagnostics(appPath, 20, "workspace"), "CD_PROJECT_NAMESPACE_UNBOUND") {
			t.Fatalf("close-reopen did not restore clean state")
		}
		if code := client.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}
	})
}

func TestRealHelm3AndHelm4Integration(t *testing.T) {
	helm3 := os.Getenv("ARGOCD_TEST_HELM3")
	helm4 := os.Getenv("ARGOCD_TEST_HELM4")
	required := os.Getenv("ARGOCD_TEST_HELM_REQUIRED") == "1"
	if helm3 == "" && helm4 == "" {
		if required {
			t.Fatal("ARGOCD_TEST_HELM_REQUIRED=1 but ARGOCD_TEST_HELM3 / ARGOCD_TEST_HELM4 are unset")
		}
		t.Skip("real Helm binaries not provided (set ARGOCD_TEST_HELM3 / ARGOCD_TEST_HELM4)")
	}
	if required && (helm3 == "" || helm4 == "") {
		t.Fatalf("ARGOCD_TEST_HELM_REQUIRED=1 requires both ARGOCD_TEST_HELM3 (%q) and ARGOCD_TEST_HELM4 (%q)", helm3, helm4)
	}
	recordTest(t, "subprocess-helm", map[string]any{"helm3": helm3 != "", "helm4": helm4 != ""})

	const templateYAML = "apiVersion: argoproj.io/v1alpha1\n" +
		"kind: Application\n" +
		"metadata:\n" +
		"  name: {{ .Release.Name }}-{{ .Values.environment }}\n" +
		"  annotations:\n" +
		"    kube: {{ .Capabilities.KubeVersion.Version | quote }}\n" +
		"    special: {{ .Capabilities.APIVersions.Has \"example.org/v1/Widget\" | quote }}\n" +
		"spec:\n" +
		"  project: default\n" +
		"  source: {repoURL: https://example.org/repo}\n" +
		"  destination: {server: https://kubernetes.default.svc, namespace: {{ .Release.Namespace }}}\n"

	helmTargets := []struct {
		label     string
		bin       string
		verPrefix string
	}{
		{"helm3", helm3, "v3."},
		{"helm4", helm4, "v4."},
	}

	for _, ht := range helmTargets {
		if ht.bin == "" {
			continue
		}
		ht := ht
		t.Run(ht.label, func(t *testing.T) {
			cacheEnv := []string{"XDG_CACHE_HOME=" + realTempDir(t)}

			// 1. Basic real helm render-check catches SCHEMA_TYPE in rendered output (helm_e2e).
			basicWS := realTempDir(t)
			writeFile(t, basicWS, ".argocd-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.0.0\"\n")
			writeFile(t, basicWS, "chart/Chart.yaml", "apiVersion: v2\nname: argocd-e2e\nversion: 0.1.0\n")
			writeFile(t, basicWS, "chart/values.yaml", "project: 42\n")
			writeFile(t, basicWS, "chart/templates/app.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Release.Name }}\nspec:\n  project: {{ .Values.project }}\n  source:\n    repoURL: https://example.org/repo\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: {{ .Release.Namespace }}\n")
			genDir := filepath.Join(realTempDir(t), "generated")
			ec, out, stderr := runCLISubprocess(t, "", cacheEnv,
				"render-check", "--root", basicWS, "--chart", filepath.Join(basicWS, "chart"),
				"--helm-binary", ht.bin, "--output", genDir, "--format", "json")
			if ec != 1 {
				t.Fatalf("basic helm render exit=%d want=1 stderr=%s out=%s", ec, string(stderr), string(out))
			}
			var rep map[string]any
			if err := json.Unmarshal(out, &rep); err != nil {
				t.Fatal(err)
			}
			if rep["analysisComplete"] != true || !hasDiagCode(mapSlice(rep["diagnostics"]), "SCHEMA_TYPE") {
				t.Fatalf("basic helm render unexpected report: %v", rep)
			}
			rend := rep["renderer"].(map[string]any)
			if !strings.HasPrefix(rend["version"].(string), ht.verPrefix) {
				t.Fatalf("renderer version=%v want prefix %s", rend["version"], ht.verPrefix)
			}

			// 2. Named profiles (schemaVersion 2), ordered --values, legacy defaults, conflict & collision refusals (render_profiles_e2e).
			profWS := realTempDir(t)
			cfgObj := map[string]any{
				"schemaVersion": 2,
				"targetVersion": "3.6.1",
				"renderProfiles": map[string]any{
					"dev":     map[string]any{"chart": "charts/demo", "values": []string{"env/common.yaml", "env/dev.yaml"}, "releaseName": "acceptance", "namespace": "testing", "kubeVersion": "1.31.0", "apiVersions": []string{"example.org/v1/Widget"}},
					"prod":    map[string]any{"chart": "charts/demo", "values": []string{"env/common.yaml", "env/prod.yaml", "env/common.yaml", "env/prod.yaml"}, "releaseName": "acceptance", "namespace": "testing", "kubeVersion": "1.31.0", "apiVersions": []string{"example.org/v1/Widget"}},
					"reverse": map[string]any{"chart": "charts/demo", "values": []string{"env/dev.yaml", "env/common.yaml"}, "releaseName": "acceptance", "namespace": "testing", "kubeVersion": "1.31.0", "apiVersions": []string{"example.org/v1/Widget"}},
				},
			}
			cfgBytes, _ := json.MarshalIndent(cfgObj, "", "  ")
			writeFile(t, profWS, ".argocd-ls.yaml", string(cfgBytes)+"\n")
			writeFile(t, profWS, "charts/demo/Chart.yaml", "apiVersion: v2\nname: profiles\nversion: 0.1.0\n")
			writeFile(t, profWS, "charts/demo/values.yaml", "environment: default\n")
			writeFile(t, profWS, "env/common.yaml", "environment: base\n")
			writeFile(t, profWS, "env/dev.yaml", "environment: dev\n")
			writeFile(t, profWS, "env/prod.yaml", "environment: prod\n")
			tplPath := writeFile(t, profWS, "charts/demo/templates/app.yaml", templateYAML)

			for _, pc := range []struct{ prof, wantEnv string }{
				{"dev", "dev"}, {"prod", "prod"}, {"reverse", "base"},
			} {
				ec, out, stderr := runCLISubprocess(t, "", cacheEnv,
					"render-check", "--root", profWS, "--file", tplPath, "--helm-binary", ht.bin, "--profile", pc.prof, "--format", "json")
				if ec != 0 {
					t.Fatalf("profile %s exit=%d stderr=%s", pc.prof, ec, string(stderr))
				}
				var pr map[string]any
				_ = json.Unmarshal(out, &pr)
				if pr["analysisComplete"] != true || intFromAny(pr["resourcesAnalyzed"]) != 1 {
					t.Fatalf("profile %s incomplete: %v", pc.prof, pr)
				}
				outFile := pr["renderer"].(map[string]any)["output"].(string)
				genText := mustRead(t, outFile)
				if !strings.Contains(genText, "name: acceptance-"+pc.wantEnv) ||
					!strings.Contains(genText, "namespace: testing") ||
					!strings.Contains(genText, `special: "true"`) {
					t.Fatalf("profile %s generated unexpected YAML:\n%s", pc.prof, genText)
				}
			}

			// Ordered --values flags without profile.
			ec, out, stderr = runCLISubprocess(t, "", cacheEnv,
				"render-check", "--root", profWS, "--file", tplPath, "--helm-binary", ht.bin,
				"--values", "env/dev.yaml", "--values", "env/common.yaml", "--format", "json")
			if ec != 0 {
				t.Fatalf("ordered --values exit=%d stderr=%s", ec, string(stderr))
			}
			var ordRep map[string]any
			_ = json.Unmarshal(out, &ordRep)
			if !strings.Contains(mustRead(t, ordRep["renderer"].(map[string]any)["output"].(string)), "name: argo-ls-base") {
				t.Fatalf("ordered --values did not apply later value file")
			}

			// Profile override flags must be explicitly refused with exit 2.
			for _, extra := range [][]string{
				{"--chart", "charts/demo"},
				{"--values", "env/dev.yaml"},
				{"--release-name", "other"},
				{"--namespace", "other"},
				{"--kube-version", "1.30.0"},
				{"--api-version", "other/v1"},
			} {
				args := append([]string{"render-check", "--root", profWS, "--file", tplPath, "--helm-binary", ht.bin, "--profile", "dev", "--format", "json"}, extra...)
				ec, _, errOut := runCLISubprocess(t, "", cacheEnv, args...)
				if ec != 2 || !strings.Contains(strings.ToLower(string(errOut)), "override") {
					t.Fatalf("profile conflict %v expected exit 2 override refusal, got exit=%d stderr=%s", extra, ec, string(errOut))
				}
			}

			// render-cache lists and removes retained directory cleanly.
			ec, out, stderr = runCLISubprocess(t, "", cacheEnv, "render-cache")
			if ec != 0 {
				t.Fatalf("render-cache list exit=%d stderr=%s", ec, string(stderr))
			}
			var cacheList map[string]any
			if err := json.Unmarshal(out, &cacheList); err != nil || len(mapSlice(cacheList["entries"])) == 0 {
				t.Fatalf("render-cache expected entries, got %s", string(out))
			}
			firstDir := mapSlice(cacheList["entries"])[0]["directory"].(string)
			ec, _, stderr = runCLISubprocess(t, "", cacheEnv, "render-cache", "--remove", firstDir)
			if ec != 0 {
				t.Fatalf("render-cache --remove exit=%d stderr=%s", ec, string(stderr))
			}
			if _, err := os.Stat(firstDir); !os.IsNotExist(err) {
				t.Fatalf("render-cache --remove left directory behind: %s", firstDir)
			}
		})
	}
}

func TestNativeBuildPackageAndRelease(t *testing.T) {
	if os.Getenv("ARGOCD_TEST_PACKAGING") != "1" {
		t.Skip("packaging/release E2E disabled (set ARGOCD_TEST_PACKAGING=1 to enable)")
	}
	recordTest(t, "subprocess-packaging", map[string]any{"platform": runtime.GOOS + "/" + runtime.GOARCH})

	platform := runtime.GOOS + "/" + runtime.GOARCH
	work := realTempDir(t)
	fixture := filepath.Join(work, "fixture-repo")
	if err := os.MkdirAll(fixture, 0o755); err != nil {
		t.Fatal(err)
	}

	// Copy non-ignored files from repoRoot into disposable clean Git repo.
	lsOut, err := exec.Command("git", "-C", repoRoot, "ls-files", "--cached", "--others", "--exclude-standard", "-z").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	for _, entry := range bytes.Split(lsOut, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		rel := string(entry)
		src := filepath.Join(repoRoot, filepath.FromSlash(rel))
		info, err := os.Lstat(src)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(fixture, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	gitEnv := append(os.Environ(),
		"GIT_AUTHOR_NAME=Release E2E", "GIT_AUTHOR_EMAIL=fixture@example.invalid",
		"GIT_COMMITTER_NAME=Release E2E", "GIT_COMMITTER_EMAIL=fixture@example.invalid",
		"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z",
	)
	for _, args := range [][]string{
		{"init"},
		{"-c", "core.autocrlf=false", "add", "."},
		{"-c", "commit.gpgsign=false", "commit", "-m", "Synthetic clean release E2E tree"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = fixture
		cmd.Env = gitEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	commitBytes, err := exec.Command("git", "-C", fixture, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.TrimSpace(string(commitBytes))
	version := strings.TrimSpace(mustRead(t, filepath.Join(fixture, "VERSION")))

	runDevtool := func(wantExit int, args ...string) ([]byte, []byte) {
		t.Helper()
		cmd := exec.Command(devtoolBin, args...)
		cmd.Dir = fixture
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		got := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				got = ee.ExitCode()
			} else {
				t.Fatalf("devtool %v: %v", args, err)
			}
		}
		if got != wantExit {
			t.Fatalf("devtool %v exit=%d want=%d\nstdout=%s\nstderr=%s", args, got, wantExit, stdout.String(), stderr.String())
		}
		return stdout.Bytes(), stderr.Bytes()
	}

	// 1. release-version positive and negative controls.
	verOut, _ := runDevtool(0, "release-version", "--root", fixture, "--tag", "v"+version, "--source-commit", commit)
	if strings.TrimSpace(string(verOut)) != "version="+version {
		t.Fatalf("unexpected release-version output: %q", string(verOut))
	}
	runDevtool(2, "release-version", "--root", fixture, "--tag", "v999.0.0", "--source-commit", commit)
	runDevtool(2, "release-version", "--root", fixture, "--tag", "v../escape", "--source-commit", commit)

	// 2. native-build release + ignored files exclusion + dirty/mismatch refusals.
	buildDir := filepath.Join(work, "native-release")
	runDevtool(0, "native-build", "--root", fixture, "--platform", platform, "--output", buildDir, "--mode", "release", "--version", version, "--source-commit", commit)
	manifestPath := filepath.Join(buildDir, "manifest.json")
	var m1 map[string]any
	_ = json.Unmarshal([]byte(mustRead(t, manifestPath)), &m1)

	// Add ignored Go/C files via .git/info/exclude; rebuild must produce identical binarySHA256.
	ignoredPath := filepath.Join(fixture, "cmd", "argocd-ls", "ignored_delivery.go")
	_ = os.WriteFile(ignoredPath, []byte("package main\nfunc init(){println(\"UNCOMMITTED\")}\n"), 0o644)
	excludePath := filepath.Join(fixture, ".git", "info", "exclude")
	origExclude, _ := os.ReadFile(excludePath)
	_ = os.WriteFile(excludePath, append(origExclude, []byte("\n/cmd/argocd-ls/ignored_delivery.go\n")...), 0o644)
	buildDir2 := filepath.Join(work, "native-release-2")
	runDevtool(0, "native-build", "--root", fixture, "--platform", platform, "--output", buildDir2, "--mode", "release", "--version", version, "--source-commit", commit)
	var m2 map[string]any
	_ = json.Unmarshal([]byte(mustRead(t, filepath.Join(buildDir2, "manifest.json"))), &m2)
	if m1["binarySHA256"] != m2["binarySHA256"] {
		t.Fatalf("rebuild with ignored file differed: %v vs %v", m1["binarySHA256"], m2["binarySHA256"])
	}
	_ = os.Remove(ignoredPath)
	_ = os.WriteFile(excludePath, origExclude, 0o644)

	runDevtool(2, "native-build", "--root", fixture, "--platform", "unsupported/amd64", "--output", filepath.Join(work, "bad-plat"))
	runDevtool(2, "native-build", "--root", fixture, "--platform", platform, "--output", filepath.Join(work, "bad-commit"), "--mode", "release", "--version", version, "--source-commit", strings.Repeat("0", 40))

	// 3. Deterministic native-package + archive extraction & execution.
	pkg1 := filepath.Join(work, "pkg-1")
	pkg2 := filepath.Join(work, "pkg-2")
	runDevtool(0, "native-package", "--root", fixture, "--manifest", manifestPath, "--output", pkg1)
	runDevtool(0, "native-package", "--root", fixture, "--manifest", manifestPath, "--output", pkg2)
	var p1, p2 map[string]any
	_ = json.Unmarshal([]byte(mustRead(t, filepath.Join(pkg1, "package.json"))), &p1)
	_ = json.Unmarshal([]byte(mustRead(t, filepath.Join(pkg2, "package.json"))), &p2)
	if p1["archiveSHA256"] != p2["archiveSHA256"] {
		t.Fatalf("native-package archive not deterministic: %v vs %v", p1["archiveSHA256"], p2["archiveSHA256"])
	}
	// Tampered binary hash rejected.
	tampered := deepCloneMap(m1)
	tampered["binarySHA256"] = strings.Repeat("0", 64)
	tamperedBytes, _ := json.Marshal(tampered)
	tamperedManifest := filepath.Join(buildDir, "tampered.json")
	_ = os.WriteFile(tamperedManifest, tamperedBytes, 0o644)
	runDevtool(2, "native-package", "--root", fixture, "--manifest", tamperedManifest, "--output", filepath.Join(work, "tampered-pkg"))

	// 4. release-stage + deterministic staging + 5-platform release-collect + SHA256SUMS + negative controls.
	stage1 := filepath.Join(work, "stage-1")
	stage2 := filepath.Join(work, "stage-2")
	runDevtool(0, "release-stage", "--root", fixture, "--manifest", manifestPath, "--version", version, "--source-commit", commit, "--output", stage1)
	runDevtool(0, "release-stage", "--root", fixture, "--manifest", manifestPath, "--version", version, "--source-commit", commit, "--output", stage2)
	runDevtool(2, "release-stage", "--root", fixture, "--manifest", manifestPath, "--version", version, "--source-commit", commit, "--output", stage1) // existing output refused

	// Execute staged binary directly.
	var stageRec map[string]any
	recMatches, _ := filepath.Glob(filepath.Join(stage1, "release-*.json"))
	_ = json.Unmarshal([]byte(mustRead(t, recMatches[0])), &stageRec)
	stagedBin := filepath.Join(stage1, stageRec["binaryAsset"].(string))
	identOut, err := exec.Command(stagedBin, "version", "--json").Output()
	if err != nil {
		t.Fatalf("execute staged binary: %v", err)
	}
	var liveIdent map[string]any
	_ = json.Unmarshal(identOut, &liveIdent)
	if liveIdent["buildMode"] != "release" || liveIdent["sourceCommit"] != commit || liveIdent["dirty"] != false {
		t.Fatalf("staged binary identity mismatch: %v", liveIdent)
	}

	// Build 5-platform inputs (real current host + synthetic other 4 hosts) and verify release-collect.
	aggInputs := filepath.Join(work, "agg-inputs")
	allPlatforms := []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64"}
	for _, plat := range allPlatforms {
		dst := filepath.Join(aggInputs, strings.ReplaceAll(plat, "/", "-"))
		if plat == platform {
			copyDirFiles(t, stage1, dst)
		} else {
			writeSyntheticReleasePlatform(t, dst, plat, version, commit)
		}
	}
	combined := filepath.Join(work, "combined")
	runDevtool(0, "release-collect", "--root", fixture, "--inputs", aggInputs, "--version", version, "--source-commit", commit, "--output", combined)
	sumLines := strings.Split(strings.TrimSpace(mustRead(t, filepath.Join(combined, "SHA256SUMS"))), "\n")
	if len(sumLines) != 15 {
		t.Fatalf("expected 15 SHA256SUMS entries, got %d", len(sumLines))
	}
	for _, line := range sumLines {
		digest, name, ok := strings.Cut(line, "  ")
		if !ok || name == "SHA256SUMS" || sha256File(t, filepath.Join(combined, name)) != digest {
			t.Fatalf("SHA256SUMS mismatch on %q", line)
		}
	}
	// Missing platform must be refused.
	held := filepath.Join(work, "held-linux-amd64")
	chosen := filepath.Join(aggInputs, "linux-amd64")
	_ = os.Rename(chosen, held)
	runDevtool(2, "release-collect", "--root", fixture, "--inputs", aggInputs, "--version", version, "--source-commit", commit, "--output", filepath.Join(work, "missing-plat"))
	_ = os.Rename(held, chosen)
}

func copyDirFiles(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func writeSyntheticReleasePlatform(t *testing.T, folder, platform, version, commit string) {
	t.Helper()
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	suffix := strings.ReplaceAll(platform, "/", "-")
	root := "argocd-ls-" + version + "-" + suffix
	exe := "argocd-ls"
	asset := root
	archiveName := root + ".tar.gz"
	if strings.HasPrefix(platform, "windows/") {
		exe = "argocd-ls.exe"
		asset = root + ".exe"
		archiveName = root + ".zip"
	}
	bin := []byte("Synthetic aggregate fixture, not a native executable: " + platform)
	ident := map[string]any{
		"product":                "argo-cd",
		"serverVersion":          version,
		"adapterContractVersion": 1,
		"analysisReady":          true,
		"configSchemaVersions":   []int{1, 2},
		"reportSchemaVersions":   []int{1},
		"toolkitVersion":         "fixture",
		"catalogHash":            strings.Repeat("a", 64),
		"sourceCommit":           commit,
		"dirty":                  false,
		"buildMode":              "release",
	}
	provBytes, _ := json.MarshalIndent(map[string]any{
		"identity":     ident,
		"platform":     platform,
		"binarySHA256": sha256Hex(bin),
	}, "", "  ")
	provBytes = append(provBytes, '\n')
	files := map[string][]byte{
		exe:                                bin,
		"LICENSE":                          []byte("fixture license"),
		"NOTICE.txt":                       []byte("fixture notice"),
		"licenses/go/LICENSE":              []byte("fixture Go license"),
		"licenses/go/PATENTS":              []byte("fixture patent grant"),
		"licenses/argo-cd/fixture/LICENSE": []byte("fixture upstream license"),
		"provenance/build.json":            provBytes,
	}
	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	sort.Strings(names)
	var arcBuf bytes.Buffer
	if strings.HasSuffix(archiveName, ".zip") {
		zw := zip.NewWriter(&arcBuf)
		for _, name := range names {
			hdr := &zip.FileHeader{Name: root + "/" + name, Method: zip.Store}
			hdr.SetMode(0o644)
			w, err := zw.CreateHeader(hdr)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write(files[name])
		}
		_ = zw.Close()
	} else {
		gw := gzip.NewWriter(&arcBuf)
		tw := tar.NewWriter(gw)
		for _, name := range names {
			hdr := &tar.Header{Name: root + "/" + name, Mode: 0o644, Size: int64(len(files[name]))}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(tw, bytes.NewReader(files[name]))
		}
		_ = tw.Close()
		_ = gw.Close()
	}
	arcBytes := arcBuf.Bytes()
	digests := map[string]string{}
	for _, name := range names {
		digests[name] = sha256Hex(files[name])
	}
	pkg := map[string]any{
		"platform":            platform,
		"root":                root,
		"archive":             archiveName,
		"archiveSHA256":       sha256Hex(arcBytes),
		"binarySHA256":        sha256Hex(bin),
		"identity":            ident,
		"buildManifestSHA256": sha256Hex(provBytes),
		"files":               digests,
	}
	rec := map[string]any{
		"schemaVersion": 1,
		"product":       "argo-cd",
		"platform":      platform,
		"version":       version,
		"sourceCommit":  commit,
		"binaryAsset":   asset,
		"archiveAsset":  archiveName,
		"package":       pkg,
	}
	recBytes, _ := json.MarshalIndent(rec, "", "  ")
	recBytes = append(recBytes, '\n')
	_ = os.WriteFile(filepath.Join(folder, asset), bin, 0o644)
	_ = os.WriteFile(filepath.Join(folder, archiveName), arcBytes, 0o644)
	_ = os.WriteFile(filepath.Join(folder, "release-"+suffix+".json"), recBytes, 0o644)
}
