package main

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
)

var (
	pinnedTLA2ToolsSHA256        = "60f4f0a3d591b159868005c3a00c76859b4cd709a8a7817a414b6e9380f0875f"
	pinnedCommunityModulesSHA256 = "8271a0f6aeba89b4491c597a19ddf9c08e38405455d767af622d887892f4d71d"
)

type tlaModelCase struct {
	Name          string
	Config        string
	Spec          string
	CheckDeadlock bool
}

type tlaTraceCase struct {
	Name          string
	Spec          string
	Config        string
	TraceFile     string
	ExpectFail    bool
	ExpectErrText string
}

var (
	reTLCStates = regexp.MustCompile(`(\d+) states generated, (\d+) distinct states found, (\d+) states left on queue`)
	ciTLAModels = []tlaModelCase{
		{Name: "ToolkitDocumentsCheck", Config: "ToolkitDocumentsCheck.cfg", Spec: "ToolkitDocumentsCheck.tla", CheckDeadlock: true},
		{Name: "ToolkitIndexCheck", Config: "ToolkitIndexCheck.cfg", Spec: "ToolkitIndexCheck.tla", CheckDeadlock: true},
		{Name: "ToolkitWorkQueueCheck", Config: "ToolkitWorkQueueCheck.cfg", Spec: "ToolkitWorkQueueCheck.tla", CheckDeadlock: true},
		{Name: "TransportFraming", Config: "TransportFraming.cfg", Spec: "TransportFraming.tla", CheckDeadlock: true},
		{Name: "AnalyzeRunner", Config: "AnalyzeRunner.cfg", Spec: "AnalyzeRunner.tla", CheckDeadlock: true},
		{Name: "WorkspaceConfig", Config: "WorkspaceConfig.cfg", Spec: "WorkspaceConfig.tla", CheckDeadlock: true},
		{Name: "RenderWorkflow", Config: "RenderWorkflow.cfg", Spec: "RenderWorkflow.tla", CheckDeadlock: true},
		{Name: "RenderCacheFS", Config: "RenderCacheFS.cfg", Spec: "RenderCacheFS.tla", CheckDeadlock: true},
		{Name: "WorkspaceLoad", Config: "WorkspaceLoad.cfg", Spec: "WorkspaceLoad.tla", CheckDeadlock: true},
		{Name: "WorkspaceLoad_Parity", Config: "WorkspaceLoad_Parity.cfg", Spec: "WorkspaceLoad.tla", CheckDeadlock: true},
		{Name: "LSPServer", Config: "LSPServer.cfg", Spec: "LSPServer.tla", CheckDeadlock: true},
		{Name: "ProofProtocol", Config: "ProofProtocol.cfg", Spec: "ProofProtocol.tla", CheckDeadlock: true},
		{Name: "IndexCoord", Config: "IndexCoord.cfg", Spec: "IndexCoord.tla", CheckDeadlock: true},
	}
	ciTLATraces = []tlaTraceCase{
		// Positive real Go execution traces (must PASS with 0 errors and deadlock checking enabled).
		{Name: "LSPServer", Spec: "LSPServerTraceValidate.tla", Config: "LSPServerTraceValidate.cfg", TraceFile: "lspserver.ndjson"},
		{Name: "IndexCoord", Spec: "IndexCoordTraceValidate.tla", Config: "IndexCoordTraceValidate.cfg", TraceFile: "indexcoord.ndjson"},
		{Name: "RenderCacheFS_CreateStageConcurrent", Spec: "RenderCacheFSTraceValidate.tla", Config: "RenderCacheFSTraceValidate.cfg", TraceFile: "rendercache_create_stage_concurrent.ndjson"},
		{Name: "RenderCacheFS_SealTempCrash", Spec: "RenderCacheFSTraceValidate.tla", Config: "RenderCacheFSTraceValidate.cfg", TraceFile: "rendercache_seal_temp_crash.ndjson"},
		{Name: "RenderCacheFS_WriteTempCrash", Spec: "RenderCacheFSTraceValidate.tla", Config: "RenderCacheFSTraceValidate.cfg", TraceFile: "rendercache_writetemp_crash.ndjson"},
		{Name: "RenderCacheFS_Abort", Spec: "RenderCacheFSTraceValidate.tla", Config: "RenderCacheFSTraceValidate.cfg", TraceFile: "rendercache_abort.ndjson"},
		{Name: "RenderCacheFS_ForeignRefusal", Spec: "RenderCacheFSTraceValidate.tla", Config: "RenderCacheFSTraceValidate.cfg", TraceFile: "rendercache_foreign_refusal.ndjson"},
		{Name: "RenderCacheFS_ExternalEmptyRefusal", Spec: "RenderCacheFSTraceValidate.tla", Config: "RenderCacheFSTraceValidate.cfg", TraceFile: "rendercache_external_empty_refusal.ndjson"},
		// Tampered negative-control traces (must FAIL in TLC with expected violation).
		{Name: "Neg_LSPServer_BadRev", Spec: "LSPServerTraceValidate.tla", Config: "LSPServerTraceValidate.cfg", TraceFile: "lspserver_bad_rev.ndjson", ExpectFail: true, ExpectErrText: "Invariant TraceConformsInv is violated"},
		{Name: "Neg_LSPServer_BadDowngrade", Spec: "LSPServerTraceValidate.tla", Config: "LSPServerTraceValidate.cfg", TraceFile: "lspserver_bad_downgrade.ndjson", ExpectFail: true, ExpectErrText: "Invariant TraceConformsInv is violated"},
		{Name: "Neg_LSPServer_BadIllegalOrder", Spec: "LSPServerTraceValidate.tla", Config: "LSPServerTraceValidate.cfg", TraceFile: "lspserver_bad_illegal_order.ndjson", ExpectFail: true, ExpectErrText: "Deadlock reached"},
		{Name: "Neg_IndexCoord_BadProjGen", Spec: "IndexCoordTraceValidate.tla", Config: "IndexCoordTraceValidate.cfg", TraceFile: "indexcoord_bad_projgen.ndjson", ExpectFail: true, ExpectErrText: "Invariant TraceConformsInv is violated"},
		{Name: "Neg_IndexCoord_BadOverflowWipe", Spec: "IndexCoordTraceValidate.tla", Config: "IndexCoordTraceValidate.cfg", TraceFile: "indexcoord_bad_overflow_wipe.ndjson", ExpectFail: true, ExpectErrText: "Invariant TraceConformsInv is violated"},
		{Name: "Neg_IndexCoord_BadIllegalPhase", Spec: "IndexCoordTraceValidate.tla", Config: "IndexCoordTraceValidate.cfg", TraceFile: "indexcoord_bad_illegal_phase.ndjson", ExpectFail: true, ExpectErrText: "Deadlock reached"},
		{Name: "Neg_IndexCoord_BadIllegalEnqueue", Spec: "IndexCoordTraceValidate.tla", Config: "IndexCoordTraceValidate.cfg", TraceFile: "indexcoord_bad_illegal_enqueue.ndjson", ExpectFail: true, ExpectErrText: "Deadlock reached"},
		{Name: "Neg_RenderCacheFS_BadAcceptForeign", Spec: "RenderCacheFSTraceValidate.tla", Config: "RenderCacheFSTraceValidate.cfg", TraceFile: "rendercache_bad_accept_foreign.ndjson", ExpectFail: true, ExpectErrText: "Invariant TraceConformsInv is violated"},
		{Name: "Neg_RenderCacheFS_BadAcceptEmpty", Spec: "RenderCacheFSTraceValidate.tla", Config: "RenderCacheFSTraceValidate.cfg", TraceFile: "rendercache_bad_accept_empty.ndjson", ExpectFail: true, ExpectErrText: "Invariant TraceConformsInv is violated"},
		{Name: "Neg_RenderCacheFS_BadIllegalOrder", Spec: "RenderCacheFSTraceValidate.tla", Config: "RenderCacheFSTraceValidate.cfg", TraceFile: "rendercache_bad_illegal_order.ndjson", ExpectFail: true, ExpectErrText: "Deadlock reached"},
	}
)

func resolveJavaBin(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if envBin := os.Getenv("JAVA_BIN"); envBin != "" {
		return envBin
	}
	for _, envHome := range []string{"JAVA_HOME_21_X64", "JAVA_HOME_21_ARM64", "JAVA_HOME"} {
		if home := os.Getenv(envHome); home != "" {
			cand := filepath.Join(home, "bin", "java")
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand
			}
		}
	}
	return "java"
}

func resolveTraceGoBin() string {
	if goroot := runtime.GOROOT(); goroot != "" {
		cand := filepath.Join(goroot, "bin", "go")
		if runtime.GOOS == "windows" {
			cand += ".exe"
		}
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	return "go"
}

func resolveJar(explicit string, envVars []string, fileName string) string {
	candidates := []string{explicit}
	for _, k := range envVars {
		candidates = append(candidates, os.Getenv(k))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".cache", "argocd-lsp-tla", fileName),
			filepath.Join(home, ".cache", "k8s-crd-toolkit-tla", fileName),
		)
	}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if st, err := os.Stat(cand); err == nil && st.Mode().IsRegular() {
			return cand
		}
	}
	wt.Reqf(false, "%s not found; set %s", fileName, strings.Join(envVars, " or "))
	return ""
}

func collectTLAFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	wt.Chk(err)
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".tla") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	slices.Sort(out)
	return out
}

func parseTLCStates(outStr string) (generated, distinct, left int64, ok bool) {
	m := reTLCStates.FindStringSubmatch(outStr)
	if len(m) != 4 {
		return 0, 0, 0, false
	}
	g, err1 := strconv.ParseInt(m[1], 10, 64)
	d, err2 := strconv.ParseInt(m[2], 10, 64)
	l, err3 := strconv.ParseInt(m[3], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return g, d, l, true
}

func extractTLCWarnings(outStr string) []string {
	var warnings []string
	for _, line := range strings.Split(outStr, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "Warning:") || strings.Contains(trimmed, "*** Warnings:") {
			warnings = append(warnings, trimmed)
		}
	}
	return warnings
}

func checkCleanTLADir(dir string) {
	entries, err := os.ReadDir(dir)
	wt.Chk(err)
	for _, e := range entries {
		wt.Reqf(e.Name() != "states" && !strings.Contains(e.Name(), "_TTrace_"),
			"unexpected TLC artifact left in %s: %s", dir, e.Name())
	}
}

func cmdFormalTLA(args []string) error {
	return runCaught(func() {
		fl := parseStrFlags("formal-tla", args, map[string]string{
			"root":          "",
			"output":        "",
			"jar":           "",
			"community-jar": "",
			"java":          "",
			"workers":       "auto",
		})
		root := findRepoRoot(fl["root"])
		tlaDir := filepath.Join(root, "formal", "tla")
		traceSpecDir := filepath.Join(tlaDir, "trace")
		javaBin := resolveJavaBin(fl["java"])
		jarPath := resolveJar(fl["jar"], []string{"TLA2TOOLS_JAR"}, "tla2tools.jar")
		commPath := resolveJar(fl["community-jar"], []string{"TLA_COMMUNITY_JAR", "COMMUNITY_MODULES_JAR"}, "CommunityModules-deps.jar")
		workers := cmp.Or(fl["workers"], "auto")

		// Fail-closed SHA-256 verification for both pinned TLA+ toolchain JARs.
		jarBytes := readReg(jarPath, 64<<20)
		jarSHA := wt.SHA256Hex(jarBytes)
		wt.Reqf(jarSHA == pinnedTLA2ToolsSHA256,
			"tla2tools.jar SHA-256 mismatch for %s: got %s, want %s", jarPath, jarSHA, pinnedTLA2ToolsSHA256)

		commBytes := readReg(commPath, 64<<20)
		commSHA := wt.SHA256Hex(commBytes)
		wt.Reqf(commSHA == pinnedCommunityModulesSHA256,
			"CommunityModules-deps.jar SHA-256 mismatch for %s: got %s, want %s", commPath, commSHA, pinnedCommunityModulesSHA256)

		classpath := jarPath + string(os.PathListSeparator) + commPath

		verOut, err := exec.Command(javaBin, "-version").CombinedOutput()
		wt.Reqf(err == nil, "java -version failed (%s): %v\n%s", javaBin, err, string(verOut))
		javaVersion := strings.TrimSpace(strings.Split(strings.TrimSpace(string(verOut)), "\n")[0])

		specFiles := collectTLAFiles(tlaDir)
		traceSpecFiles := collectTLAFiles(traceSpecDir)
		allSpecs := append(slices.Clone(specFiles), traceSpecFiles...)
		wt.Reqf(len(specFiles) > 0, "no .tla modules found under %s", tlaDir)
		wt.Reqf(len(traceSpecFiles) > 0, "no trace validator .tla modules found under %s", traceSpecDir)

		started := time.Now()

		// Step 1: Parse and semantic-check all TLA+ modules (models + trace validators) with SANY2.
		sanyStart := time.Now()
		sanyArgs := append([]string{"-DTLA-Library=" + tlaDir, "-cp", classpath, "tla2sany.SANY"}, allSpecs...)
		sanyCmd := exec.Command(javaBin, sanyArgs...)
		sanyCmd.Dir = tlaDir
		sanyOut, sanyErr := sanyCmd.CombinedOutput()
		sanyOutStr := string(sanyOut)
		wt.Reqf(sanyErr == nil, "SANY2 failed:\n%s", sanyOutStr)
		sanyWarnings := extractTLCWarnings(sanyOutStr)
		wt.Reqf(len(sanyWarnings) == 0, "SANY2 emitted unexpected warnings (%d): %v\n%s", len(sanyWarnings), sanyWarnings, sanyOutStr)
		sanyElapsed := time.Since(sanyStart).Milliseconds()
		fmt.Printf("SANY2 ok (%d modules: %d models + %d trace validators, %dms)\n", len(allSpecs), len(specFiles), len(traceSpecFiles), sanyElapsed)

		// Step 2: Run TLC model checking across all CI model configurations (all with deadlock checking enabled).
		metaRoot, err := os.MkdirTemp("", "argocd-lsp-tlc-*")
		wt.Chk(err)
		defer func() { _ = os.RemoveAll(metaRoot) }()

		modelReports := make([]M, 0, len(ciTLAModels))
		for _, mc := range ciTLAModels {
			mStart := time.Now()
			metaDir := filepath.Join(metaRoot, "model-"+mc.Name)
			tlcArgs := []string{
				"-XX:+UseParallelGC",
				"-DTLA-Library=" + tlaDir,
				"-cp", classpath,
				"tlc2.TLC",
				"-workers", workers,
				"-cleanup",
				"-noGenerateSpecTE",
				"-metadir", metaDir,
			}
			if !mc.CheckDeadlock {
				tlcArgs = append(tlcArgs, "-deadlock")
			}
			tlcArgs = append(tlcArgs,
				"-config", filepath.Join(tlaDir, mc.Config),
				filepath.Join(tlaDir, mc.Spec),
			)
			cmd := exec.Command(javaBin, tlcArgs...)
			cmd.Dir = tlaDir
			outBytes, runErr := cmd.CombinedOutput()
			outStr := string(outBytes)
			wt.Reqf(runErr == nil && strings.Contains(outStr, "Model checking completed. No error has been found."),
				"TLC model %s (%s) failed: err=%v\n%s", mc.Name, mc.Config, runErr, outStr)
			modelWarnings := extractTLCWarnings(outStr)
			wt.Reqf(len(modelWarnings) == 0,
				"TLC model %s (%s) emitted unexpected warnings (%d): %v\n%s",
				mc.Name, mc.Config, len(modelWarnings), modelWarnings, outStr)

			generated, distinct, left, parsed := parseTLCStates(outStr)
			wt.Reqf(parsed && generated > 0 && distinct > 0,
				"TLC model %s did not report valid positive state counts (parsed=%v generated=%d distinct=%d):\n%s",
				mc.Name, parsed, generated, distinct, outStr)
			wt.Reqf(left == 0, "TLC model %s did not finish exhaustively: %d states left on queue", mc.Name, left)

			elapsed := time.Since(mStart).Milliseconds()
			fmt.Printf("TLC ok %-24s distinct=%-9d generated=%-9d (%dms)\n", mc.Name, distinct, generated, elapsed)
			modelReports = append(modelReports, M{
				"name":            mc.Name,
				"config":          mc.Config,
				"spec":            mc.Spec,
				"checkDeadlock":   mc.CheckDeadlock,
				"statesGenerated": generated,
				"distinctStates":  distinct,
				"statesLeft":      left,
				"elapsedMs":       elapsed,
				"passed":          true,
			})
		}

		// Step 3: Execute real Go NDJSON trace emitters and validate all positive + negative-control traces with TLC.
		traceDir := filepath.Join(metaRoot, "traces")
		wt.Chk(os.MkdirAll(traceDir, 0o755))

		genStart := time.Now()
		goBin := resolveTraceGoBin()
		genCmd := exec.Command(goBin, "test", "-mod=readonly", "-race", "-count=1",
			"-run", "^(TestEmitLSPServerTLATrace|TestEmitIndexCoordTLATrace|TestEmitRenderCacheTLATraces)$",
			"./internal/lsp", "./internal/rendercache")
		genCmd.Dir = root
		genCmd.Env = append(os.Environ(), "ARGOCD_TLA_TRACE_DIR="+traceDir)
		genOut, genErr := genCmd.CombinedOutput()
		wt.Reqf(genErr == nil, "Go trace generation failed: %v\n%s", genErr, string(genOut))
		genElapsed := time.Since(genStart).Milliseconds()
		fmt.Printf("Go traces generated (%dms)\n", genElapsed)

		traceReports := make([]M, 0)
		negReports := make([]M, 0)
		for _, tc := range ciTLATraces {
			tStart := time.Now()
			tracePath := filepath.Join(traceDir, tc.TraceFile)
			st, statErr := os.Stat(tracePath)
			wt.Reqf(statErr == nil && st.Mode().IsRegular() && st.Size() > 0, "missing generated trace file %s", tracePath)

			metaDir := filepath.Join(metaRoot, "trace-"+tc.Name)
			tlcArgs := []string{
				"-XX:+UseParallelGC",
				"-DTLA-Library=" + tlaDir,
				"-cp", classpath,
				"tlc2.TLC",
				"-workers", "1",
				"-cleanup",
				"-noGenerateSpecTE",
				"-metadir", metaDir,
				"-config", filepath.Join(traceSpecDir, tc.Config),
				filepath.Join(traceSpecDir, tc.Spec),
			}
			cmd := exec.Command(javaBin, tlcArgs...)
			cmd.Dir = traceSpecDir
			cmd.Env = append(os.Environ(), "TRACE_PATH="+tracePath)
			outBytes, runErr := cmd.CombinedOutput()
			outStr := string(outBytes)

			generated, distinct, left, parsed := parseTLCStates(outStr)
			elapsed := time.Since(tStart).Milliseconds()

			if tc.ExpectFail {
				wt.Reqf(runErr != nil && !strings.Contains(outStr, "Model checking completed. No error has been found."),
					"negative control trace %s unexpectedly PASSED TLC!\n%s", tc.Name, outStr)
				wt.Reqf(tc.ExpectErrText == "" || strings.Contains(outStr, tc.ExpectErrText),
					"negative control trace %s failed with unexpected output (want %q):\n%s", tc.Name, tc.ExpectErrText, outStr)
				wt.Reqf(parsed && distinct > 0,
					"negative control trace %s did not report valid positive TLC state counts (parsed=%v distinct=%d):\n%s",
					tc.Name, parsed, distinct, outStr)
				fmt.Printf("TRACE neg-ok %-34s rejected=%q distinct=%-4d (%dms)\n", tc.Name, tc.ExpectErrText, distinct, elapsed)
				negReports = append(negReports, M{
					"name":            tc.Name,
					"spec":            tc.Spec,
					"traceFile":       tc.TraceFile,
					"expectedError":   tc.ExpectErrText,
					"rejected":        true,
					"statesGenerated": generated,
					"distinctStates":  distinct,
					"elapsedMs":       elapsed,
				})
			} else {
				wt.Reqf(runErr == nil && strings.Contains(outStr, "Model checking completed. No error has been found."),
					"positive trace %s (%s) failed TLC: err=%v\n%s", tc.Name, tc.TraceFile, runErr, outStr)
				traceWarnings := extractTLCWarnings(outStr)
				wt.Reqf(len(traceWarnings) == 0,
					"positive trace %s (%s) emitted unexpected TLC warnings (%d): %v\n%s",
					tc.Name, tc.TraceFile, len(traceWarnings), traceWarnings, outStr)
				wt.Reqf(parsed && generated > 0 && distinct > 0,
					"positive trace %s did not report valid positive state counts (parsed=%v generated=%d distinct=%d):\n%s",
					tc.Name, parsed, generated, distinct, outStr)
				wt.Reqf(left == 0, "positive trace %s did not finish exhaustively: %d states left on queue", tc.Name, left)
				fmt.Printf("TRACE ok     %-34s distinct=%-4d generated=%-4d (%dms)\n", tc.Name, distinct, generated, elapsed)
				traceReports = append(traceReports, M{
					"name":            tc.Name,
					"spec":            tc.Spec,
					"traceFile":       tc.TraceFile,
					"statesGenerated": generated,
					"distinctStates":  distinct,
					"statesLeft":      left,
					"elapsedMs":       elapsed,
					"passed":          true,
				})
			}
		}

		// Step 4: Ensure no TLC scratch artifacts leaked into formal/tla/ or formal/tla/trace/.
		checkCleanTLADir(tlaDir)
		checkCleanTLADir(traceSpecDir)

		report := M{
			"passed":                   true,
			"javaVersion":              javaVersion,
			"tla2toolsSHA256":          jarSHA,
			"communityModulesSHA256":   commSHA,
			"pinnedSHA256Match":        jarSHA == pinnedTLA2ToolsSHA256 && commSHA == pinnedCommunityModulesSHA256,
			"sanyModuleCount":          len(allSpecs),
			"sanyElapsedMs":            sanyElapsed,
			"modelCount":               len(modelReports),
			"models":                   modelReports,
			"traceGenElapsedMs":        genElapsed,
			"traceCount":               len(traceReports),
			"traces":                   traceReports,
			"negativeControlCount":     len(negReports),
			"negativeControls":         negReports,
			"totalElapsedMs":           time.Since(started).Milliseconds(),
		}
		if fl["output"] != "" {
			wt.Chk(os.MkdirAll(fl["output"], 0o755))
			writeFile(filepath.Join(fl["output"], "report.json"), canonicalJSON(report, true), 0o644)
		}
	})
}
