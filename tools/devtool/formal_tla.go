package main

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
)

const pinnedTLA2ToolsSHA256 = "f2f243b0a8207e164e7291ef14d0c1fae7be9c7ff00f3b613a72fc407ac4e22a"

type tlaModelCase struct {
	Name          string
	Config        string
	Spec          string
	CheckDeadlock bool
}

var (
	reTLCStates = regexp.MustCompile(`(\d+) states generated, (\d+) distinct states found, (\d+) states left on queue`)
	ciTLAModels = []tlaModelCase{
		{Name: "SummaryHomomorphism", Config: "SummaryHomomorphism.cfg", Spec: "SummaryHomomorphism.tla", CheckDeadlock: true},
		{Name: "MultiVersionSchema", Config: "MultiVersionSchema.cfg", Spec: "MultiVersionSchema.tla", CheckDeadlock: true},
		{Name: "SafeRefactor", Config: "SafeRefactor.cfg", Spec: "SafeRefactor.tla", CheckDeadlock: true},
		{Name: "WorkspaceConfig", Config: "WorkspaceConfig.cfg", Spec: "WorkspaceConfig.tla", CheckDeadlock: true},
		{Name: "TransportFraming", Config: "TransportFraming.cfg", Spec: "TransportFraming.tla", CheckDeadlock: true},
		{Name: "CLIExitProtocol", Config: "CLIExitProtocol.cfg", Spec: "CLIExitProtocol.tla", CheckDeadlock: true},
		{Name: "AnalyzeRunner", Config: "AnalyzeRunner.cfg", Spec: "AnalyzeRunner.tla", CheckDeadlock: true},
		{Name: "RenderCacheFS", Config: "RenderCacheFS.cfg", Spec: "RenderCacheFS.tla", CheckDeadlock: true},
		{Name: "RenderWorkflow", Config: "RenderWorkflow.cfg", Spec: "RenderWorkflow.tla", CheckDeadlock: true},
		{Name: "WorkspaceLoad", Config: "WorkspaceLoad.cfg", Spec: "WorkspaceLoad.tla", CheckDeadlock: true},
		{Name: "WorkspaceLoad_Parity", Config: "WorkspaceLoad_Parity.cfg", Spec: "WorkspaceLoad.tla", CheckDeadlock: true},
		{Name: "LSPServer", Config: "LSPServer.cfg", Spec: "LSPServer.tla", CheckDeadlock: false},
		{Name: "ProofProtocol", Config: "ProofProtocol.cfg", Spec: "ProofProtocol.tla", CheckDeadlock: false},
		{Name: "IndexCoord_CI", Config: "IndexCoord_CI.cfg", Spec: "IndexCoord.tla", CheckDeadlock: true},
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

func resolveTLAJar(explicit string) string {
	candidates := []string{explicit, os.Getenv("TLA2TOOLS_JAR")}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".cache", "argocd-lsp-tla", "tla2tools.jar"),
			filepath.Join(home, ".cache", "k8s-crd-toolkit-tla", "tla2tools.jar"),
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
	wt.Reqf(false, "tla2tools.jar not found; set --jar or TLA2TOOLS_JAR")
	return ""
}

func cmdFormalTLA(args []string) error {
	return runCaught(func() {
		fl := parseStrFlags("formal-tla", args, map[string]string{
			"root":    "",
			"output":  "",
			"jar":     "",
			"java":    "",
			"workers": "auto",
		})
		root := findRepoRoot(fl["root"])
		tlaDir := filepath.Join(root, "formal", "tla")
		javaBin := resolveJavaBin(fl["java"])
		jarPath := resolveTLAJar(fl["jar"])
		workers := cmp.Or(fl["workers"], "auto")

		jarBytes := readReg(jarPath, 64<<20)
		jarSHA := wt.SHA256Hex(jarBytes)

		verOut, err := exec.Command(javaBin, "-version").CombinedOutput()
		wt.Reqf(err == nil, "java -version failed (%s): %v\n%s", javaBin, err, string(verOut))
		javaVersion := strings.TrimSpace(strings.Split(strings.TrimSpace(string(verOut)), "\n")[0])

		entries, err := os.ReadDir(tlaDir)
		wt.Chk(err)
		var specFiles []string
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".tla") {
				specFiles = append(specFiles, filepath.Join(tlaDir, e.Name()))
			}
		}
		slices.Sort(specFiles)
		wt.Reqf(len(specFiles) > 0, "no .tla modules found under %s", tlaDir)

		started := time.Now()

		// Step 1: Parse and semantic-check all TLA+ modules with SANY2.
		sanyStart := time.Now()
		sanyArgs := append([]string{"-DTLA-Library=" + tlaDir, "-cp", jarPath, "tla2sany.SANY"}, specFiles...)
		sanyCmd := exec.Command(javaBin, sanyArgs...)
		sanyCmd.Dir = root
		sanyOut, sanyErr := sanyCmd.CombinedOutput()
		wt.Reqf(sanyErr == nil, "SANY2 failed:\n%s", string(sanyOut))
		sanyElapsed := time.Since(sanyStart).Milliseconds()
		fmt.Printf("SANY2 ok (%d modules, %dms)\n", len(specFiles), sanyElapsed)

		// Step 2: Run TLC model checking across all CI model configurations.
		metaRoot, err := os.MkdirTemp("", "argocd-lsp-tlc-*")
		wt.Chk(err)
		defer func() { _ = os.RemoveAll(metaRoot) }()

		modelReports := make([]M, 0, len(ciTLAModels))
		for _, mc := range ciTLAModels {
			mStart := time.Now()
			metaDir := filepath.Join(metaRoot, mc.Name)
			tlcArgs := []string{
				"-XX:+UseParallelGC",
				"-DTLA-Library=" + tlaDir,
				"-cp", jarPath,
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
			cmd.Dir = root
			outBytes, runErr := cmd.CombinedOutput()
			outStr := string(outBytes)
			wt.Reqf(runErr == nil && strings.Contains(outStr, "Model checking completed. No error has been found."),
				"TLC model %s (%s) failed: err=%v\n%s", mc.Name, mc.Config, runErr, outStr)

			var generated, distinct, left int64
			if m := reTLCStates.FindStringSubmatch(outStr); len(m) == 4 {
				generated, _ = strconv.ParseInt(m[1], 10, 64)
				distinct, _ = strconv.ParseInt(m[2], 10, 64)
				left, _ = strconv.ParseInt(m[3], 10, 64)
			}
			wt.Reqf(left == 0, "TLC model %s did not finish exhaustively: %d states left on queue", mc.Name, left)

			elapsed := time.Since(mStart).Milliseconds()
			fmt.Printf("TLC ok %-22s distinct=%-9d generated=%-9d (%dms)\n", mc.Name, distinct, generated, elapsed)
			modelReports = append(modelReports, M{
				"name":           mc.Name,
				"config":         mc.Config,
				"spec":           mc.Spec,
				"checkDeadlock":  mc.CheckDeadlock,
				"statesGenerated": generated,
				"distinctStates": distinct,
				"statesLeft":     left,
				"elapsedMs":      elapsed,
				"passed":         true,
			})
		}

		// Step 3: Ensure no TLC scratch artifacts leaked into formal/tla/.
		afterEntries, err := os.ReadDir(tlaDir)
		wt.Chk(err)
		for _, e := range afterEntries {
			wt.Reqf(e.Name() != "states" && !strings.Contains(e.Name(), "_TTrace_"),
				"unexpected TLC artifact left in formal/tla: %s", e.Name())
		}

		report := M{
			"passed":            true,
			"javaVersion":       javaVersion,
			"tla2toolsSHA256":   jarSHA,
			"pinnedSHA256Match": jarSHA == pinnedTLA2ToolsSHA256,
			"sanyModuleCount":   len(specFiles),
			"sanyElapsedMs":     sanyElapsed,
			"modelCount":        len(modelReports),
			"models":            modelReports,
			"totalElapsedMs":    time.Since(started).Milliseconds(),
		}
		if fl["output"] != "" {
			wt.Chk(os.MkdirAll(fl["output"], 0o755))
			writeFile(filepath.Join(fl["output"], "report.json"), canonicalJSON(report, true), 0o644)
		}
	})
}
