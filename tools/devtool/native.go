package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	semverRe        = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?$`)
	releaseSemverRe = regexp.MustCompile(`^(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:alpha|beta|rc)\.(?:0|[1-9][0-9]*))?$`)
	sha40Re         = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hexAddrRe       = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	dllNameRe       = regexp.MustCompile(`DLL Name:\s*(\S+)`)
)

type stepLog struct {
	Command []string `json:"command"`
	Cwd     string   `json:"cwd"`
	Exit    int      `json:"exit"`
	Stdout  string   `json:"stdout"`
	Stderr  string   `json:"stderr"`
}

type windowsRuntimeConfig struct {
	Distribution  string            `json:"distribution"`
	ArchiveURL    string            `json:"archiveURL"`
	ArchiveSHA256 string            `json:"archiveSHA256"`
	RuntimeFiles  map[string]string `json:"runtimeFiles"`
	LegalFiles    map[string]string `json:"legalFiles"`
}

type crdLegalSource struct {
	LocalPath string
	SHA256    string
	Path      string
}

func sanitizedBuildEnv() (map[string]string, []string) {
	allowed := map[string]bool{
		"PATH": true, "HOME": true, "USERPROFILE": true, "HOMEDRIVE": true, "HOMEPATH": true,
		"TMPDIR": true, "TMP": true, "TEMP": true, "SYSTEMROOT": true, "SYSTEMDRIVE": true,
		"WINDIR": true, "COMSPEC": true, "PATHEXT": true, "LOCALAPPDATA": true, "APPDATA": true,
		"PROGRAMFILES": true, "PROGRAMFILES(X86)": true, "PROGRAMW6432": true,
		"GO": true, "GOROOT": true, "GOCACHE": true, "GOMODCACHE": true, "GOTMPDIR": true, "CC": true,
	}
	envMap := map[string]string{}
	for _, entry := range os.Environ() {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if allowed[strings.ToUpper(k)] {
			envMap[k] = v
		}
	}
	overrides := map[string]string{
		"GOENV":                    "off",
		"GOWORK":                   "off",
		"CGO_ENABLED":              "1",
		"GOTOOLCHAIN":              "local",
		"GOFLAGS":                  "",
		"GOPROXY":                  "off",
		"GOSUMDB":                  "off",
		"CGO_CFLAGS":               "-O2 -g",
		"CGO_CPPFLAGS":             "",
		"CGO_CXXFLAGS":             "-O2 -g",
		"CGO_FFLAGS":               "-O2 -g",
		"CGO_LDFLAGS":              "-O2 -g",
		"MACOSX_DEPLOYMENT_TARGET": "13.0",
		"LC_ALL":                   "C",
	}
	for k, v := range overrides {
		envMap[k] = v
	}
	envSlice := make([]string, 0, len(envMap))
	for k, v := range envMap {
		envSlice = append(envSlice, k+"="+v)
	}
	sort.Strings(envSlice)
	return envMap, envSlice
}

func resolveGoBin(envMap map[string]string) (string, error) {
	if g := envMap["GO"]; g != "" {
		return g, nil
	}
	if gr := envMap["GOROOT"]; gr != "" {
		name := "go"
		if runtime.GOOS == "windows" {
			name = "go.exe"
		}
		return filepath.Join(gr, "bin", name), nil
	}
	found, err := exec.LookPath("go")
	if err != nil {
		return "", fmt.Errorf("pinned Go toolchain is required")
	}
	return found, nil
}

func runLogged(cwd string, env []string, steps *[]stepLog, required bool, name string, args ...string) ([]byte, []byte, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = cwd
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}
	fullCmd := append([]string{name}, args...)
	*steps = append(*steps, stepLog{
		Command: fullCmd,
		Cwd:     cwd,
		Exit:    exitCode,
		Stdout:  stdout.String(),
		Stderr:  stderr.String(),
	})
	if required && err != nil {
		return stdout.Bytes(), stderr.Bytes(), exitCode, fmt.Errorf("command failed: %v\n%s", fullCmd, stderr.String())
	}
	return stdout.Bytes(), stderr.Bytes(), exitCode, nil
}

func extractCRDLegalSources(catalog map[string]any) ([]crdLegalSource, error) {
	versions, _ := catalog["versions"].([]any)
	seen := map[crdLegalSource]bool{}
	var result []crdLegalSource
	for _, rawV := range versions {
		v, _ := rawV.(map[string]any)
		sources, _ := v["sources"].([]any)
		for _, rawS := range sources {
			s, _ := rawS.(map[string]any)
			p, _ := s["path"].(string)
			if p != "LICENSE" && p != "NOTICE" {
				continue
			}
			lp, _ := s["localPath"].(string)
			h, _ := s["sha256"].(string)
			item := crdLegalSource{LocalPath: lp, SHA256: h, Path: p}
			if !seen[item] {
				seen[item] = true
				result = append(result, item)
			}
		}
	}
	return result, nil
}

func cmdNativeBuild(args []string) error {
	fs := flag.NewFlagSet("native-build", flag.ContinueOnError)
	outputFlag := fs.String("output", "", "output directory")
	platformFlag := fs.String("platform", "", "native platform os/arch")
	modeFlag := fs.String("mode", "development", "development or release")
	versionFlag := fs.String("version", "", "server version")
	sourceCommitFlag := fs.String("source-commit", "", "expected 40-char git commit SHA")
	rootFlag := fs.String("root", "", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *outputFlag == "" || *platformFlag == "" {
		return fmt.Errorf("--output and --platform are required")
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	version := *versionFlag
	if version == "" {
		rawVer, err := readBoundedRegular(filepath.Join(root, "VERSION"), 1024)
		if err != nil {
			return err
		}
		version = strings.TrimSpace(string(rawVer)) + "-dev"
	}
	return runNativeBuild(root, *outputFlag, *platformFlag, *modeFlag, version, *sourceCommitFlag)
}

func runNativeBuild(root, outputArg, platform, mode, version, sourceCommit string) error {
	steps := []stepLog{}
	report := map[string]any{
		"passed":  false,
		"command": os.Args,
	}
	created := false
	outDir := ""

	finish := func(opErr error) error {
		report["steps"] = steps
		if opErr != nil {
			report["error"] = opErr.Error()
		} else {
			report["passed"] = true
		}
		if created && outDir != "" {
			if data, err := canonicalPrettyJSON(report); err == nil {
				_ = os.WriteFile(filepath.Join(outDir, "result.json"), data, 0o644)
			}
		}
		compact, _ := canonicalCompactJSON(report)
		_, _ = os.Stdout.Write(compact)
		return opErr
	}

	absOut, err := validateOutputPath(root, outputArg)
	if err != nil {
		return finish(err)
	}
	outDir = absOut

	if !supportedPlatforms[platform] {
		return finish(fmt.Errorf("unsupported native platform: %s", platform))
	}
	if mode != "development" && mode != "release" {
		return finish(fmt.Errorf("unknown build mode: %s", mode))
	}
	if !semverRe.MatchString(version) {
		return finish(fmt.Errorf("unsafe or invalid server version: %s", version))
	}
	if mode == "release" && !releaseSemverRe.MatchString(version) {
		return finish(fmt.Errorf("release requires a stable or alpha/beta/rc server version: %s", version))
	}

	envMap, envSlice := sanitizedBuildEnv()
	goBin, err := resolveGoBin(envMap)
	if err != nil {
		return finish(err)
	}
	wantGo, err := expectedGoVersion(root)
	if err != nil {
		return finish(err)
	}
	goEnvBytes, _, _, err := runLogged(root, envSlice, &steps, true, goBin, "env", "-json", "GOHOSTOS", "GOHOSTARCH", "GOOS", "GOARCH", "GOVERSION", "GOROOT", "CC")
	if err != nil {
		return finish(err)
	}
	var ge map[string]string
	if err := json.Unmarshal(goEnvBytes, &ge); err != nil {
		return finish(err)
	}
	if ge["GOVERSION"] != wantGo || platform != ge["GOHOSTOS"]+"/"+ge["GOHOSTARCH"] || platform != ge["GOOS"]+"/"+ge["GOARCH"] {
		return finish(fmt.Errorf("toolchain or actual native host platform mismatch: go=%s host=%s/%s target=%s/%s want=%s", ge["GOVERSION"], ge["GOHOSTOS"], ge["GOHOSTARCH"], ge["GOOS"], ge["GOARCH"], platform))
	}
	cc := envMap["CC"]
	if cc == "" {
		cc = ge["CC"]
	}
	ccVerBytes, _, _, err := runLogged(root, envSlice, &steps, true, cc, "--version")
	if err != nil {
		return finish(err)
	}
	compilerStr := string(ccVerBytes)

	var winCfg *windowsRuntimeConfig
	var winCfgRaw map[string]any
	var winToolRoot string
	if ge["GOOS"] == "windows" {
		rawWin, err := readBoundedRegular(filepath.Join(root, "tools", "windows-runtime.json"), 4*1024*1024)
		if err != nil {
			return finish(err)
		}
		var cfg windowsRuntimeConfig
		if err := json.Unmarshal(rawWin, &cfg); err != nil {
			return finish(err)
		}
		if err := json.Unmarshal(rawWin, &winCfgRaw); err != nil {
			return finish(err)
		}
		ccLook, err := exec.LookPath(cc)
		if err != nil {
			ccLook = cc
		}
		ccReal, err := filepath.EvalSymlinks(ccLook)
		if err != nil {
			ccReal, _ = filepath.Abs(ccLook)
		}
		if strings.ToLower(filepath.Base(ccReal)) != "gcc.exe" {
			return finish(fmt.Errorf("windows static runtime requires the pinned gcc.exe installation"))
		}
		winToolRoot = filepath.Dir(filepath.Dir(ccReal))
		for name, expectedHash := range cfg.RuntimeFiles {
			data, err := readBoundedRegular(filepath.Join(winToolRoot, filepath.FromSlash(name)), 128*1024*1024)
			if err != nil || sha256Hex(data) != expectedHash {
				return finish(fmt.Errorf("windows runtime input differs from pinned distribution: %s", name))
			}
		}
		for name, expectedHash := range cfg.LegalFiles {
			data, err := readBoundedRegular(filepath.Join(winToolRoot, "licenses", filepath.FromSlash(name)), 128*1024*1024)
			if err != nil || sha256Hex(data) != expectedHash {
				return finish(fmt.Errorf("windows runtime notice differs from pinned distribution: %s", name))
			}
		}
		winCfg = &cfg
		report["windowsCompilerPath"] = ccReal
	}

	headBytes, _, headExit, _ := runLogged(root, envSlice, &steps, false, "git", "rev-parse", "--verify", "HEAD")
	var commit string
	if headExit == 0 {
		commit = strings.TrimSpace(string(headBytes))
	}
	statusBytes, _, statusExit, _ := runLogged(root, envSlice, &steps, false, "git", "status", "--porcelain", "--untracked-files=all")
	dirty := commit == "" || statusExit != 0 || len(statusBytes) > 0
	if sourceCommit != "" {
		if !sha40Re.MatchString(sourceCommit) || sourceCommit != commit {
			return finish(fmt.Errorf("requested source commit must equal exact HEAD"))
		}
	}
	if mode == "release" && (sourceCommit == "" || commit == "" || dirty) {
		return finish(fmt.Errorf("release requires known exact clean committed provenance"))
	}

	lsFilesOut, _, _, err := runLogged(root, envSlice, &steps, true, "git", "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return finish(err)
	}
	nameSet := map[string]bool{}
	for _, entry := range bytes.Split(lsFilesOut, []byte{0}) {
		if len(entry) > 0 {
			nameSet[string(entry)] = true
		}
	}
	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return finish(fmt.Errorf("empty source inventory"))
	}

	var treeBlobs map[string]string
	if sourceCommit != "" {
		treeOut, _, _, err := runLogged(root, envSlice, &steps, true, "git", "ls-tree", "-rz", commit)
		if err != nil {
			return finish(err)
		}
		treeBlobs = map[string]string{}
		for _, entry := range bytes.Split(treeOut, []byte{0}) {
			if len(entry) == 0 {
				continue
			}
			header, p, ok := bytes.Cut(entry, []byte{'\t'})
			if !ok {
				continue
			}
			fields := strings.Fields(string(header))
			if len(fields) >= 3 {
				treeBlobs[string(p)] = fields[2]
			}
		}
	}

	sources := map[string]string{}
	for _, name := range names {
		data, err := readBoundedRegular(filepath.Join(root, filepath.FromSlash(name)), 128*1024*1024)
		if err != nil {
			return finish(err)
		}
		sources[name] = sha256Hex(data)
		if treeBlobs != nil {
			h := sha1.New()
			fmt.Fprintf(h, "blob %d\x00", len(data))
			h.Write(data)
			blobSHA := hex.EncodeToString(h.Sum(nil))
			if treeBlobs[name] != blobSHA {
				return finish(fmt.Errorf("checkout bytes differ from requested commit: %s", name))
			}
		}
	}

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return finish(err)
	}
	created = true
	binName := "argocd-ls"
	if ge["GOOS"] == "windows" {
		binName = "argocd-ls.exe"
	}
	binPath := filepath.Join(outDir, binName)

	ldflags := fmt.Sprintf("-X %s/internal/buildinfo.ServerVersion=%s -X %s/internal/buildinfo.Dirty=%s -X %s/internal/buildinfo.BuildMode=%s",
		modulePath, version, modulePath, strconv.FormatBool(dirty), modulePath, mode)
	if commit != "" {
		ldflags += " -X " + modulePath + "/internal/buildinfo.SourceCommit=" + commit
	}
	if winCfg != nil {
		ldflags += ` -linkmode=external -extldflags "-static -Wl,-Map,argocd-native-link.map"`
	}

	tmpDir, err := os.MkdirTemp("", "argocd-native-source-")
	if err != nil {
		return finish(err)
	}
	defer os.RemoveAll(tmpDir)
	snapshotDir := tmpDir
	if winCfg != nil {
		if resolved, err := filepath.EvalSymlinks(tmpDir); err == nil {
			snapshotDir = resolved
		}
	}
	for _, name := range names {
		expected := sources[name]
		val, err := readBoundedRegular(filepath.Join(root, filepath.FromSlash(name)), 128*1024*1024)
		if err != nil {
			return finish(err)
		}
		if sha256Hex(val) != expected {
			return finish(fmt.Errorf("source changed before snapshot: %s", name))
		}
		dst := filepath.Join(snapshotDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return finish(err)
		}
		if err := os.WriteFile(dst, val, 0o644); err != nil {
			return finish(err)
		}
	}

	if _, _, _, err := runLogged(snapshotDir, envSlice, &steps, true, goBin, "build", "-mod=vendor", "-buildvcs=false", "-trimpath", "-ldflags", ldflags, "-o", binPath, "./cmd/argocd-ls"); err != nil {
		return finish(err)
	}
	if winCfg != nil {
		linkMap, err := readBoundedRegular(filepath.Join(snapshotDir, "argocd-native-link.map"), 128*1024*1024)
		if err != nil {
			return finish(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, "native-link.map"), linkMap, 0o644); err != nil {
			return finish(err)
		}
		report["linkMap"] = map[string]any{
			"file":           "native-link.map",
			"sha256":         sha256Hex(linkMap),
			"buildDirectory": snapshotDir,
		}
	}
	for _, name := range names {
		val, err := readBoundedRegular(filepath.Join(root, filepath.FromSlash(name)), 128*1024*1024)
		if err != nil || sha256Hex(val) != sources[name] {
			return finish(fmt.Errorf("source changed during build: %s", name))
		}
	}

	metaBytes, _, _, err := runLogged(root, envSlice, &steps, true, goBin, "version", "-m", "-json", binPath)
	if err != nil {
		return finish(err)
	}
	var metadata map[string]any
	if err := json.Unmarshal(metaBytes, &metadata); err != nil {
		return finish(err)
	}
	identBytes, _, _, err := runLogged(root, envSlice, &steps, true, binPath, "version", "--json")
	if err != nil {
		return finish(err)
	}
	var identity map[string]any
	if err := json.Unmarshal(identBytes, &identity); err != nil {
		return finish(err)
	}
	gotCommit, _ := identity["sourceCommit"].(string)
	gotDirty, _ := identity["dirty"].(bool)
	gotMode, _ := identity["buildMode"].(string)
	gotVer, _ := identity["serverVersion"].(string)
	if (commit == "" && identity["sourceCommit"] != nil) || (commit != "" && gotCommit != commit) || gotDirty != dirty || gotMode != mode || gotVer != version {
		return finish(fmt.Errorf("built identity does not match requested provenance"))
	}

	legal := map[string][]byte{}
	for dst, src := range map[string]string{
		"LICENSE":             filepath.Join(root, "LICENSE"),
		"licenses/go/LICENSE": filepath.Join(ge["GOROOT"], "LICENSE"),
		"licenses/go/PATENTS": filepath.Join(ge["GOROOT"], "PATENTS"),
	} {
		b, err := readBoundedRegular(src, 4*1024*1024)
		if err != nil {
			return finish(err)
		}
		legal[dst] = b
	}
	if winCfg != nil {
		for name, expectedHash := range winCfg.LegalFiles {
			b, err := readBoundedRegular(filepath.Join(winToolRoot, "licenses", filepath.FromSlash(name)), 4*1024*1024)
			if err != nil || sha256Hex(b) != expectedHash {
				return finish(fmt.Errorf("windows runtime notice changed during build: %s", name))
			}
			legal["licenses/windows-runtime/"+name] = b
		}
	}
	deps, _ := metadata["Deps"].([]any)
	for _, rawDep := range deps {
		dep, _ := rawDep.(map[string]any)
		depPath, _ := dep["Path"].(string)
		folder := filepath.Join(root, "vendor", filepath.FromSlash(depPath))
		found := false
		err := filepath.WalkDir(folder, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			switch d.Name() {
			case "LICENSE", "LICENSE.libyaml", "NOTICE", "PATENTS", "COPYING":
				rel, err := filepath.Rel(filepath.Join(root, "vendor"), p)
				if err != nil {
					return err
				}
				b, err := readBoundedRegular(p, 4*1024*1024)
				if err != nil {
					return err
				}
				legal["licenses/"+filepath.ToSlash(rel)] = b
				found = true
			}
			return nil
		})
		if err != nil {
			return finish(err)
		}
		if !found {
			return finish(fmt.Errorf("missing legal inputs for linked module %s", depPath))
		}
	}

	catalogBytes, err := readBoundedRegular(filepath.Join(root, "compat", "catalog.lock.json"), 128*1024*1024)
	if err != nil {
		return finish(err)
	}
	var catalog map[string]any
	if err := json.Unmarshal(catalogBytes, &catalog); err != nil {
		return finish(err)
	}
	crdLegals, err := extractCRDLegalSources(catalog)
	if err != nil {
		return finish(err)
	}
	for _, item := range crdLegals {
		b, err := readBoundedRegular(filepath.Join(root, filepath.FromSlash(item.LocalPath)), 4*1024*1024)
		if err != nil {
			return finish(err)
		}
		if sha256Hex(b) != item.SHA256 {
			return finish(fmt.Errorf("CRD legal input hash mismatch: %s", item.LocalPath))
		}
		legal["licenses/argo-cd/"+item.SHA256+"/"+item.Path] = b
	}
	notice := "Original server: MIT, Copyright (c) 2026 snail (lazysnail1024).\n" +
		"Argo CD embedded schemas are normalized derivatives of the pinned Apache-2.0 CRDs.\n" +
		"Vendored golang.org/x/text CJK character data uses equivalent Unicode escapes; a comment uses Unicode notation.\n" +
		"Go standard-library/runtime, linked modules and native parser legal texts are included unchanged.\n" +
		"This native package does not contain the Rust Zed adapter.\n"
	if winCfg != nil {
		notice += "Windows runtime is statically linked from the fixed MinGW-Builds distribution; full MinGW, winpthreads and GCC runtime notices are included.\n"
	}
	legal["NOTICE.txt"] = []byte(notice)

	legalInputs := map[string]string{}
	for name, data := range legal {
		dst := filepath.Join(outDir, "legal", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return finish(err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return finish(err)
		}
		legalInputs[name] = sha256Hex(data)
	}

	var runtimeLibs string
	switch ge["GOOS"] {
	case "linux":
		out, _, _, err := runLogged(root, envSlice, &steps, true, "ldd", binPath)
		if err != nil {
			return finish(err)
		}
		runtimeLibs = string(out)
	case "darwin":
		out, _, _, err := runLogged(root, envSlice, &steps, true, "otool", "-L", binPath)
		if err != nil {
			return finish(err)
		}
		runtimeLibs = string(out)
	default:
		out, _, _, err := runLogged(root, envSlice, &steps, true, "objdump", "-p", binPath)
		if err != nil {
			return finish(err)
		}
		runtimeLibs = string(out)
		matches := dllNameRe.FindAllStringSubmatch(runtimeLibs, -1)
		allowedDLL := map[string]bool{
			"kernel32.dll": true, "msvcrt.dll": true, "ntdll.dll": true, "ws2_32.dll": true,
			"advapi32.dll": true, "shell32.dll": true, "user32.dll": true, "iphlpapi.dll": true,
			"bcrypt.dll": true, "secur32.dll": true, "crypt32.dll": true, "ole32.dll": true,
			"oleaut32.dll": true, "combase.dll": true, "ucrtbase.dll": true,
		}
		if len(matches) == 0 {
			return finish(fmt.Errorf("non-system Windows runtime dependency check found no DLL imports"))
		}
		for _, m := range matches {
			dll := strings.ToLower(m[1])
			if !allowedDLL[dll] && !strings.HasPrefix(dll, "api-ms-win-") {
				return finish(fmt.Errorf("non-system Windows runtime dependency requires explicit reviewed redistribution: %s", m[1]))
			}
		}
	}

	binData, err := readBoundedRegular(binPath, 128*1024*1024)
	if err != nil {
		return finish(err)
	}
	goResolved, _ := exec.LookPath(goBin)
	if goResolved == "" {
		goResolved = goBin
	}
	if realGo, err := filepath.EvalSymlinks(goResolved); err == nil {
		goResolved = realGo
	}
	ccResolved, _ := exec.LookPath(cc)
	if ccResolved == "" {
		ccResolved = cc
	}
	if realCC, err := filepath.EvalSymlinks(ccResolved); err == nil {
		ccResolved = realCC
	}
	goBinData, err := readBoundedRegular(goResolved, 128*1024*1024)
	if err != nil {
		return finish(err)
	}
	ccBinData, err := readBoundedRegular(ccResolved, 128*1024*1024)
	if err != nil {
		return finish(err)
	}
	catAssetBytes, err := readBoundedRegular(filepath.Join(root, "internal", "assets", "catalog.json"), 128*1024*1024)
	if err != nil {
		return finish(err)
	}
	buildEnvSummary := map[string]string{}
	for _, k := range []string{"GOENV", "GOWORK", "GOTOOLCHAIN", "GOFLAGS", "CGO_ENABLED", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_FFLAGS", "CGO_LDFLAGS", "MACOSX_DEPLOYMENT_TARGET"} {
		buildEnvSummary[k] = envMap[k]
	}

	manifest := map[string]any{
		"formatVersion":    1,
		"product":          "argo-cd",
		"platform":         platform,
		"binary":           binName,
		"binarySHA256":     sha256Hex(binData),
		"identity":         identity,
		"goBuild":          metadata,
		"goEnvironment":    ge,
		"buildEnvironment": buildEnvSummary,
		"compiler":         compilerStr,
		"toolSHA256":       map[string]string{"go": sha256Hex(goBinData), "cc": sha256Hex(ccBinData)},
		"runtimeLibraries": hexAddrRe.ReplaceAllString(runtimeLibs, "ADDRESS"),
		"sourceInputs":     sources,
		"legalInputs":      legalInputs,
		"catalogSHA256":    sha256Hex(catAssetBytes),
	}
	if winCfgRaw != nil {
		manifest["windowsRuntime"] = winCfgRaw
	}
	manifestBytes, err := canonicalPrettyJSON(manifest)
	if err != nil {
		return finish(err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "manifest.json"), manifestBytes, 0o644); err != nil {
		return finish(err)
	}
	report["manifest"] = "manifest.json"
	report["binarySHA256"] = manifest["binarySHA256"]
	report["platform"] = platform
	return finish(nil)
}

func cmdNativePackage(args []string) error {
	fs := flag.NewFlagSet("native-package", flag.ContinueOnError)
	outputFlag := fs.String("output", "", "output directory")
	manifestFlag := fs.String("manifest", "", "build manifest path")
	rootFlag := fs.String("root", "", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *outputFlag == "" || *manifestFlag == "" {
		return fmt.Errorf("--output and --manifest are required")
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	return runNativePackage(root, *manifestFlag, *outputFlag, true)
}

func runNativePackage(root, manifestArg, outputArg string, emitStdout bool) error {
	steps := []stepLog{}
	report := map[string]any{
		"passed":  false,
		"command": os.Args,
	}
	created := false
	outDir := ""

	finish := func(opErr error) error {
		report["steps"] = steps
		if opErr != nil {
			report["error"] = opErr.Error()
		} else {
			report["passed"] = true
		}
		if created && outDir != "" {
			if data, err := canonicalPrettyJSON(report); err == nil {
				_ = os.WriteFile(filepath.Join(outDir, "result.json"), data, 0o644)
			}
		}
		if emitStdout {
			compact, _ := canonicalCompactJSON(report)
			_, _ = os.Stdout.Write(compact)
		}
		return opErr
	}

	absOut, err := validateOutputPath(root, outputArg)
	if err != nil {
		return finish(err)
	}
	outDir = absOut

	envMap, envSlice := sanitizedBuildEnv()
	goBin, err := resolveGoBin(envMap)
	if err != nil {
		return finish(err)
	}

	manifestPath, err := filepath.Abs(manifestArg)
	if err != nil {
		return finish(err)
	}
	manifestRaw, err := readBoundedRegular(manifestPath, 4*1024*1024)
	if err != nil {
		return finish(err)
	}
	var m map[string]any
	if err := json.Unmarshal(manifestRaw, &m); err != nil {
		return finish(err)
	}
	folder := filepath.Dir(manifestPath)
	fmtVer, _ := m["formatVersion"].(float64)
	prod, _ := m["product"].(string)
	platform, _ := m["platform"].(string)
	if fmtVer != 1 || prod != "argo-cd" || !supportedPlatforms[platform] {
		return finish(fmt.Errorf("invalid build manifest identity/platform"))
	}
	identity, _ := m["identity"].(map[string]any)
	version, _ := identity["serverVersion"].(string)
	if !semverRe.MatchString(version) {
		return finish(fmt.Errorf("unsafe server version"))
	}
	binName := "argocd-ls"
	if strings.HasPrefix(platform, "windows/") {
		binName = "argocd-ls.exe"
	}
	if m["binary"] != binName {
		return finish(fmt.Errorf("unexpected binary path"))
	}
	binPath := filepath.Join(folder, binName)
	binData, err := readBoundedRegular(binPath, 128*1024*1024)
	if err != nil {
		return finish(err)
	}
	if sha256Hex(binData) != m["binarySHA256"] {
		return finish(fmt.Errorf("binary hash differs from build manifest"))
	}

	metaBytes, _, _, err := runLogged(root, envSlice, &steps, true, goBin, "version", "-m", "-json", binPath)
	if err != nil {
		return finish(err)
	}
	var metadata map[string]any
	if err := json.Unmarshal(metaBytes, &metadata); err != nil {
		return finish(err)
	}
	settings := map[string]string{}
	if rawSettings, ok := metadata["Settings"].([]any); ok {
		for _, item := range rawSettings {
			kv, _ := item.(map[string]any)
			k, _ := kv["Key"].(string)
			v, _ := kv["Value"].(string)
			settings[k] = v
		}
	}
	mainMod, _ := metadata["Main"].(map[string]any)
	if !reflect.DeepEqual(metadata, m["goBuild"]) || mainMod["Path"] != modulePath || settings["GOOS"]+"/"+settings["GOARCH"] != platform {
		return finish(fmt.Errorf("embedded Go platform/module/build metadata mismatch"))
	}
	identBytes, _, _, err := runLogged(root, envSlice, &steps, true, binPath, "version", "--json")
	if err != nil {
		return finish(err)
	}
	var liveIdentity map[string]any
	if err := json.Unmarshal(identBytes, &liveIdentity); err != nil {
		return finish(err)
	}
	if !reflect.DeepEqual(liveIdentity, identity) || identity["product"] != "argo-cd" {
		return finish(fmt.Errorf("native identity mismatch"))
	}
	buildMode, _ := identity["buildMode"].(string)
	if buildMode != "development" && buildMode != "release" {
		return finish(fmt.Errorf("unknown build mode"))
	}
	if buildMode == "release" {
		dirty, _ := identity["dirty"].(bool)
		sc, _ := identity["sourceCommit"].(string)
		if dirty || !sha40Re.MatchString(sc) || !releaseSemverRe.MatchString(version) {
			return finish(fmt.Errorf("invalid release provenance"))
		}
	}

	actualGoBytes, _, _, err := runLogged(root, envSlice, &steps, true, goBin, "env", "-json", "GOROOT", "GOVERSION")
	if err != nil {
		return finish(err)
	}
	var actualGo map[string]string
	if err := json.Unmarshal(actualGoBytes, &actualGo); err != nil {
		return finish(err)
	}
	wantGo, err := expectedGoVersion(root)
	if err != nil {
		return finish(err)
	}
	if actualGo["GOVERSION"] != wantGo || metadata["GoVersion"] != wantGo {
		return finish(fmt.Errorf("legal source toolchain version differs from pinned build"))
	}

	expectedLegal := map[string]bool{
		"LICENSE":             true,
		"licenses/go/LICENSE": true,
		"licenses/go/PATENTS": true,
		"NOTICE.txt":          true,
	}
	var winCfg *windowsRuntimeConfig
	if strings.HasPrefix(platform, "windows/") {
		rawWin, err := readBoundedRegular(filepath.Join(root, "tools", "windows-runtime.json"), 4*1024*1024)
		if err != nil {
			return finish(err)
		}
		var winMap map[string]any
		if err := json.Unmarshal(rawWin, &winMap); err != nil {
			return finish(err)
		}
		if !reflect.DeepEqual(m["windowsRuntime"], winMap) {
			return finish(fmt.Errorf("windows runtime provenance differs from fixed source"))
		}
		var cfg windowsRuntimeConfig
		if err := json.Unmarshal(rawWin, &cfg); err != nil {
			return finish(err)
		}
		winCfg = &cfg
		for name := range cfg.LegalFiles {
			expectedLegal["licenses/windows-runtime/"+name] = true
		}
	}

	deps, _ := metadata["Deps"].([]any)
	for _, rawDep := range deps {
		dep, _ := rawDep.(map[string]any)
		depPath, _ := dep["Path"].(string)
		depDir := filepath.Join(root, "vendor", filepath.FromSlash(depPath))
		err := filepath.WalkDir(depDir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			switch d.Name() {
			case "LICENSE", "LICENSE.libyaml", "NOTICE", "PATENTS", "COPYING":
				rel, err := filepath.Rel(filepath.Join(root, "vendor"), p)
				if err != nil {
					return err
				}
				expectedLegal["licenses/"+filepath.ToSlash(rel)] = true
			}
			return nil
		})
		if err != nil {
			return finish(err)
		}
	}

	catalogBytes, err := readBoundedRegular(filepath.Join(root, "compat", "catalog.lock.json"), 128*1024*1024)
	if err != nil {
		return finish(err)
	}
	var catalog map[string]any
	if err := json.Unmarshal(catalogBytes, &catalog); err != nil {
		return finish(err)
	}
	crdLegals, err := extractCRDLegalSources(catalog)
	if err != nil {
		return finish(err)
	}
	crdLegalMap := map[string]string{}
	for _, item := range crdLegals {
		b, err := readBoundedRegular(filepath.Join(root, filepath.FromSlash(item.LocalPath)), 4*1024*1024)
		if err != nil {
			return finish(err)
		}
		if sha256Hex(b) != item.SHA256 {
			return finish(fmt.Errorf("CRD legal source changed"))
		}
		legalName := "licenses/argo-cd/" + item.SHA256 + "/" + item.Path
		expectedLegal[legalName] = true
		crdLegalMap[legalName] = item.SHA256
	}

	rawLegalInputs, ok := m["legalInputs"].(map[string]any)
	if !ok {
		return finish(fmt.Errorf("legal inventory differs from actual included dependencies/assets"))
	}
	actualLegalSet := map[string]bool{}
	for k := range rawLegalInputs {
		actualLegalSet[k] = true
	}
	if !reflect.DeepEqual(actualLegalSet, expectedLegal) {
		return finish(fmt.Errorf("legal inventory differs from actual included dependencies/assets"))
	}

	files := map[string][]byte{binName: binData}
	for p, rawHash := range rawLegalInputs {
		expectedHash, _ := rawHash.(string)
		if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
			return finish(fmt.Errorf("unsafe legal archive path: %s", p))
		}
		for _, part := range strings.Split(p, "/") {
			if part == ".." || part == "" {
				return finish(fmt.Errorf("unsafe legal archive path: %s", p))
			}
		}
		val, err := readBoundedRegular(filepath.Join(folder, "legal", filepath.FromSlash(p)), 4*1024*1024)
		if err != nil {
			return finish(err)
		}
		if sha256Hex(val) != expectedHash {
			return finish(fmt.Errorf("build legal input hash mismatch: %s", p))
		}
		if strings.HasPrefix(p, "licenses/go/") {
			want, err := readBoundedRegular(filepath.Join(actualGo["GOROOT"], path.Base(p)), 4*1024*1024)
			if err != nil || !bytes.Equal(want, val) {
				return finish(fmt.Errorf("Go legal text differs from pinned toolchain source"))
			}
		} else if strings.HasPrefix(p, "licenses/windows-runtime/") {
			rel := strings.TrimPrefix(p, "licenses/windows-runtime/")
			if winCfg == nil || sha256Hex(val) != winCfg.LegalFiles[rel] {
				return finish(fmt.Errorf("windows runtime notice differs from fixed source"))
			}
		} else if claimed, ok := crdLegalMap[p]; ok {
			if sha256Hex(val) != claimed {
				return finish(fmt.Errorf("CRD legal text differs from pinned source"))
			}
		} else if p == "LICENSE" {
			want, err := readBoundedRegular(filepath.Join(root, "LICENSE"), 4*1024*1024)
			if err != nil || !bytes.Equal(want, val) {
				return finish(fmt.Errorf("current project license differs from build"))
			}
		} else if strings.HasPrefix(p, "licenses/") {
			rel := strings.TrimPrefix(p, "licenses/")
			want, err := readBoundedRegular(filepath.Join(root, "vendor", filepath.FromSlash(rel)), 4*1024*1024)
			if err != nil || !bytes.Equal(want, val) {
				return finish(fmt.Errorf("current dependency license differs from build"))
			}
		}
		files[p] = val
	}

	hasArgoCDLegal := false
	for p := range files {
		if strings.HasPrefix(p, "licenses/argo-cd/") {
			hasArgoCDLegal = true
			break
		}
	}
	if _, ok1 := files["LICENSE"]; !ok1 {
		return finish(fmt.Errorf("missing required legal inventory"))
	}
	if _, ok2 := files["licenses/go/LICENSE"]; !ok2 {
		return finish(fmt.Errorf("missing required legal inventory"))
	}
	if _, ok3 := files["NOTICE.txt"]; !ok3 || !hasArgoCDLegal {
		return finish(fmt.Errorf("missing required legal inventory"))
	}

	provBytes, err := canonicalPrettyJSON(m)
	if err != nil {
		return finish(err)
	}
	files["provenance/build.json"] = provBytes

	archiveRoot := "argocd-ls-" + version + "-" + strings.ReplaceAll(platform, "/", "-")
	archiveName := archiveRoot + ".tar.gz"
	if strings.HasPrefix(platform, "windows/") {
		archiveName = archiveRoot + ".zip"
	}

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return finish(err)
	}
	created = true
	archivePath := filepath.Join(outDir, archiveName)

	sortedNames := make([]string, 0, len(files))
	for k := range files {
		sortedNames = append(sortedNames, k)
	}
	sort.Strings(sortedNames)

	if strings.HasSuffix(archiveName, ".zip") {
		if err := writeDeterministicZip(archivePath, archiveRoot, binName, sortedNames, files); err != nil {
			return finish(err)
		}
	} else {
		if err := writeDeterministicTarGz(archivePath, archiveRoot, binName, sortedNames, files); err != nil {
			return finish(err)
		}
	}

	archiveData, err := readBoundedRegular(archivePath, 256*1024*1024)
	if err != nil {
		return finish(err)
	}
	fileDigests := map[string]string{}
	for _, k := range sortedNames {
		fileDigests[k] = sha256Hex(files[k])
	}
	pkg := map[string]any{
		"platform":            platform,
		"root":                archiveRoot,
		"archive":             archiveName,
		"archiveSHA256":       sha256Hex(archiveData),
		"binarySHA256":        m["binarySHA256"],
		"identity":            identity,
		"buildManifestSHA256": sha256Hex(manifestRaw),
		"files":               fileDigests,
	}
	pkgBytes, err := canonicalPrettyJSON(pkg)
	if err != nil {
		return finish(err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "package.json"), pkgBytes, 0o644); err != nil {
		return finish(err)
	}
	report["package"] = "package.json"
	report["archiveSHA256"] = pkg["archiveSHA256"]
	return finish(nil)
}

func writeDeterministicZip(dst, rootPrefix, binName string, names []string, files map[string][]byte) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	epoch := time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, name := range names {
		data := files[name]
		hdr := &zip.FileHeader{
			Name:     rootPrefix + "/" + name,
			Method:   zip.Store,
			Modified: epoch,
		}
		mode := fs.FileMode(0o644)
		if name == binName {
			mode = 0o755
		}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			return err
		}
		if _, err := w.Write(data); err != nil {
			_ = zw.Close()
			return err
		}
	}
	return zw.Close()
}

func writeDeterministicTarGz(dst, rootPrefix, binName string, names []string, files map[string][]byte) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	gw, err := gzip.NewWriterLevel(f, gzip.NoCompression)
	if err != nil {
		return err
	}
	gw.Name = ""
	gw.ModTime = time.Unix(0, 0)
	tw := tar.NewWriter(gw)
	for _, name := range names {
		data := files[name]
		mode := int64(0o644)
		if name == binName {
			mode = 0o755
		}
		hdr := &tar.Header{
			Name:    rootPrefix + "/" + name,
			Mode:    mode,
			Size:    int64(len(data)),
			ModTime: time.Unix(0, 0),
			Format:  tar.FormatUSTAR,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return err
		}
		if _, err := tw.Write(data); err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return err
		}
	}
	if err := tw.Close(); err != nil {
		_ = gw.Close()
		return err
	}
	return gw.Close()
}
