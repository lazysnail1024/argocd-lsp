// Command devtool provides pure-Go build, legal packaging, release staging,
// Helm installation, compatibility metadata, and E2E report verification tools.
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"gopkg.in/yaml.v3"
)

const modulePath = "github.com/lazysnail1024/argocd-lsp"

type (
	M         = map[string]any
	schemaRef struct{ APIVersion, Kind, Path, SHA256 string }
	catTarget struct {
		Version, UpstreamCommit string
		Schemas                 []schemaRef
		LocalRules              struct {
			SingleSourceRefs bool
			ProvenanceSHA256 string
		}
	}
	ruleEvFn struct {
		SourceID, Function, SHA256 string
		StartLine, EndLine         int
	}
	ruleEvDef struct {
		ID                     string
		BoundarySampleVersions []string
		ModeledActiveIntervals []struct{ From, Through string }
		Evidence               []struct {
			SourceID           string
			Functions, Callers []ruleEvFn
		}
	}
)

var (
	supportedPlatforms = map[string]bool{"linux/amd64": true, "linux/arm64": true, "darwin/amd64": true, "darwin/arm64": true, "windows/amd64": true}
	semverRe           = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?$`)
	releaseSemverRe    = regexp.MustCompile(`^(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:alpha|beta|rc)\.(?:0|[1-9][0-9]*))?$`)
	sha40Re            = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hexAddrRe          = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	dllNameRe          = regexp.MustCompile(`DLL Name:\s*(\S+)`)
	safeAssetNameRe    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

func runCaught(fn func()) (err error)           { defer wt.Catch(&err); fn(); return nil }
func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
func strField(m M, k string) string             { s, _ := m[k].(string); return s }
func main() {
	cmds := map[string]func([]string) error{"native-build": cmdNativeBuild, "native-package": cmdNativePackage, "release-version": cmdReleaseVersion, "release-stage": cmdReleaseStage, "release-collect": cmdReleaseCollect, "release-verify-tag": cmdReleaseVerifyTag, "verify-reports": cmdVerifyReports, "install-helm": cmdInstallHelm, "compat-metadata": cmdCompatMetadata, "normalize-schemas": cmdNormalizeSchemas, "lint-repo": cmdLintRepo, "formal-tla": cmdFormalTLA}
	if len(os.Args) < 2 || slices.Contains([]string{"-h", "--help", "help"}, os.Args[1]) {
		fmt.Fprintln(os.Stderr, "Usage: devtool <"+strings.Join(sortedKeys(cmds), "|")+"> [flags]")
		wt.Call1(len(os.Args) < 2, os.Exit, 2)
		return
	}
	fn, ok := cmds[os.Args[1]]
	err := wt.Pick(ok, func() error { return fn(os.Args[2:]) }, func() error { return fmt.Errorf("unknown subcommand %q", os.Args[1]) })()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}
func parseStrFlags(name string, args []string, defaults map[string]string, required ...string) map[string]string {
	fs, ptrs, out := flag.NewFlagSet(name, flag.ContinueOnError), map[string]*string{}, map[string]string{}
	for k, v := range defaults {
		ptrs[k] = fs.String(k, v, "")
	}
	wt.Chk(fs.Parse(args))
	for k, p := range ptrs {
		out[k] = *p
	}
	wt.Each(required, func(r string) { wt.Reqf(out[r] != "", "--%s is required", r) })
	return out
}
func findRepoRoot(explicit string) string {
	for dir := wt.Must(filepath.Abs(cmp.Or(explicit, "."))); ; dir = filepath.Dir(dir) {
		_, e1 := os.Stat(filepath.Join(dir, "go.mod"))
		_, e2 := os.Stat(filepath.Join(dir, "VERSION"))
		if explicit != "" || (e1 == nil && e2 == nil) {
			return dir
		}
		wt.Reqf(filepath.Dir(dir) != dir, "could not locate repository root containing go.mod and VERSION")
	}
}
func repoVersion(root string) string {
	return strings.TrimSpace(string(readReg(filepath.Join(root, "VERSION"), 1024)))
}
func gitBlobSHA1(data []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}
func readBounded(r io.Reader, limit int64, msg string) []byte {
	data := wt.Must(io.ReadAll(io.LimitReader(r, limit+1)))
	wt.Reqf(int64(len(data)) <= limit, "%s", msg)
	return data
}
func readReg(p string, limit int64) []byte {
	info, err := os.Lstat(p)
	wt.Reqf(err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() && info.Size() <= limit, "expected bounded regular file: %s: %v", p, err)
	f := wt.Must(os.Open(p))
	defer f.Close()
	wt.Reqf(wt.Must(f.Stat()).Mode().IsRegular(), "not a regular file: %s", p)
	return readBounded(f, limit, "input exceeds size limit: "+p)
}
func readJSON(p string, limit int64, dst any) []byte {
	raw := readReg(p, limit)
	wt.Chk(json.Unmarshal(raw, dst))
	return raw
}
func httpGetBounded(rawURL string, limit int64) []byte {
	resp := wt.Must((&http.Client{Timeout: 60 * time.Second}).Get(rawURL))
	defer resp.Body.Close()
	wt.Reqf(resp.StatusCode == http.StatusOK, "failed downloading %s: HTTP %d", rawURL, resp.StatusCode)
	return readBounded(resp.Body, limit, "download "+rawURL+" exceeded size limit")
}
func canonicalJSON(v any, pretty bool) []byte {
	buf := bytes.Buffer{}
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	wt.DoIf(pretty, func() { enc.SetIndent("", "  ") })
	wt.Chk(enc.Encode(v))
	return buf.Bytes()
}
func writeFile(p string, data []byte, mode os.FileMode) {
	wt.Chk(cmp.Or(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, data, mode)))
}
func validateOutputPath(root, out string) string {
	abs := wt.Must(filepath.Abs(out))
	_, err := os.Lstat(abs)
	wt.Reqf(os.IsNotExist(err), "output must not already exist: %s", abs)
	if rel, err := filepath.Rel(root, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		first := strings.Split(filepath.ToSlash(rel), "/")[0]
		wt.Reqf(first == "artifacts" || first == "build" || first == "dist", "in-checkout outputs must be under artifacts, build or dist")
	}
	return abs
}
func expectedGoVersion(root string) string {
	for _, line := range strings.Split(string(readReg(filepath.Join(root, "go.mod"), 1<<20)), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "go" {
			return "go" + f[1]
		}
	}
	wt.Reqf(false, "go version directive missing from go.mod")
	return ""
}
func sanitizedBuildEnv() (map[string]string, []string) {
	allowed := map[string]bool{"PATH": true, "HOME": true, "USERPROFILE": true, "HOMEDRIVE": true, "HOMEPATH": true, "TMPDIR": true, "TMP": true, "TEMP": true, "SYSTEMROOT": true, "SYSTEMDRIVE": true, "WINDIR": true, "COMSPEC": true, "PATHEXT": true, "LOCALAPPDATA": true, "APPDATA": true, "PROGRAMFILES": true, "PROGRAMFILES(X86)": true, "PROGRAMW6432": true, "GO": true, "GOROOT": true, "GOPATH": true, "GOCACHE": true, "GOMODCACHE": true, "GOTMPDIR": true, "CC": true}
	envMap := map[string]string{}
	for _, e := range os.Environ() {
		k, v, ok := strings.Cut(e, "=")
		wt.SetIf(ok && allowed[strings.ToUpper(k)], envMap, k, v)
	}
	maps.Copy(envMap, map[string]string{"GOENV": "off", "GOWORK": "off", "CGO_ENABLED": "1", "GOTOOLCHAIN": "local", "GOFLAGS": "", "GOPROXY": "off", "GOSUMDB": "off", "CGO_CFLAGS": "-O2 -g", "CGO_CPPFLAGS": "", "CGO_CXXFLAGS": "-O2 -g", "CGO_FFLAGS": "-O2 -g", "CGO_LDFLAGS": "-O2 -g", "MACOSX_DEPLOYMENT_TARGET": "13.0", "LC_ALL": "C"})
	return envMap, wt.Map(sortedKeys(envMap), func(k string) string { return k + "=" + envMap[k] })
}
func resolveGoBin(envMap map[string]string) string {
	return wt.Pick(envMap["GO"] != "" || envMap["GOROOT"] != "", func() string {
		return cmp.Or(envMap["GO"], filepath.Join(envMap["GOROOT"], "bin", wt.Pick(runtime.GOOS == "windows", "go.exe", "go")))
	}, func() string { return wt.Must(exec.LookPath("go")) })()
}
func resolveRealExe(name string) string {
	p, _ := exec.LookPath(name)
	p = cmp.Or(p, name)
	real, e1 := filepath.EvalSymlinks(p)
	abs, e2 := filepath.Abs(p)
	return wt.Pick(e1 == nil, real, wt.Pick(e2 == nil, abs, p))
}
func runLogged(cwd string, env []string, steps *[]M, required bool, name string, args ...string) ([]byte, int) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	stdout, stderr, cmd := bytes.Buffer{}, bytes.Buffer{}, exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = cwd, env, &stdout, &stderr
	err, code := cmd.Run(), 0
	wt.Set(&code, err != nil, -1)
	ee, ok := err.(*exec.ExitError)
	wt.DoIf(ok, func() { code = ee.ExitCode() })
	full := append([]string{name}, args...)
	*steps = append(*steps, M{"command": full, "cwd": cwd, "exit": code, "stdout": stdout.String(), "stderr": stderr.String()})
	wt.Reqf(!required || err == nil, "command failed: %v\n%s", full, stderr.String())
	return stdout.Bytes(), code
}
func runJSON(cwd string, env []string, steps *[]M, dst any, name string, args ...string) {
	out, _ := runLogged(cwd, env, steps, true, name, args...)
	wt.Chk(json.Unmarshal(out, dst))
}
func platformArtifacts(version, platform string) (binName, binAsset, rootPrefix, archiveName string) {
	wt.Reqf(supportedPlatforms[platform], "unsupported release platform: %s", platform)
	rootPrefix, win := fmt.Sprintf("argocd-ls-%s-%s", version, strings.ReplaceAll(platform, "/", "-")), strings.HasPrefix(platform, "windows/")
	return wt.Pick(win, "argocd-ls.exe", "argocd-ls"), rootPrefix + wt.Pick(win, ".exe", ""), rootPrefix, rootPrefix + wt.Pick(win, ".zip", ".tar.gz")
}
func isSafeArchivePath(p string) bool {
	return !strings.HasPrefix(p, "/") && !strings.Contains(p, "\\") && !strings.Contains("/"+p+"/", "//") && !strings.Contains("/"+p+"/", "/../")
}
func extractCRDLegalSources(root string) map[string][]byte {
	var cat struct {
		Versions []struct {
			Sources []struct{ Path, LocalPath, SHA256 string }
		}
	}
	readJSON(filepath.Join(root, "compat", "catalog.lock.json"), 128<<20, &cat)
	data := map[string][]byte{}
	for _, v := range cat.Versions {
		for _, s := range v.Sources {
			if key := "licenses/argo-cd/" + s.SHA256 + "/" + s.Path; (s.Path == "LICENSE" || s.Path == "NOTICE") && data[key] == nil {
				b := readReg(filepath.Join(root, filepath.FromSlash(s.LocalPath)), 4<<20)
				wt.Reqf(wt.SHA256Hex(b) == s.SHA256, "CRD legal input hash mismatch: %s", s.LocalPath)
				data[key] = b
			}
		}
	}
	return data
}
func collectDepLegalFiles(root, goBin string, envSlice []string, steps *[]M, deps []any) map[string][]byte {
	depPaths := wt.Map(deps, func(d any) string { return strField(d.(M), "Path") })
	if len(depPaths) == 0 {
		return map[string][]byte{}
	}
	out, _ := runLogged(root, envSlice, steps, true, goBin, append([]string{"list", "-mod=readonly", "-m", "-json"}, depPaths...)...)
	modDirs, legal := map[string]string{}, map[string][]byte{}
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var m struct{ Path, Dir string }
		wt.Chk(dec.Decode(&m))
		wt.SetIf(m.Path != "" && m.Dir != "", modDirs, m.Path, m.Dir)
	}
	for _, depPath := range depPaths {
		modDir, found := modDirs[depPath], false
		wt.Reqf(modDir != "", "missing module cache directory for linked module %s", depPath)
		wt.Chk(filepath.WalkDir(modDir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && slices.Contains([]string{"LICENSE", "LICENSE.libyaml", "NOTICE", "PATENTS", "COPYING"}, d.Name()) {
				legal["licenses/"+depPath+"/"+filepath.ToSlash(wt.Must(filepath.Rel(modDir, p)))], found = readReg(p, 4<<20), true
			}
			return err
		}))
		wt.Reqf(found, "missing legal inputs for linked module %s", depPath)
	}
	return legal
}
func runWithStepReport(emitStdout bool, fn func(*[]M, M, *bool, *string)) error {
	steps, report, created, outDir := []M{}, M{"passed": false, "command": os.Args}, false, ""
	opErr := runCaught(func() { fn(&steps, report, &created, &outDir) })
	report["steps"] = steps
	wt.SetIf(opErr != nil, report, "error", any(fmt.Sprint(opErr)))
	wt.SetIf(opErr == nil, report, "passed", any(true))
	wt.DoIf(created && outDir != "", func() { _ = os.WriteFile(filepath.Join(outDir, "result.json"), canonicalJSON(report, true), 0o644) })
	wt.DoIf(emitStdout, func() { _, _ = os.Stdout.Write(canonicalJSON(report, false)) })
	return opErr
}
func cmdNativeBuild(args []string) error {
	var fl map[string]string
	if err := runCaught(func() {
		fl = parseStrFlags("native-build", args, map[string]string{"output": "", "platform": "", "mode": "development", "version": "", "source-commit": "", "root": ""}, "output", "platform")
	}); err != nil {
		return err
	}
	return runWithStepReport(true, func(steps *[]M, report M, created *bool, outDir *string) {
		root, plat, mode, commit := findRepoRoot(fl["root"]), fl["platform"], fl["mode"], fl["source-commit"]
		version := cmp.Or(fl["version"], repoVersion(root)+"-dev")
		*outDir = validateOutputPath(root, fl["output"])
		wt.Reqf(supportedPlatforms[plat] && (mode == "development" || mode == "release") && semverRe.MatchString(version) && (mode != "release" || releaseSemverRe.MatchString(version)), "invalid platform, build mode, or server version")
		envMap, envSlice := sanitizedBuildEnv()
		goBin, ge := resolveGoBin(envMap), map[string]string{}
		runJSON(root, envSlice, steps, &ge, goBin, "env", "-json", "GOHOSTOS", "GOHOSTARCH", "GOOS", "GOARCH", "GOVERSION", "GOROOT", "CC")
		wt.Reqf(ge["GOVERSION"] == expectedGoVersion(root) && plat == ge["GOHOSTOS"]+"/"+ge["GOHOSTARCH"] && plat == ge["GOOS"]+"/"+ge["GOARCH"], "toolchain or actual native host platform mismatch")
		cc := cmp.Or(envMap["CC"], ge["CC"])
		ccVerBytes, _ := runLogged(root, envSlice, steps, true, cc, "--version")
		winCfgRaw, winToolRoot := M(nil), ""
		if ge["GOOS"] == "windows" {
			readJSON(filepath.Join(root, "tools", "windows-runtime.json"), 4<<20, &winCfgRaw)
			ccReal := resolveRealExe(cc)
			wt.Reqf(strings.ToLower(filepath.Base(ccReal)) == "gcc.exe", "windows static runtime requires the pinned gcc.exe installation")
			winToolRoot, report["windowsCompilerPath"] = filepath.Dir(filepath.Dir(ccReal)), ccReal
			for _, pair := range [][2]string{{"runtimeFiles", ""}, {"legalFiles", "licenses"}} {
				for name, h := range winCfgRaw[pair[0]].(M) {
					wt.Reqf(wt.SHA256Hex(readReg(filepath.Join(winToolRoot, pair[1], filepath.FromSlash(name)), 128<<20)) == h, "windows runtime %s differs: %s", pair[0], name)
				}
			}
		}
		headBytes, headExit := runLogged(root, envSlice, steps, false, "git", "rev-parse", "--verify", "HEAD")
		statusBytes, statusExit := runLogged(root, envSlice, steps, false, "git", "status", "--porcelain", "--untracked-files=all")
		headCommit := wt.Pick(headExit == 0, strings.TrimSpace(string(headBytes)), "")
		dirty := headCommit == "" || statusExit != 0 || len(statusBytes) > 0
		wt.Reqf((commit == "" || (sha40Re.MatchString(commit) && commit == headCommit)) && (mode != "release" || (commit != "" && headCommit != "" && !dirty)), "invalid source commit or dirty release checkout")
		lsOut, _ := runLogged(root, envSlice, steps, true, "git", "ls-files", "--cached", "--others", "--exclude-standard", "-z")
		nameSet, treeBlobs, sources := map[string]bool{}, map[string]string(nil), map[string]string{}
		wt.Each(bytes.Split(lsOut, []byte{0}), func(e []byte) { wt.SetIf(len(e) > 0, nameSet, string(e), true) })
		names := sortedKeys(nameSet)
		wt.Reqf(len(names) > 0, "empty source inventory")
		if commit != "" {
			treeOut, _ := runLogged(root, envSlice, steps, true, "git", "ls-tree", "-rz", headCommit)
			treeBlobs = map[string]string{}
			for _, e := range bytes.Split(treeOut, []byte{0}) {
				hdr, p, ok := bytes.Cut(e, []byte{'\t'})
				if f := strings.Fields(string(hdr)); ok && len(f) >= 3 {
					treeBlobs[string(p)] = f[2]
				}
			}
		}
		for _, name := range names {
			data := readReg(filepath.Join(root, filepath.FromSlash(name)), 128<<20)
			sources[name] = wt.SHA256Hex(data)
			wt.Reqf(treeBlobs == nil || treeBlobs[name] == gitBlobSHA1(data), "checkout bytes differ from requested commit: %s", name)
		}
		wt.Chk(os.MkdirAll(*outDir, 0o755))
		*created = true
		binName, _, _, _ := platformArtifacts(version, plat)
		binPath, ldflags := filepath.Join(*outDir, binName), fmt.Sprintf("-X %s/internal/buildinfo.ServerVersion=%s -X %s/internal/buildinfo.Dirty=%s -X %s/internal/buildinfo.BuildMode=%s", modulePath, version, modulePath, strconv.FormatBool(dirty), modulePath, mode)+wt.Pick(headCommit != "", " -X "+modulePath+"/internal/buildinfo.SourceCommit="+headCommit, "")+wt.Pick(winCfgRaw != nil, ` -linkmode=external -extldflags "-static -Wl,-Map,argocd-native-link.map"`, "")
		tmpDir := wt.Must(os.MkdirTemp("", "argocd-native-source-"))
		defer os.RemoveAll(tmpDir)
		snapshotDir := tmpDir
		resolved, err := filepath.EvalSymlinks(tmpDir)
		wt.Set(&snapshotDir, winCfgRaw != nil && err == nil, resolved)
		verifySources := func(dst, phase string) {
			for _, name := range names {
				val := readReg(filepath.Join(root, filepath.FromSlash(name)), 128<<20)
				wt.Reqf(wt.SHA256Hex(val) == sources[name], "source changed %s: %s", phase, name)
				wt.Call3(dst != "", writeFile, filepath.Join(dst, filepath.FromSlash(name)), val, os.FileMode(0o644))
			}
		}
		verifySources(snapshotDir, "before snapshot")
		runLogged(snapshotDir, envSlice, steps, true, goBin, "build", "-mod=readonly", "-buildvcs=false", "-trimpath", "-ldflags", ldflags, "-o", binPath, "./cmd/argocd-ls")
		if winCfgRaw != nil {
			linkMap := readReg(filepath.Join(snapshotDir, "argocd-native-link.map"), 128<<20)
			writeFile(filepath.Join(*outDir, "native-link.map"), linkMap, 0o644)
			report["linkMap"] = M{"file": "native-link.map", "sha256": wt.SHA256Hex(linkMap), "buildDirectory": snapshotDir}
		}
		verifySources("", "during build")
		metadata, identity := M{}, M{}
		runJSON(root, envSlice, steps, &metadata, goBin, "version", "-m", "-json", binPath)
		runJSON(root, envSlice, steps, &identity, binPath, "version", "--json")
		wt.Reqf((headCommit == "" && identity["sourceCommit"] == nil || headCommit != "" && strField(identity, "sourceCommit") == headCommit) && identity["dirty"] == dirty && identity["buildMode"] == mode && identity["serverVersion"] == version, "built identity does not match requested provenance")
		legal := map[string][]byte{"LICENSE": readReg(filepath.Join(root, "LICENSE"), 4<<20), "licenses/go/LICENSE": readReg(filepath.Join(ge["GOROOT"], "LICENSE"), 4<<20), "licenses/go/PATENTS": readReg(filepath.Join(ge["GOROOT"], "PATENTS"), 4<<20)}
		if winCfgRaw != nil {
			for name, h := range winCfgRaw["legalFiles"].(M) {
				b := readReg(filepath.Join(winToolRoot, "licenses", filepath.FromSlash(name)), 4<<20)
				wt.Reqf(wt.SHA256Hex(b) == h, "windows runtime notice changed during build: %s", name)
				legal["licenses/windows-runtime/"+name] = b
			}
		}
		deps, _ := metadata["Deps"].([]any)
		maps.Copy(legal, collectDepLegalFiles(root, goBin, envSlice, steps, deps))
		maps.Copy(legal, extractCRDLegalSources(root))
		legal["NOTICE.txt"] = []byte("Original server: MIT, Copyright (c) 2026 snail (lazysnail1024).\nArgo CD embedded schemas are normalized derivatives of the pinned Apache-2.0 CRDs.\nGo standard-library/runtime, linked modules and native parser legal texts are included unchanged.\nThis native package does not contain the Rust Zed adapter.\n" + wt.Pick(winCfgRaw != nil, "Windows runtime is statically linked from the fixed MinGW-Builds distribution; full MinGW, winpthreads and GCC runtime notices are included.\n", ""))
		legalInputs, buildEnvSummary := map[string]string{}, map[string]string{}
		for name, data := range legal {
			writeFile(filepath.Join(*outDir, "legal", filepath.FromSlash(name)), data, 0o644)
			legalInputs[name] = wt.SHA256Hex(data)
		}
		wt.Each([]string{"GOENV", "GOWORK", "GOTOOLCHAIN", "GOFLAGS", "CGO_ENABLED", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_FFLAGS", "CGO_LDFLAGS", "MACOSX_DEPLOYMENT_TARGET"}, func(k string) { buildEnvSummary[k] = envMap[k] })
		manifest := M{"formatVersion": 1, "product": "argo-cd", "platform": plat, "binary": binName, "binarySHA256": wt.SHA256Hex(readReg(binPath, 128<<20)), "identity": identity, "goBuild": metadata, "goEnvironment": ge, "buildEnvironment": buildEnvSummary, "compiler": string(ccVerBytes), "toolSHA256": map[string]string{"go": wt.SHA256Hex(readReg(resolveRealExe(goBin), 128<<20)), "cc": wt.SHA256Hex(readReg(resolveRealExe(cc), 128<<20))}, "runtimeLibraries": hexAddrRe.ReplaceAllString(inspectRuntimeLibs(root, envSlice, steps, ge["GOOS"], binPath), "ADDRESS"), "sourceInputs": sources, "legalInputs": legalInputs, "catalogSHA256": wt.SHA256Hex(readReg(filepath.Join(root, "internal", "assets", "catalog.json"), 128<<20))}
		wt.SetIf(winCfgRaw != nil, manifest, "windowsRuntime", any(winCfgRaw))
		writeFile(filepath.Join(*outDir, "manifest.json"), canonicalJSON(manifest, true), 0o644)
		report["manifest"], report["binarySHA256"], report["platform"] = "manifest.json", manifest["binarySHA256"], plat
	})
}
func inspectRuntimeLibs(root string, envSlice []string, steps *[]M, goos, binPath string) string {
	if goos == "linux" || goos == "darwin" {
		out, _ := runLogged(root, envSlice, steps, true, wt.Pick(goos == "linux", "ldd", "otool"), wt.Pick(goos == "linux", []string{binPath}, []string{"-L", binPath})...)
		return string(out)
	}
	out, _ := runLogged(root, envSlice, steps, true, "objdump", "-p", binPath)
	matches, allowed := dllNameRe.FindAllStringSubmatch(string(out), -1), map[string]bool{"kernel32.dll": true, "msvcrt.dll": true, "ntdll.dll": true, "ws2_32.dll": true, "advapi32.dll": true, "shell32.dll": true, "user32.dll": true, "iphlpapi.dll": true, "bcrypt.dll": true, "secur32.dll": true, "crypt32.dll": true, "ole32.dll": true, "oleaut32.dll": true, "combase.dll": true, "ucrtbase.dll": true}
	wt.Reqf(len(matches) > 0, "non-system Windows runtime dependency check found no DLL imports")
	dllLines := make([]string, 0, len(matches))
	wt.Each(matches, func(m []string) {
		dll := strings.ToLower(m[1])
		wt.Reqf(allowed[dll] || strings.HasPrefix(dll, "api-ms-win-"), "non-system Windows runtime dependency requires explicit reviewed redistribution: %s", m[1])
		dllLines = append(dllLines, strings.TrimSpace(m[0]))
	})
	return strings.Join(dllLines, "\n") + "\n"
}
func cmdNativePackage(args []string) error {
	var fl map[string]string
	if err := runCaught(func() {
		fl = parseStrFlags("native-package", args, map[string]string{"output": "", "manifest": "", "root": ""}, "output", "manifest")
	}); err != nil {
		return err
	}
	return runNativePackage(findRepoRoot(fl["root"]), fl["manifest"], fl["output"], true)
}
func runNativePackage(root, manifestArg, outputArg string, emitStdout bool) error {
	return runWithStepReport(emitStdout, func(steps *[]M, report M, created *bool, outDir *string) {
		*outDir = validateOutputPath(root, outputArg)
		envMap, envSlice := sanitizedBuildEnv()
		goBin, manifestPath, m := resolveGoBin(envMap), wt.Must(filepath.Abs(manifestArg)), M{}
		manifestRaw := readJSON(manifestPath, 16<<20, &m)
		folder, platform := filepath.Dir(manifestPath), m["platform"].(string)
		wt.Reqf(m["formatVersion"] == float64(1) && m["product"] == "argo-cd" && supportedPlatforms[platform], "invalid build manifest identity/platform")
		identity, _ := m["identity"].(M)
		version, _ := identity["serverVersion"].(string)
		wt.Reqf(semverRe.MatchString(version), "unsafe server version")
		binName, _, archiveRoot, archiveName := platformArtifacts(version, platform)
		wt.Reqf(m["binary"] == binName, "unexpected binary path")
		binPath := filepath.Join(folder, binName)
		binData := readReg(binPath, 128<<20)
		wt.Reqf(wt.SHA256Hex(binData) == m["binarySHA256"], "binary hash differs from build manifest")
		metadata, liveIdentity, settings := M{}, M{}, map[string]string{}
		runJSON(root, envSlice, steps, &metadata, goBin, "version", "-m", "-json", binPath)
		rawSettings, _ := metadata["Settings"].([]any)
		wt.Each(rawSettings, func(item any) { kv, _ := item.(M); settings[strField(kv, "Key")] = strField(kv, "Value") })
		mainMod, _ := metadata["Main"].(M)
		wt.Reqf(reflect.DeepEqual(metadata, m["goBuild"]) && mainMod["Path"] == modulePath && settings["GOOS"]+"/"+settings["GOARCH"] == platform, "embedded Go platform/module/build metadata mismatch")
		runJSON(root, envSlice, steps, &liveIdentity, binPath, "version", "--json")
		buildMode, dirty, sc := strField(identity, "buildMode"), identity["dirty"] == true, strField(identity, "sourceCommit")
		wt.Reqf(reflect.DeepEqual(liveIdentity, identity) && identity["product"] == "argo-cd" && (buildMode == "development" || buildMode == "release") && (buildMode != "release" || (!dirty && sha40Re.MatchString(sc) && releaseSemverRe.MatchString(version))), "native identity or release provenance mismatch")
		actualGo, wantGo := map[string]string{}, expectedGoVersion(root)
		runJSON(root, envSlice, steps, &actualGo, goBin, "env", "-json", "GOROOT", "GOVERSION")
		wt.Reqf(actualGo["GOVERSION"] == wantGo && metadata["GoVersion"] == wantGo, "legal source toolchain version differs from pinned build")
		expectedLegal, winLegal := map[string]bool{"LICENSE": true, "licenses/go/LICENSE": true, "licenses/go/PATENTS": true, "NOTICE.txt": true}, M(nil)
		if strings.HasPrefix(platform, "windows/") {
			winMap := M{}
			readJSON(filepath.Join(root, "tools", "windows-runtime.json"), 4<<20, &winMap)
			wt.Reqf(reflect.DeepEqual(m["windowsRuntime"], winMap), "windows runtime provenance differs from fixed source")
			winLegal = winMap["legalFiles"].(M)
			for name := range winLegal {
				expectedLegal["licenses/windows-runtime/"+name] = true
			}
		}
		deps, _ := metadata["Deps"].([]any)
		depLegal, crdData := collectDepLegalFiles(root, goBin, envSlice, steps, deps), extractCRDLegalSources(root)
		wt.AddSet(expectedLegal, append(sortedKeys(depLegal), sortedKeys(crdData)...)...)
		rawLegalInputs, ok := m["legalInputs"].(M)
		wt.Reqf(ok && slices.Equal(sortedKeys(rawLegalInputs), sortedKeys(expectedLegal)), "legal inventory differs from actual included dependencies/assets")
		files, hasArgo := map[string][]byte{binName: binData}, false
		for p, rawHash := range rawLegalInputs {
			wt.Reqf(isSafeArchivePath(p), "unsafe legal archive path: %s", p)
			val := readReg(filepath.Join(folder, "legal", filepath.FromSlash(p)), 4<<20)
			wt.Reqf(wt.SHA256Hex(val) == rawHash, "build legal input hash mismatch: %s", p)
			switch {
			case strings.HasPrefix(p, "licenses/go/"):
				wt.Reqf(bytes.Equal(readReg(filepath.Join(actualGo["GOROOT"], path.Base(p)), 4<<20), val), "Go legal text differs")
			case strings.HasPrefix(p, "licenses/windows-runtime/"):
				wt.Reqf(winLegal != nil && wt.SHA256Hex(val) == winLegal[strings.TrimPrefix(p, "licenses/windows-runtime/")], "windows runtime notice differs")
			case crdData[p] != nil:
				wt.Reqf(bytes.Equal(crdData[p], val), "CRD legal text differs")
				hasArgo = true
			case p == "LICENSE":
				wt.Reqf(bytes.Equal(readReg(filepath.Join(root, "LICENSE"), 4<<20), val), "current project license differs")
			case strings.HasPrefix(p, "licenses/"):
				wt.Reqf(bytes.Equal(depLegal[p], val), "current dependency license differs")
			}
			files[p] = val
		}
		wt.Reqf(files["LICENSE"] != nil && files["licenses/go/LICENSE"] != nil && files["NOTICE.txt"] != nil && hasArgo, "missing required legal inventory")
		files["provenance/build.json"] = canonicalJSON(m, true)
		wt.Chk(os.MkdirAll(*outDir, 0o755))
		*created = true
		archivePath, sortedNames, fileDigests := filepath.Join(*outDir, archiveName), sortedKeys(files), map[string]string{}
		writeDeterministicArchive(archivePath, archiveRoot, binName, sortedNames, files)
		wt.Each(sortedNames, func(k string) { fileDigests[k] = wt.SHA256Hex(files[k]) })
		pkg := M{"platform": platform, "root": archiveRoot, "archive": archiveName, "archiveSHA256": wt.SHA256Hex(readReg(archivePath, 256<<20)), "binarySHA256": m["binarySHA256"], "identity": identity, "buildManifestSHA256": wt.SHA256Hex(manifestRaw), "files": fileDigests}
		writeFile(filepath.Join(*outDir, "package.json"), canonicalJSON(pkg, true), 0o644)
		report["package"], report["archiveSHA256"] = "package.json", pkg["archiveSHA256"]
	})
}
func writeDeterministicArchive(dst, rootPrefix, binName string, names []string, files map[string][]byte) {
	f := wt.Must(os.Create(dst))
	defer f.Close()
	if strings.HasSuffix(dst, ".zip") {
		zw, epoch := zip.NewWriter(f), time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
		for _, name := range names {
			hdr := &zip.FileHeader{Name: rootPrefix + "/" + name, Method: zip.Store, Modified: epoch}
			hdr.SetMode(wt.Pick(name == binName, fs.FileMode(0o755), fs.FileMode(0o644)))
			wt.Must(wt.Must(zw.CreateHeader(hdr)).Write(files[name]))
		}
		wt.Chk(zw.Close())
		return
	}
	gw := wt.Must(gzip.NewWriterLevel(f, gzip.NoCompression))
	gw.Name, gw.ModTime = "", time.Unix(0, 0)
	tw := tar.NewWriter(gw)
	for _, name := range names {
		data := files[name]
		wt.Chk(tw.WriteHeader(&tar.Header{Name: rootPrefix + "/" + name, Mode: wt.Pick[int64](name == binName, 0o755, 0o644), Size: int64(len(data)), ModTime: time.Unix(0, 0), Format: tar.FormatUSTAR}))
		wt.Must(tw.Write(data))
	}
	wt.Chk(cmp.Or(tw.Close(), gw.Close()))
}
func readArchiveFiles(data []byte, archiveName, rootPrefix string) map[string][]byte {
	files, prefix, total := map[string][]byte{}, rootPrefix+"/", int64(0)
	const maxFile = 128 << 20
	add := func(name string, value []byte) {
		rel := strings.TrimPrefix(name, prefix)
		_, dup := files[rel]
		wt.Reqf(strings.HasPrefix(name, prefix) && isSafeArchivePath(name) && !dup, "unsafe or duplicate release archive member: %s", name)
		total += int64(len(value))
		wt.Reqf(total <= 256<<20, "release archive content exceeds its size limit")
		files[rel] = value
	}
	if strings.HasSuffix(archiveName, ".zip") {
		for _, e := range wt.Must(zip.NewReader(bytes.NewReader(data), int64(len(data)))).File {
			wt.Reqf(!e.FileInfo().IsDir() && e.Mode().IsRegular() && e.UncompressedSize64 <= maxFile, "release archive must contain bounded regular files")
			add(e.Name, func() []byte {
				rc := wt.Must(e.Open())
				defer rc.Close()
				return readBounded(rc, maxFile, "release archive must contain bounded regular files")
			}())
		}
		return files
	}
	gr := wt.Must(gzip.NewReader(bytes.NewReader(data)))
	defer gr.Close()
	for tr := tar.NewReader(gr); ; {
		hdr, err := tr.Next()
		if err == io.EOF {
			return files
		}
		wt.Chk(err)
		wt.Reqf(hdr.Typeflag == tar.TypeReg && hdr.Size >= 0 && hdr.Size <= maxFile, "release archive must contain bounded regular files")
		add(hdr.Name, readBounded(tr, maxFile, "release archive must contain bounded regular files"))
	}
}
func checkReleaseInputs(root, version, commit string) {
	wt.Reqf(releaseSemverRe.MatchString(version) && repoVersion(root) == version && sha40Re.MatchString(commit), "release requires exact semver matching VERSION and exact source commit")
	gitOut := func(a ...string) ([]byte, error) { c := exec.Command("git", a...); c.Dir = root; return c.Output() }
	headOut, e1 := gitOut("rev-parse", "HEAD")
	statusOut, e2 := gitOut("status", "--porcelain", "--untracked-files=all")
	wt.Reqf(e1 == nil && e2 == nil && strings.TrimSpace(string(headOut)) == commit && len(statusOut) == 0, "release assets require the exact clean committed source")
}
func checkReleaseIdentity(identity M, version, commit string) {
	for k, want := range (M{"product": "argo-cd", "serverVersion": version, "adapterContractVersion": float64(1), "analysisReady": true, "sourceCommit": commit, "dirty": false, "buildMode": "release", "configSchemaVersions": []any{float64(1), float64(2)}, "reportSchemaVersions": []any{float64(1)}}) {
		wt.Reqf(reflect.DeepEqual(identity[k], want), "native identity mismatch (%s)", k)
	}
}
func publishAtomicDir(root, outArg string, files map[string][]byte) {
	absOut := validateOutputPath(root, outArg)
	wt.Chk(os.MkdirAll(filepath.Dir(absOut), 0o755))
	tmpParent := wt.Must(os.MkdirTemp(filepath.Dir(absOut), ".release-stage-"))
	defer os.RemoveAll(tmpParent)
	stageDir := filepath.Join(tmpParent, "assets")
	wt.Chk(os.Mkdir(stageDir, 0o755))
	for name, data := range files {
		mode, dst := wt.Pick(strings.HasPrefix(name, "argocd-ls-") && !strings.HasSuffix(name, ".zip") && !strings.HasSuffix(name, ".tar.gz"), os.FileMode(0o755), os.FileMode(0o644)), filepath.Join(stageDir, name)
		wt.Chk(os.WriteFile(dst, data, mode))
		_ = os.Chmod(dst, mode)
	}
	wt.Chk(os.Rename(stageDir, absOut))
}
func checkReleaseRecord(record M, files map[string][]byte, version, commit string) {
	platform, _ := record["platform"].(string)
	executable, binaryName, rootPrefix, archiveName := platformArtifacts(version, platform)
	pkg, ok := record["package"].(M)
	wt.Reqf(ok && record["schemaVersion"] == float64(1) && record["product"] == "argo-cd" && record["version"] == version && record["sourceCommit"] == commit && record["binaryAsset"] == binaryName && record["archiveAsset"] == archiveName, "release record mismatch")
	ident, _ := pkg["identity"].(M)
	checkReleaseIdentity(ident, version, commit)
	binary, archive := files[binaryName], files[archiveName]
	wt.Reqf(pkg["root"] == rootPrefix && pkg["archive"] == archiveName && pkg["platform"] == platform && len(binary) > 0 && wt.SHA256Hex(binary) == pkg["binarySHA256"] && wt.SHA256Hex(archive) == pkg["archiveSHA256"], "release package/SHA-256 mismatch")
	members, actualDigests, hasArgo := readArchiveFiles(archive, archiveName, rootPrefix), M{}, false
	for name, val := range members {
		actualDigests[name], hasArgo = wt.SHA256Hex(val), hasArgo || strings.HasPrefix(name, "licenses/argo-cd/")
	}
	wt.Reqf(reflect.DeepEqual(actualDigests, pkg["files"]) && hasArgo && bytes.Equal(members[executable], binary), "release archive inventory or binary mismatch")
	wt.Each([]string{"LICENSE", "NOTICE.txt", "licenses/go/LICENSE", "licenses/go/PATENTS", "provenance/build.json"}, func(req string) { wt.Reqf(members[req] != nil, "release archive missing %s", req) })
	provBytes, prov := members["provenance/build.json"], M{}
	wt.Chk(json.Unmarshal(provBytes, &prov))
	wt.Reqf(wt.SHA256Hex(provBytes) == pkg["buildManifestSHA256"] && reflect.DeepEqual(prov["identity"], ident) && prov["platform"] == platform && prov["binarySHA256"] == wt.SHA256Hex(binary), "archived build provenance mismatch")
}
func cmdReleaseVersion(args []string) error {
	return runCaught(func() {
		fl := parseStrFlags("release-version", args, map[string]string{"tag": "", "requested-version": "", "source-commit": "", "root": ""}, "source-commit")
		root := findRepoRoot(fl["root"])
		version := repoVersion(root)
		wt.Reqf((fl["tag"] == "" || fl["tag"] == "v"+version) && (fl["requested-version"] == "" || fl["requested-version"] == version), "tag/version must match VERSION")
		checkReleaseInputs(root, version, fl["source-commit"])
		fmt.Println("version=" + version)
	})
}
func cmdReleaseStage(args []string) error {
	return runCaught(func() {
		fl := parseStrFlags("release-stage", args, map[string]string{"manifest": "", "output": "", "version": "", "source-commit": "", "root": ""}, "manifest", "output", "version", "source-commit")
		root, version, commit, manifestPath, build, pkg := findRepoRoot(fl["root"]), fl["version"], fl["source-commit"], wt.Must(filepath.Abs(fl["manifest"])), M{}, M{}
		checkReleaseInputs(root, version, commit)
		readJSON(manifestPath, 16<<20, &build)
		checkReleaseIdentity(build["identity"].(M), version, commit)
		platform := build["platform"].(string)
		_, binAsset, _, _ := platformArtifacts(version, platform)
		tmpDir := wt.Must(os.MkdirTemp("", "argocd-release-package-"))
		defer os.RemoveAll(tmpDir)
		pkgDir := filepath.Join(tmpDir, "package")
		wt.Chk(runNativePackage(root, manifestPath, pkgDir, false))
		readJSON(filepath.Join(pkgDir, "package.json"), 4<<20, &pkg)
		archiveName := pkg["archive"].(string)
		binaryBytes, archiveBytes := readReg(filepath.Join(filepath.Dir(manifestPath), build["binary"].(string)), 128<<20), readReg(filepath.Join(pkgDir, archiveName), 256<<20)
		wt.Reqf(wt.SHA256Hex(binaryBytes) == pkg["binarySHA256"] && wt.SHA256Hex(archiveBytes) == pkg["archiveSHA256"], "release inputs changed during staging")
		record := M{"schemaVersion": float64(1), "product": "argo-cd", "platform": platform, "version": version, "sourceCommit": commit, "binaryAsset": binAsset, "archiveAsset": archiveName, "package": pkg}
		files := map[string][]byte{binAsset: binaryBytes, archiveName: archiveBytes, fmt.Sprintf("release-%s.json", strings.ReplaceAll(platform, "/", "-")): canonicalJSON(record, true)}
		checkReleaseRecord(record, files, version, commit)
		publishAtomicDir(root, fl["output"], files)
		_, _ = os.Stdout.Write(canonicalJSON(M{"platform": platform, "version": version, "files": sortedKeys(files)}, false))
	})
}
func cmdReleaseCollect(args []string) error {
	return runCaught(func() {
		fl := parseStrFlags("release-collect", args, map[string]string{"inputs": "", "output": "", "version": "", "source-commit": "", "root": ""}, "inputs", "output", "version", "source-commit")
		root, version, commit := findRepoRoot(fl["root"]), fl["version"], fl["source-commit"]
		checkReleaseInputs(root, version, commit)
		records, platforms, files := wt.Must(filepath.Glob(filepath.Join(fl["inputs"], "*", "release-*.json"))), map[string]bool{}, map[string][]byte{}
		slices.Sort(records)
		for _, recPath := range records {
			record := M{}
			readJSON(recPath, 4<<20, &record)
			platform, binAsset, arcAsset := strField(record, "platform"), strField(record, "binaryAsset"), strField(record, "archiveAsset")
			wt.Reqf(!platforms[platform], "duplicate release platform: %s", platform)
			expectedNames, actualNames, current := map[string]bool{binAsset: true, arcAsset: true, filepath.Base(recPath): true}, map[string]bool{}, map[string][]byte{}
			for name := range expectedNames {
				wt.Reqf(name != "" && safeAssetNameRe.MatchString(name), "unsafe release asset filename: %q", name)
				current[name] = readReg(filepath.Join(filepath.Dir(recPath), name), 256<<20)
			}
			wt.Each(wt.Must(os.ReadDir(filepath.Dir(recPath))), func(e fs.DirEntry) { actualNames[e.Name()] = true })
			wt.Reqf(reflect.DeepEqual(actualNames, expectedNames), "unexpected or missing platform release files in %s", filepath.Dir(recPath))
			checkReleaseRecord(record, current, version, commit)
			platforms[platform] = true
			for name, val := range current {
				_, exists := files[name]
				wt.Reqf(!exists, "duplicate release asset filename: %s", name)
				files[name] = val
			}
		}
		wt.Reqf(reflect.DeepEqual(platforms, supportedPlatforms) && len(records) == len(supportedPlatforms), "release requires all five native platforms")
		sums := bytes.Buffer{}
		wt.Each(sortedKeys(files), func(name string) { fmt.Fprintf(&sums, "%s  %s\n", wt.SHA256Hex(files[name]), name) })
		files["SHA256SUMS"] = sums.Bytes()
		publishAtomicDir(root, fl["output"], files)
		_, _ = os.Stdout.Write(canonicalJSON(M{"version": version, "sourceCommit": commit, "platforms": sortedKeys(platforms), "files": sortedKeys(files)}, false))
	})
}
func cmdInstallHelm(args []string) error {
	return runCaught(func() {
		fl := parseStrFlags("install-helm", args, map[string]string{"output": "", "major": "3"}, "output")
		pin, ok := map[string][3]string{"3": {"3.19.0", "https://get.helm.sh/helm-v3.19.0-linux-amd64.tar.gz", "a7f81ce08007091b86d8bd696eb4d86b8d0f2e1b9f6c714be62f82f96a594496"}, "4": {"4.3.1", "https://get.helm.sh/helm-v4.3.1-linux-amd64.tar.gz", "0403a88ae20913d11b10a2467b50087721fea7581736da6b9d3992f5357fe54b"}}[fl["major"]]
		_, err := os.Lstat(fl["output"])
		wt.Reqf(ok && os.IsNotExist(err), "unsupported --major or output already exists")
		wt.Chk(os.MkdirAll(fl["output"], 0o755))
		archive := httpGetBounded(pin[1], 32<<20)
		wt.Reqf(wt.SHA256Hex(archive) == pin[2], "Helm archive SHA256 differs from the fixed test tool")
		gr, bin := wt.Must(gzip.NewReader(bytes.NewReader(archive))), []byte(nil)
		defer gr.Close()
		for tr := tar.NewReader(gr); ; {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			wt.Chk(err)
			if hdr.Name == "linux-amd64/helm" {
				wt.Reqf(hdr.Typeflag == tar.TypeReg && hdr.Size <= 100<<20, "expected the regular pinned Helm executable")
				bin = readBounded(tr, 100<<20, "expected the regular pinned Helm executable")
				break
			}
		}
		wt.Reqf(len(bin) > 0, "linux-amd64/helm missing from archive")
		execPath := wt.Must(filepath.Abs(filepath.Join(fl["output"], "helm")))
		writeFile(execPath, bin, 0o755)
		wt.Chk(os.Chmod(execPath, 0o755))
		gotVer := strings.TrimSpace(string(wt.Must(exec.Command(execPath, "version", "--short").Output())))
		wt.Reqf(strings.HasPrefix(gotVer, "v"+pin[0]+"+"), "pinned Helm runtime version differs: got %q want v%s+*", gotVer, pin[0])
		writeFile(filepath.Join(fl["output"], "receipt.json"), canonicalJSON(M{"url": pin[1], "archiveSHA256": pin[2], "binarySHA256": wt.SHA256Hex(bin), "version": gotVer}, true), 0o644)
	})
}
func cmdReleaseVerifyTag(args []string) error {
	return runCaught(func() {
		fl := parseStrFlags("release-verify-tag", args, map[string]string{"commit": "", "tag": ""}, "commit", "tag")
		commit, tag, apiURL, repo, token := fl["commit"], fl["tag"], os.Getenv("RELEASE_API_URL"), os.Getenv("GH_REPO"), os.Getenv("GH_TOKEN")
		wt.Reqf(sha40Re.MatchString(commit) && apiURL != "" && repo != "" && token != "", "release requires exact commit SHA, RELEASE_API_URL, GH_REPO, and GH_TOKEN")
		base, client := strings.TrimRight(apiURL, "/")+"/repos/"+repo, &http.Client{Timeout: 60 * time.Second}
		apiCall := func(method, apiPath string, payload any, absentOK bool) ([]byte, bool) {
			var body io.Reader
			wt.DoIf(payload != nil, func() { body = bytes.NewReader(wt.Must(json.Marshal(payload))) })
			req := wt.Must(http.NewRequest(method, base+apiPath, body))
			for k, v := range map[string]string{"Accept": "application/vnd.github+json", "Content-Type": "application/json", "Authorization": "Bearer " + token, "X-GitHub-Api-Version": "2022-11-28"} {
				req.Header.Set(k, v)
			}
			resp := wt.Must(client.Do(req))
			defer resp.Body.Close()
			data := wt.Must(io.ReadAll(io.LimitReader(resp.Body, 16<<20)))
			if resp.StatusCode == http.StatusNotFound && method == http.MethodGet && absentOK {
				return nil, false
			}
			wt.Reqf(resp.StatusCode >= 200 && resp.StatusCode < 300, "GitHub %s %s failed: HTTP %d", method, apiPath, resp.StatusCode)
			return data, true
		}
		for page, n := 1, 100; n == 100; page++ {
			var releases []M
			data, _ := apiCall(http.MethodGet, fmt.Sprintf("/releases?per_page=100&page=%d", page), nil, false)
			wt.Chk(json.Unmarshal(data, &releases))
			wt.Each(releases, func(r M) {
				wt.Reqf(r["tag_name"] != tag, "this release already exists, including any draft; published pins must not be overwritten")
			})
			n = len(releases)
		}
		refPath := "/git/ref/tags/" + url.PathEscape(tag)
		_, found := apiCall(http.MethodGet, refPath, nil, true)
		wt.DoIf(!found, func() {
			apiCall(http.MethodPost, "/git/refs", map[string]string{"ref": "refs/tags/" + tag, "sha": commit}, false)
		})
		var ref struct {
			Ref    string
			Object struct{ Type, SHA string }
		}
		data, _ := apiCall(http.MethodGet, refPath, nil, false)
		wt.Chk(json.Unmarshal(data, &ref))
		wt.Reqf(ref.Ref == "refs/tags/"+tag, "GitHub returned a different tag reference")
		for i := 0; i < 16 && ref.Object.Type == "tag"; i++ {
			td, _ := apiCall(http.MethodGet, "/git/tags/"+ref.Object.SHA, nil, false)
			ref.Object = struct{ Type, SHA string }{}
			wt.Chk(json.Unmarshal(td, &ref))
		}
		wt.Reqf(ref.Object.Type == "commit" && ref.Object.SHA == commit, "existing tag does not resolve to this exact verified commit")
		fmt.Printf("Verified %s at %s; existing tags were not modified\n", tag, commit)
	})
}
func cmdVerifyReports(args []string) error {
	return runCaught(func() {
		fl := parseStrFlags("verify-reports", args, map[string]string{"inputs": "", "assets": ""}, "inputs")
		seen := map[string]string{}
		wt.Chk(filepath.Walk(fl["inputs"], func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && strings.HasSuffix(info.Name(), "-report.json") {
				var rep struct {
					Platform, BinarySHA256              string
					TestCount, PassedCount, FailedCount int
					Passed                              bool
				}
				readJSON(p, 16<<20, &rep)
				_, dup := seen[rep.Platform]
				wt.Reqf(supportedPlatforms[rep.Platform] && !dup && rep.Passed && rep.TestCount > 0 && rep.PassedCount == rep.TestCount && rep.FailedCount == 0, "invalid, duplicate, or failing E2E report for %s (%s)", rep.Platform, p)
				seen[rep.Platform] = rep.BinarySHA256
			}
			return err
		}))
		for plat := range supportedPlatforms {
			wt.Reqf(seen[plat] != "" || func() bool { _, ok := seen[plat]; return ok }(), "missing E2E report for required platform %s", plat)
		}
		if fl["assets"] != "" {
			for _, recPath := range wt.Must(filepath.Glob(filepath.Join(fl["assets"], "*", "release-*.json"))) {
				var rec struct {
					Platform string
					Package  struct{ BinarySHA256 string }
				}
				readJSON(recPath, 4<<20, &rec)
				sha, ok := seen[rec.Platform]
				wt.Reqf(ok && sha == rec.Package.BinarySHA256, "E2E tested binary SHA-256 differs from staged release binary for %s", rec.Platform)
			}
		}
		_, _ = os.Stdout.Write(canonicalJSON(M{"passed": true, "platforms": len(seen)}, false))
	})
}
func parseSemverTuple(v string) [3]int {
	p := strings.Split(v, ".")
	wt.Reqf(len(p) == 3, "invalid semver %q", v)
	return [3]int{wt.Must(strconv.Atoi(p[0])), wt.Must(strconv.Atoi(p[1])), wt.Must(strconv.Atoi(p[2]))}
}
func semverCmp(a, b [3]int) int {
	return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1]), cmp.Compare(a[2], b[2]))
}
func orderedObjectKeys(raw json.RawMessage) (keys []string) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	d, ok := wt.Must(dec.Token()).(json.Delim)
	wt.Reqf(ok && d == '{', "expected JSON object")
	for dec.More() {
		k, ok := wt.Must(dec.Token()).(string)
		wt.Reqf(ok, "expected object key string")
		var skip json.RawMessage
		wt.Chk(dec.Decode(&skip))
		keys = append(keys, k)
	}
	return keys
}
func buildCompatibilitySchema(variants []M) M {
	defs := M{}
	var intern func(any) any
	intern = func(node any) any {
		m, ok := node.(M)
		if !ok {
			return node
		}
		res := maps.Clone(m)
		_, hasRef := res["$ref"]
		wt.Reqf(!hasRef, "upstream references require an explicit base-preserving conversion")
		if props, ok := res["properties"].(M); ok {
			next := make(M, len(props))
			for k, v := range props {
				next[k] = intern(v)
			}
			res["properties"] = next
		}
		wt.Each([]string{"items", "additionalProperties"}, func(kw string) {
			if sub, ok := res[kw].(M); ok {
				res[kw] = intern(sub)
			}
		})
		wt.Each([]string{"anyOf", "allOf", "oneOf"}, func(kw string) {
			if arr, ok := res[kw].([]any); ok {
				res[kw] = wt.Map(arr, intern)
			}
		})
		if _, exists := res["additionalProperties"]; !exists {
			if preserve, _ := res["x-kubernetes-preserve-unknown-fields"].(bool); preserve {
				res["additionalProperties"] = true
			} else if props, ok := res["properties"].(M); ok && len(props) > 0 {
				res["additionalProperties"] = false
			}
		}
		digest := wt.SHA256Hex(canonicalJSON(res, false))
		defs[digest] = res
		return M{"$ref": "#/$defs/" + digest}
	}
	branches, seen := []any{}, map[string]bool{}
	for _, src := range variants {
		if b := intern(src).(M); !seen[b["$ref"].(string)] {
			seen[b["$ref"].(string)], branches = true, append(branches, b)
		}
	}
	return M{"anyOf": branches, "$defs": defs}
}
func generateCompatibilityMetadata(root string) M {
	var (
		cat struct {
			Versions    []catTarget
			AutoSchemas []schemaRef
		}
		ev struct {
			Coverage struct{ ModeledInventorySHA256, HistoricalSemanticManifestSHA256 string }
			Sources  []struct {
				ID, Version, Commit, UpstreamPath, URL, LocalPath, SHA256, GitBlobSHA1 string
				Bytes                                                                  int
			}
			Rules []ruleEvDef
		}
		histRaw  struct{ Versions json.RawMessage }
		histVers map[string]struct{ UpstreamCommit string }
	)
	catBytes, evBytes, histBytes := readJSON(filepath.Join(root, "internal", "assets", "catalog.json"), 32<<20, &cat), readJSON(filepath.Join(root, "compat", "rule-evolution.json"), 32<<20, &ev), readJSON(filepath.Join(root, "compat", "local-rules-sources.json"), 32<<20, &histRaw)
	histKeys := orderedObjectKeys(histRaw.Versions)
	wt.Chk(json.Unmarshal(histRaw.Versions, &histVers))
	invPairs, versionsList, targets := make([][2]string, len(cat.Versions)), make([]string, len(cat.Versions)), map[string]catTarget{}
	for i, r := range cat.Versions {
		invPairs[i], versionsList[i], targets[r.Version] = [2]string{r.Version, r.UpstreamCommit}, r.Version, r
	}
	invSHA, histSHA := wt.SHA256Hex(canonicalJSON(invPairs, false)), wt.SHA256Hex(histBytes)
	wt.Reqf(ev.Coverage.ModeledInventorySHA256 == invSHA, "semantic model inventory pins changed; review rule evolution metadata before generating candidate sets")
	wt.Reqf(ev.Coverage.HistoricalSemanticManifestSHA256 == histSHA, "historical semantic manifest SHA256 mismatch")
	for ver, hRow := range histVers {
		tRow, ok := targets[ver]
		wt.Reqf(ok && tRow.UpstreamCommit == hRow.UpstreamCommit && tRow.LocalRules.ProvenanceSHA256 == histSHA, "historical rule source mismatch for %s", ver)
	}
	srcVer, rawLines := map[string]string{}, map[string][][]byte{}
	for _, src := range ev.Sources {
		srcVer[src.ID] = src.Version
		lp := filepath.Join(root, filepath.FromSlash(src.LocalPath))
		rel, err := filepath.Rel(root, lp)
		wt.Reqf(err == nil && !strings.HasPrefix(rel, "..") && targets[src.Version].UpstreamCommit == src.Commit && src.URL == fmt.Sprintf("https://github.com/argoproj/argo-cd/blob/%s/%s", src.Commit, src.UpstreamPath), "semantic source pin mismatch: %s", src.ID)
		data := readReg(lp, 16<<20)
		wt.Reqf(len(data) == src.Bytes && wt.SHA256Hex(data) == src.SHA256 && gitBlobSHA1(data) == src.GitBlobSHA1, "semantic source bytes changed: %s", src.ID)
		lines := bytes.SplitAfter(data, []byte("\n"))
		wt.DoIf(len(lines) > 0 && len(lines[len(lines)-1]) == 0, func() { lines = lines[:len(lines)-1] })
		rawLines[src.ID] = lines
	}
	changes, singleRule := []M{}, (*ruleEvDef)(nil)
	for i := range ev.Rules {
		rule := &ev.Rules[i]
		wt.Set(&singleRule, rule.ID == "single-source-refs", rule)
		type sample struct {
			version              string
			semver               [3]int
			funcSHAs, callerSHAs []string
			schemaSHA256         map[string]string
		}
		samples := map[string]sample{}
		for _, entry := range rule.Evidence {
			checkFns := func(list []ruleEvFn) []string {
				return wt.Map(list, func(fn ruleEvFn) string {
					lines := rawLines[cmp.Or(fn.SourceID, entry.SourceID)]
					wt.Reqf(fn.StartLine >= 1 && fn.EndLine <= len(lines) && fn.StartLine <= fn.EndLine, "invalid line range for %s", fn.Function)
					trimmed := bytes.TrimRight(bytes.Join(lines[fn.StartLine-1:fn.EndLine], nil), "\r\n")
					wt.Reqf(bytes.HasPrefix(trimmed, []byte("func ")) && wt.SHA256Hex(trimmed) == fn.SHA256, "semantic function changed: %s", fn.Function)
					return fn.SHA256
				})
			}
			ver, sm := srcVer[entry.SourceID], map[string]string{}
			wt.Each(targets[ver].Schemas, func(s schemaRef) { sm[s.Kind] = s.SHA256 })
			samples[ver] = sample{ver, parseSemverTuple(ver), checkFns(entry.Functions), checkFns(entry.Callers), sm}
		}
		ordered := slices.Collect(maps.Values(samples))
		slices.SortFunc(ordered, func(a, b sample) int { return semverCmp(a.semver, b.semver) })
		for j := 0; j+1 < len(ordered); j++ {
			b, a, callerChanged := ordered[j], ordered[j+1], any(nil)
			wt.Set(&callerChanged, len(b.callerSHAs) > 0 && len(a.callerSHAs) > 0, any(!reflect.DeepEqual(b.callerSHAs, a.callerSHAs)))
			changes = append(changes, M{"ruleId": rule.ID, "sameSchemas": reflect.DeepEqual(b.schemaSHA256, a.schemaSHA256), "functionChanged": !reflect.DeepEqual(b.funcSHAs, a.funcSHAs), "callerChanged": callerChanged, "before": M{"version": b.version, "functionSHA256": b.funcSHAs, "callerSHA256": b.callerSHAs, "schemaSHA256": b.schemaSHA256}, "after": M{"version": a.version, "functionSHA256": a.funcSHAs, "callerSHA256": a.callerSHAs, "schemaSHA256": a.schemaSHA256}})
		}
	}
	kinds := M{}
	for _, auto := range cat.AutoSchemas {
		var autoData M
		wt.Reqf(wt.SHA256Hex(readJSON(filepath.Join(root, filepath.FromSlash(auto.Path)), 32<<20, &autoData)) == auto.SHA256, "auto schema digest mismatch for %s", auto.Kind)
		autoDefs, anyOf := autoData["$defs"].(M), autoData["anyOf"].([]any)
		refs, branchVersions := make([]string, len(anyOf)), map[string][]int{}
		for i, item := range anyOf {
			refs[i], branchVersions[item.(M)["$ref"].(string)] = item.(M)["$ref"].(string), []int{}
		}
		type normEntry struct {
			ref      string
			required []string
		}
		type profKey struct {
			flag     bool
			required string
		}
		normalized, profileIdx, profiles := map[string]normEntry{}, map[profKey]int{}, []M{}
		for index, target := range cat.Versions {
			si := slices.IndexFunc(target.Schemas, func(s schemaRef) bool { return s.Kind == auto.Kind && s.APIVersion == auto.APIVersion })
			if si < 0 {
				continue
			}
			exact := target.Schemas[si]
			entry, ok := normalized[exact.SHA256]
			if !ok {
				srcSchema := M{}
				wt.Reqf(wt.SHA256Hex(readJSON(filepath.Join(root, filepath.FromSlash(exact.Path)), 32<<20, &srcSchema)) == exact.SHA256, "exact schema digest mismatch: %s", exact.Path)
				single := buildCompatibilitySchema([]M{srcSchema})
				ref := single["anyOf"].([]any)[0].(M)["$ref"].(string)
				_, exists := branchVersions[ref]
				wt.Reqf(exists, "auto branch is not the normalized exact source for %s", auto.Kind)
				for dk, dv := range single["$defs"].(M) {
					wt.Reqf(reflect.DeepEqual(autoDefs[dk], dv), "auto branch $defs mismatch for %s", auto.Kind)
				}
				reqList := []string{}
				if auto.Kind == "ApplicationSet" {
					node := srcSchema
					wt.Each([]string{"spec", "template", "spec"}, func(seg string) { node = node["properties"].(M)[seg].(M) })
					rawReq, _ := node["required"].([]any)
					reqList = wt.Map(rawReq, func(r any) string { return r.(string) })
					slices.Sort(reqList)
				}
				entry, normalized[exact.SHA256] = normEntry{ref, reqList}, normEntry{ref, reqList}
			}
			branchVersions[entry.ref] = append(branchVersions[entry.ref], index)
			flagVal := auto.Kind != "AppProject" && target.LocalRules.SingleSourceRefs
			pk := profKey{flagVal, strings.Join(entry.required, "\x00")}
			idx, exists := profileIdx[pk]
			wt.DoIf(!exists, func() {
				idx, profileIdx[pk], profiles = len(profiles), len(profiles), append(profiles, M{"representative": target.Version, "singleSourceRefs": flagVal, "templateRequired": entry.required, "versions": []int{}})
			})
			profiles[idx]["versions"] = append(profiles[idx]["versions"].([]int), index)
		}
		branchesOut := wt.Map(refs, func(ref string) M {
			wt.Reqf(len(branchVersions[ref]) > 0, "unmapped auto schema branch: %s", ref)
			return M{"ref": ref, "versions": branchVersions[ref]}
		})
		kinds[auto.Kind] = M{"apiVersion": auto.APIVersion, "schemaSHA256": auto.SHA256, "branches": branchesOut, "profiles": profiles}
	}
	wt.Reqf(singleRule != nil, "single-source-refs rule missing from compat/rule-evolution.json")
	for _, target := range cat.Versions {
		ver := parseSemverTuple(target.Version)
		modeled := slices.ContainsFunc(singleRule.ModeledActiveIntervals, func(iv struct{ From, Through string }) bool {
			return semverCmp(ver, parseSemverTuple(iv.From)) >= 0 && semverCmp(parseSemverTuple(iv.Through), ver) >= 0
		})
		wt.Reqf(target.LocalRules.SingleSourceRefs == modeled, "rule interval/catalog flag differs: %s", target.Version)
	}
	return M{"schemaVersion": 1, "catalogSHA256": wt.SHA256Hex(catBytes), "ruleEvidenceSHA256": wt.SHA256Hex(evBytes), "historicalEvidenceSHA256": histSHA, "versions": versionsList, "kinds": kinds, "evidenceCoverage": M{"historicalReleaseCount": len(histVers), "historicalVersions": histKeys, "boundarySampleVersions": singleRule.BoundarySampleVersions, "allCatalogSemanticsAudited": false, "modeledInventorySHA256": ev.Coverage.ModeledInventorySHA256, "statement": "Profiles describe currently modeled local rule inputs. Historical source records and boundary samples do not prove controller semantics for every catalog release."}, "sourceReview": M{"modeledInventorySHA256": invSHA, "sourceFilesVerified": len(srcVer), "historicalManifestVersionsBound": len(histVers), "scope": "declared boundary samples and historical manifest identity; not an exhaustive controller audit", "independentSourceAndSchemaChanges": changes}}
}
func cmdCompatMetadata(args []string) error {
	return runCaught(func() {
		fs := flag.NewFlagSet("compat-metadata", flag.ContinueOnError)
		checkFlag, rootFlag := fs.Bool("check", false, ""), fs.String("root", "", "")
		wt.Chk(fs.Parse(args))
		root := findRepoRoot(*rootFlag)
		meta := generateCompatibilityMetadata(root)
		result, outPath := canonicalJSON(meta, false), filepath.Join(root, "internal", "assets", "compatibility.json")
		if *checkFlag {
			existing, err := os.ReadFile(outPath)
			wt.Reqf(err == nil && bytes.Equal(existing, result), "compatibility metadata is stale; run go run -mod=readonly ./tools/devtool compat-metadata")
		} else {
			wt.Chk(os.WriteFile(outPath, result, 0o644))
		}
		branches := map[string]int{}
		for kind, rawVal := range meta["kinds"].(M) {
			branches[kind] = len(rawVal.(M)["branches"].([]M))
		}
		_, _ = os.Stdout.Write(canonicalJSON(M{"passed": true, "catalogSHA256": meta["catalogSHA256"], "ruleEvidenceSHA256": meta["ruleEvidenceSHA256"], "sourceReview": meta["sourceReview"], "schemaBranches": branches}, false))
	})
}
func cmdNormalizeSchemas(args []string) error {
	return runCaught(func() {
		fl := parseStrFlags("normalize-schemas", args, map[string]string{"accept-report": "", "root": ""})
		root := findRepoRoot(fl["root"])
		lockPath, outDir, catalog := filepath.Join(root, "compat", "catalog.lock.json"), filepath.Join(root, "internal", "assets", "schemas"), M{}
		lockBytes := readJSON(lockPath, 128<<20, &catalog)
		catVersions, accepted := catalog["versions"].([]any), false
		if fl["accept-report"] != "" {
			var rep struct {
				Passed, Bootstrap bool
				CatalogSHA256     string
				TestedVersions    []string
			}
			readJSON(fl["accept-report"], 32<<20, &rep)
			tested, want := map[string]bool{}, map[string]bool{}
			wt.AddSet(tested, rep.TestedVersions...)
			wt.Each(catVersions, func(rawT any) { want[rawT.(M)["version"].(string)] = true })
			wt.Reqf(rep.Passed && rep.Bootstrap && rep.CatalogSHA256 == wt.SHA256Hex(lockBytes) && reflect.DeepEqual(tested, want), "acceptance requires a passing, complete bootstrap report for this exact catalog")
			accepted = true
		}
		wt.Chk(os.MkdirAll(outDir, 0o755))
		writeSchema := func(val M, api, kind, form string) M {
			data := canonicalJSON(val, false)
			digest := wt.SHA256Hex(data)
			wt.Chk(os.WriteFile(filepath.Join(outDir, digest+".json"), data, 0o644))
			return M{"apiVersion": api, "kind": kind, "sha256": digest, "path": "internal/assets/schemas/" + digest + ".json", "format": form, "validated": false}
		}
		prevValid := func(raw any) map[string]bool {
			m := map[string]bool{}
			xs, _ := raw.([]any)
			wt.Each(xs, func(r any) { s := r.(M); m[s["sha256"].(string)], _ = s["validated"].(bool) })
			return m
		}
		type crdTuple struct {
			api, kind string
			schema    M
		}
		canonicalSources := map[string][]crdTuple{}
		for _, rawT := range catVersions {
			target, prev, nextSchemas := rawT.(M), prevValid(rawT.(M)["schemas"]), []any{}
			for _, rawSrc := range target["sources"].([]any) {
				src := rawSrc.(M)
				if !strings.HasSuffix(src["path"].(string), ".yaml") {
					continue
				}
				sHash := src["sha256"].(string)
				tuples, ok := canonicalSources[sHash]
				if !ok {
					lp := src["localPath"].(string)
					localAbs, raw := filepath.Join(root, filepath.FromSlash(lp)), []byte(nil)
					if _, err := os.Lstat(localAbs); os.IsNotExist(err) {
						urlStr, _ := src["url"].(string)
						wt.Reqf(urlStr != "", "missing local schema file %s and source url", lp)
						raw = httpGetBounded(urlStr, 64<<20)
					} else {
						raw = readReg(localAbs, 64<<20)
					}
					wt.Reqf(wt.SHA256Hex(raw) == sHash, "source digest mismatch: %s", lp)
					for dec := yaml.NewDecoder(bytes.NewReader(raw)); ; {
						doc := M{}
						if err := dec.Decode(&doc); err == io.EOF {
							break
						} else {
							wt.Chk(err)
						}
						if doc == nil || doc["kind"] != "CustomResourceDefinition" {
							continue
						}
						spec := doc["spec"].(M)
						group, kind := spec["group"].(string), spec["names"].(M)["kind"].(string)
						wt.Reqf(group == "argoproj.io", "unexpected CRD group %q", group)
						for _, rawVer := range spec["versions"].([]any) {
							if v := rawVer.(M); v["served"] == true {
								tuples = append(tuples, crdTuple{group + "/" + v["name"].(string), kind, v["schema"].(M)["openAPIV3Schema"].(M)})
							}
						}
					}
					wt.Reqf(len(tuples) > 0, "no Argo CD CRDs in %s", lp)
					canonicalSources[sHash] = tuples
				}
				for _, t := range tuples {
					entry := writeSchema(t.schema, t.api, t.kind, "canonical-openapi-v3-source")
					wt.SetIf(src["origin"] != nil, entry, "sourceURL", src["url"])
					entry["validated"] = prev[entry["sha256"].(string)]
					nextSchemas = append(nextSchemas, entry)
				}
			}
			target["schemas"] = nextSchemas
		}
		type groupKey struct{ api, kind string }
		groups, groupOrder := map[groupKey][]M{}, map[groupKey]map[string]bool{}
		for i := len(catVersions) - 1; i >= 0; i-- {
			for _, rawS := range catVersions[i].(M)["schemas"].([]any) {
				s := rawS.(M)
				gk, h := groupKey{s["apiVersion"].(string), s["kind"].(string)}, s["sha256"].(string)
				wt.SetIf(groupOrder[gk] == nil, groupOrder, gk, map[string]bool{})
				if !groupOrder[gk][h] {
					var decoded M
					readJSON(filepath.Join(root, filepath.FromSlash(s["path"].(string))), 32<<20, &decoded)
					groupOrder[gk][h], groups[gk] = true, append(groups[gk], decoded)
				}
			}
		}
		gKeys := slices.Collect(maps.Keys(groups))
		slices.SortFunc(gKeys, func(a, b groupKey) int { return cmp.Or(cmp.Compare(a.api, b.api), cmp.Compare(a.kind, b.kind)) })
		prevAuto := prevValid(catalog["autoSchemas"])
		autoSchemas := wt.Map(gKeys, func(gk groupKey) any {
			e := writeSchema(buildCompatibilitySchema(groups[gk]), gk.api, gk.kind, "whole-release-anyof-shared-definitions")
			e["validated"] = prevAuto[e["sha256"].(string)]
			return e
		})
		catalog["autoSchemas"], catalog["defaultVersion"] = autoSchemas, "auto"
		ready, active := len(catVersions) > 0, map[string]bool{}
		markSchemas := func(list []any) {
			for _, r := range list {
				s := r.(M)
				wt.SetIf(accepted, s, "validated", any(true))
				ready, active[s["path"].(string)] = ready && s["validated"] == true, true
			}
		}
		for _, rawT := range catVersions {
			t := rawT.(M)
			wt.SetIf(accepted, t, "semanticsVerified", any(true))
			ready = ready && t["semanticsVerified"] == true
			markSchemas(t["schemas"].([]any))
		}
		markSchemas(autoSchemas)
		catalog["ready"] = ready
		wt.Chk(os.WriteFile(lockPath, canonicalJSON(catalog, true), 0o644))
		runtimeVersions := wt.Map(catVersions, func(rawT any) any {
			t, rv := rawT.(M), M{}
			wt.Each([]string{"version", "upstreamCommit", "schemas", "semanticsVerified", "localRules"}, func(k string) { val, ok := t[k]; wt.SetIf(ok, rv, k, val) })
			return rv
		})
		wt.Chk(os.WriteFile(filepath.Join(root, "internal", "assets", "catalog.json"), canonicalJSON(M{"product": catalog["product"], "defaultVersion": catalog["defaultVersion"], "latestVersion": catalog["latestVersion"], "supportedMajors": catalog["supportedMajors"], "autoSchemas": catalog["autoSchemas"], "ready": catalog["ready"], "versions": runtimeVersions}, false), 0o644))
		wt.Each(wt.Must(os.ReadDir(outDir)), func(e fs.DirEntry) {
			wt.Call1(strings.HasSuffix(e.Name(), ".json") && !active["internal/assets/schemas/"+e.Name()], func(p string) { _ = os.Remove(p) }, filepath.Join(outDir, e.Name()))
		})
		wt.Chk(cmdCompatMetadata([]string{"--root", root}))
	})
}
