package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
)

var safeAssetNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func versionMatches(root, version string) error {
	if !releaseSemverRe.MatchString(version) {
		return fmt.Errorf("release version must be a stable semantic version or alpha/beta/rc prerelease")
	}
	raw, err := readBoundedRegular(filepath.Join(root, "VERSION"), 1024)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(raw)) != version {
		return fmt.Errorf("release version must match the LSP VERSION file")
	}
	return nil
}

func verifyCleanSource(root, commit string) error {
	if !sha40Re.MatchString(commit) {
		return fmt.Errorf("expected an exact source commit")
	}
	headCmd := exec.Command("git", "rev-parse", "HEAD")
	headCmd.Dir = root
	headOut, err := headCmd.Output()
	if err != nil {
		return fmt.Errorf("release assets require the exact clean committed source: %w", err)
	}
	statusCmd := exec.Command("git", "status", "--porcelain", "--untracked-files=all")
	statusCmd.Dir = root
	statusOut, err := statusCmd.Output()
	if err != nil {
		return fmt.Errorf("release assets require the exact clean committed source: %w", err)
	}
	if strings.TrimSpace(string(headOut)) != commit || len(statusOut) > 0 {
		return fmt.Errorf("release assets require the exact clean committed source")
	}
	return nil
}

func verifyReleaseIdentity(identity map[string]any, version, commit string) error {
	required := map[string]any{
		"product":                "argo-cd",
		"serverVersion":          version,
		"adapterContractVersion": float64(1),
		"analysisReady":          true,
		"sourceCommit":           commit,
		"dirty":                  false,
		"buildMode":              "release",
	}
	for k, want := range required {
		if !reflect.DeepEqual(identity[k], want) {
			return fmt.Errorf("native identity must match the clean pinned release and source commit (%s)", k)
		}
	}
	wantCfg := []any{float64(1), float64(2)}
	wantRep := []any{float64(1)}
	if !reflect.DeepEqual(identity["configSchemaVersions"], wantCfg) || !reflect.DeepEqual(identity["reportSchemaVersions"], wantRep) {
		return fmt.Errorf("unsupported native release capabilities")
	}
	return nil
}

func releaseAssetName(version, platform string) (string, error) {
	if !supportedPlatforms[platform] {
		return "", fmt.Errorf("unsupported release platform: %s", platform)
	}
	name := fmt.Sprintf("argocd-ls-%s-%s", version, strings.ReplaceAll(platform, "/", "-"))
	if strings.HasPrefix(platform, "windows/") {
		name += ".exe"
	}
	return name, nil
}

func publishAtomicDir(root, outArg string, files map[string][]byte) error {
	absOut, err := validateOutputPath(root, outArg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(absOut), 0o755); err != nil {
		return err
	}
	tmpParent, err := os.MkdirTemp(filepath.Dir(absOut), ".release-stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpParent)
	stageDir := filepath.Join(tmpParent, "assets")
	if err := os.Mkdir(stageDir, 0o755); err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		mode := os.FileMode(0o644)
		if strings.HasPrefix(name, "argocd-ls-") && !strings.HasSuffix(name, ".zip") && !strings.HasSuffix(name, ".tar.gz") {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(stageDir, name), files[name], mode); err != nil {
			return err
		}
		_ = os.Chmod(filepath.Join(stageDir, name), mode)
	}
	return os.Rename(stageDir, absOut)
}

func readArchiveFiles(data []byte, archiveName, rootPrefix string) (map[string][]byte, error) {
	files := map[string][]byte{}
	var total int64
	add := func(name string, value []byte) error {
		if !strings.HasPrefix(name, rootPrefix+"/") || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
			return fmt.Errorf("unsafe or duplicate release archive member: %s", name)
		}
		for _, part := range strings.Split(name, "/") {
			if part == ".." || part == "" {
				return fmt.Errorf("unsafe or duplicate release archive member: %s", name)
			}
		}
		if _, dup := files[name]; dup {
			return fmt.Errorf("unsafe or duplicate release archive member: %s", name)
		}
		total += int64(len(value))
		if total > 256*1024*1024 {
			return fmt.Errorf("release archive content exceeds its size limit")
		}
		files[name] = value
		return nil
	}

	if strings.HasSuffix(archiveName, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, err
		}
		for _, entry := range zr.File {
			mode := entry.Mode()
			if entry.FileInfo().IsDir() || !mode.IsRegular() || entry.UncompressedSize64 > 128*1024*1024 {
				return nil, fmt.Errorf("release archive must contain bounded regular files")
			}
			rc, err := entry.Open()
			if err != nil {
				return nil, err
			}
			b, err := io.ReadAll(io.LimitReader(rc, 128*1024*1024+1))
			_ = rc.Close()
			if err != nil || int64(len(b)) > 128*1024*1024 {
				return nil, fmt.Errorf("release archive must contain bounded regular files")
			}
			if err := add(entry.Name, b); err != nil {
				return nil, err
			}
		}
	} else {
		gr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		defer gr.Close()
		tr := tar.NewReader(gr)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			if hdr.Typeflag != tar.TypeReg || hdr.Size < 0 || hdr.Size > 128*1024*1024 {
				return nil, fmt.Errorf("release archive must contain bounded regular files")
			}
			b, err := io.ReadAll(io.LimitReader(tr, 128*1024*1024+1))
			if err != nil || int64(len(b)) > 128*1024*1024 {
				return nil, fmt.Errorf("release archive must contain bounded regular files")
			}
			if err := add(hdr.Name, b); err != nil {
				return nil, err
			}
		}
	}

	stripped := map[string][]byte{}
	prefix := rootPrefix + "/"
	for name, val := range files {
		stripped[strings.TrimPrefix(name, prefix)] = val
	}
	return stripped, nil
}

func validateReleaseRecord(record map[string]any, files map[string][]byte, version, commit string) error {
	platform, _ := record["platform"].(string)
	binaryName, err := releaseAssetName(version, platform)
	if err != nil {
		return err
	}
	rootPrefix := fmt.Sprintf("argocd-ls-%s-%s", version, strings.ReplaceAll(platform, "/", "-"))
	archiveName := rootPrefix + ".tar.gz"
	if strings.HasPrefix(platform, "windows/") {
		archiveName = rootPrefix + ".zip"
	}
	schemaVer, _ := record["schemaVersion"].(float64)
	if schemaVer != 1 || record["product"] != "argo-cd" || record["version"] != version || record["sourceCommit"] != commit {
		return fmt.Errorf("release record version, product or source commit mismatch")
	}
	if record["binaryAsset"] != binaryName || record["archiveAsset"] != archiveName {
		return fmt.Errorf("release asset name or platform mismatch")
	}
	pkg, ok := record["package"].(map[string]any)
	if !ok {
		return fmt.Errorf("missing package record")
	}
	ident, _ := pkg["identity"].(map[string]any)
	if err := verifyReleaseIdentity(ident, version, commit); err != nil {
		return err
	}
	if pkg["root"] != rootPrefix || pkg["archive"] != archiveName || pkg["platform"] != platform {
		return fmt.Errorf("native package platform or layout mismatch")
	}
	binary := files[binaryName]
	archive := files[archiveName]
	if len(binary) == 0 || sha256Hex(binary) != pkg["binarySHA256"] || sha256Hex(archive) != pkg["archiveSHA256"] {
		return fmt.Errorf("release binary or archive SHA-256 mismatch")
	}
	members, err := readArchiveFiles(archive, archiveName, rootPrefix)
	if err != nil {
		return err
	}
	actualDigests := map[string]any{}
	for name, val := range members {
		actualDigests[name] = sha256Hex(val)
	}
	if !reflect.DeepEqual(actualDigests, pkg["files"]) {
		return fmt.Errorf("release archive file inventory or checksum mismatch")
	}
	for _, req := range []string{"LICENSE", "NOTICE.txt", "licenses/go/LICENSE", "licenses/go/PATENTS", "provenance/build.json"} {
		if _, ok := members[req]; !ok {
			return fmt.Errorf("release archive is missing required legal or provenance files")
		}
	}
	hasArgo := false
	for name := range members {
		if strings.HasPrefix(name, "licenses/argo-cd/") {
			hasArgo = true
			break
		}
	}
	if !hasArgo {
		return fmt.Errorf("release archive is missing required legal or provenance files")
	}
	executable := "argocd-ls"
	if strings.HasPrefix(platform, "windows/") {
		executable = "argocd-ls.exe"
	}
	if !bytes.Equal(members[executable], binary) {
		return fmt.Errorf("raw release binary differs from the legal archive")
	}
	provBytes := members["provenance/build.json"]
	if sha256Hex(provBytes) != pkg["buildManifestSHA256"] {
		return fmt.Errorf("release build manifest checksum mismatch")
	}
	var prov map[string]any
	if err := json.Unmarshal(provBytes, &prov); err != nil {
		return err
	}
	if !reflect.DeepEqual(prov["identity"], ident) || prov["platform"] != platform || prov["binarySHA256"] != sha256Hex(binary) {
		return fmt.Errorf("archived build provenance differs from release assets")
	}
	return nil
}

func cmdReleaseVersion(args []string) error {
	fs := flag.NewFlagSet("release-version", flag.ContinueOnError)
	tagFlag := fs.String("tag", "", "optional v-prefixed release tag")
	reqVerFlag := fs.String("requested-version", "", "optional requested release version")
	commitFlag := fs.String("source-commit", "", "exact git commit SHA")
	rootFlag := fs.String("root", "", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *commitFlag == "" {
		return fmt.Errorf("--source-commit is required")
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	rawVer, err := readBoundedRegular(filepath.Join(root, "VERSION"), 1024)
	if err != nil {
		return err
	}
	version := strings.TrimSpace(string(rawVer))
	if *tagFlag != "" {
		if !strings.HasPrefix(*tagFlag, "v") {
			return fmt.Errorf("release tag must start with v")
		}
		if err := versionMatches(root, strings.TrimPrefix(*tagFlag, "v")); err != nil {
			return err
		}
	}
	if err := versionMatches(root, version); err != nil {
		return err
	}
	if *reqVerFlag != "" && *reqVerFlag != version {
		return fmt.Errorf("requested release version must match VERSION")
	}
	if err := verifyCleanSource(root, *commitFlag); err != nil {
		return err
	}
	fmt.Println("version=" + version)
	return nil
}

func cmdReleaseStage(args []string) error {
	fs := flag.NewFlagSet("release-stage", flag.ContinueOnError)
	manifestFlag := fs.String("manifest", "", "build manifest.json")
	outputFlag := fs.String("output", "", "output directory")
	versionFlag := fs.String("version", "", "release version")
	commitFlag := fs.String("source-commit", "", "exact git commit SHA")
	rootFlag := fs.String("root", "", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *manifestFlag == "" || *outputFlag == "" || *versionFlag == "" || *commitFlag == "" {
		return fmt.Errorf("--manifest, --output, --version, and --source-commit are required")
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	if err := versionMatches(root, *versionFlag); err != nil {
		return err
	}
	if err := verifyCleanSource(root, *commitFlag); err != nil {
		return err
	}
	manifestPath, err := filepath.Abs(*manifestFlag)
	if err != nil {
		return err
	}
	rawBuild, err := readBoundedRegular(manifestPath, 4*1024*1024)
	if err != nil {
		return err
	}
	var build map[string]any
	if err := json.Unmarshal(rawBuild, &build); err != nil {
		return err
	}
	ident, _ := build["identity"].(map[string]any)
	if err := verifyReleaseIdentity(ident, *versionFlag, *commitFlag); err != nil {
		return err
	}
	platform, _ := build["platform"].(string)
	binAsset, err := releaseAssetName(*versionFlag, platform)
	if err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp("", "argocd-release-package-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	pkgDir := filepath.Join(tmpDir, "package")
	if err := runNativePackage(root, manifestPath, pkgDir, false); err != nil {
		return fmt.Errorf("existing native package verification failed: %w", err)
	}
	rawPkg, err := readBoundedRegular(filepath.Join(pkgDir, "package.json"), 4*1024*1024)
	if err != nil {
		return err
	}
	var pkg map[string]any
	if err := json.Unmarshal(rawPkg, &pkg); err != nil {
		return err
	}
	binFileName, _ := build["binary"].(string)
	archiveName, _ := pkg["archive"].(string)
	binaryBytes, err := readBoundedRegular(filepath.Join(filepath.Dir(manifestPath), binFileName), 128*1024*1024)
	if err != nil {
		return err
	}
	archiveBytes, err := readBoundedRegular(filepath.Join(pkgDir, archiveName), 256*1024*1024)
	if err != nil {
		return err
	}
	if sha256Hex(binaryBytes) != pkg["binarySHA256"] || sha256Hex(archiveBytes) != pkg["archiveSHA256"] {
		return fmt.Errorf("release inputs changed during staging")
	}
	record := map[string]any{
		"schemaVersion": float64(1),
		"product":       "argo-cd",
		"platform":      platform,
		"version":       *versionFlag,
		"sourceCommit":  *commitFlag,
		"binaryAsset":   binAsset,
		"archiveAsset":  archiveName,
		"package":       pkg,
	}
	recordBytes, err := canonicalPrettyJSON(record)
	if err != nil {
		return err
	}
	recordName := fmt.Sprintf("release-%s.json", strings.ReplaceAll(platform, "/", "-"))
	files := map[string][]byte{
		binAsset:    binaryBytes,
		archiveName: archiveBytes,
		recordName:  recordBytes,
	}
	if err := validateReleaseRecord(record, files, *versionFlag, *commitFlag); err != nil {
		return err
	}
	if err := publishAtomicDir(root, *outputFlag, files); err != nil {
		return err
	}
	fileNames := make([]string, 0, len(files))
	for k := range files {
		fileNames = append(fileNames, k)
	}
	sort.Strings(fileNames)
	out, _ := canonicalCompactJSON(map[string]any{"platform": platform, "version": *versionFlag, "files": fileNames})
	_, _ = os.Stdout.Write(out)
	return nil
}

func cmdReleaseCollect(args []string) error {
	fs := flag.NewFlagSet("release-collect", flag.ContinueOnError)
	inputsFlag := fs.String("inputs", "", "directory containing per-platform subdirectories")
	outputFlag := fs.String("output", "", "output directory")
	versionFlag := fs.String("version", "", "release version")
	commitFlag := fs.String("source-commit", "", "exact git commit SHA")
	rootFlag := fs.String("root", "", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *inputsFlag == "" || *outputFlag == "" || *versionFlag == "" || *commitFlag == "" {
		return fmt.Errorf("--inputs, --output, --version, and --source-commit are required")
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	if err := versionMatches(root, *versionFlag); err != nil {
		return err
	}
	if err := verifyCleanSource(root, *commitFlag); err != nil {
		return err
	}
	records, err := filepath.Glob(filepath.Join(*inputsFlag, "*", "release-*.json"))
	if err != nil {
		return err
	}
	sort.Strings(records)
	platforms := map[string]bool{}
	files := map[string][]byte{}
	for _, recPath := range records {
		rawRec, err := readBoundedRegular(recPath, 4*1024*1024)
		if err != nil {
			return err
		}
		var record map[string]any
		if err := json.Unmarshal(rawRec, &record); err != nil {
			return err
		}
		platform, _ := record["platform"].(string)
		if platforms[platform] {
			return fmt.Errorf("duplicate release platform: %s", platform)
		}
		binAsset, _ := record["binaryAsset"].(string)
		arcAsset, _ := record["archiveAsset"].(string)
		recBase := filepath.Base(recPath)
		expectedNames := map[string]bool{binAsset: true, arcAsset: true, recBase: true}
		for name := range expectedNames {
			if name == "" || !safeAssetNameRe.MatchString(name) {
				return fmt.Errorf("unsafe release asset filename: %q", name)
			}
		}
		entries, err := os.ReadDir(filepath.Dir(recPath))
		if err != nil {
			return err
		}
		actualNames := map[string]bool{}
		for _, e := range entries {
			actualNames[e.Name()] = true
		}
		if !reflect.DeepEqual(actualNames, expectedNames) {
			return fmt.Errorf("unexpected or missing platform release files in %s", filepath.Dir(recPath))
		}
		current := map[string][]byte{}
		for name := range expectedNames {
			b, err := readBoundedRegular(filepath.Join(filepath.Dir(recPath), name), 256*1024*1024)
			if err != nil {
				return err
			}
			current[name] = b
		}
		if err := validateReleaseRecord(record, current, *versionFlag, *commitFlag); err != nil {
			return err
		}
		for name := range current {
			if _, exists := files[name]; exists {
				return fmt.Errorf("duplicate release asset filename: %s", name)
			}
		}
		platforms[platform] = true
		for name, val := range current {
			files[name] = val
		}
	}
	if !reflect.DeepEqual(platforms, supportedPlatforms) || len(records) != len(supportedPlatforms) {
		return fmt.Errorf("release requires all five native platforms")
	}
	sortedNames := make([]string, 0, len(files))
	for k := range files {
		sortedNames = append(sortedNames, k)
	}
	sort.Strings(sortedNames)
	var sums bytes.Buffer
	for _, name := range sortedNames {
		fmt.Fprintf(&sums, "%s  %s\n", sha256Hex(files[name]), name)
	}
	files["SHA256SUMS"] = sums.Bytes()
	if err := publishAtomicDir(root, *outputFlag, files); err != nil {
		return err
	}
	platList := make([]string, 0, len(platforms))
	for p := range platforms {
		platList = append(platList, p)
	}
	sort.Strings(platList)
	allFiles := append(sortedNames, "SHA256SUMS")
	sort.Strings(allFiles)
	out, _ := canonicalCompactJSON(map[string]any{
		"version":      *versionFlag,
		"sourceCommit": *commitFlag,
		"platforms":    platList,
		"files":        allFiles,
	})
	_, _ = os.Stdout.Write(out)
	return nil
}

func cmdReleaseVerifyTag(args []string) error {
	fs := flag.NewFlagSet("release-verify-tag", flag.ContinueOnError)
	commitFlag := fs.String("commit", "", "exact 40-char git commit SHA")
	tagFlag := fs.String("tag", "", "release tag name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	commit := *commitFlag
	tag := *tagFlag
	if !sha40Re.MatchString(commit) || tag == "" {
		return fmt.Errorf("release requires an exact commit SHA and tag")
	}
	apiURL := os.Getenv("RELEASE_API_URL")
	repo := os.Getenv("GH_REPO")
	token := os.Getenv("GH_TOKEN")
	if apiURL == "" || repo == "" || token == "" {
		return fmt.Errorf("RELEASE_API_URL, GH_REPO, and GH_TOKEN are required")
	}
	base := strings.TrimRight(apiURL, "/") + "/repos/" + repo
	client := &http.Client{Timeout: 60 * time.Second}

	apiCall := func(method, apiPath string, payload any, absentOK bool) ([]byte, bool, error) {
		var body io.Reader
		if payload != nil {
			b, err := json.Marshal(payload)
			if err != nil {
				return nil, false, err
			}
			body = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, base+apiPath, body)
		if err != nil {
			return nil, false, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		resp, err := client.Do(req)
		if err != nil {
			return nil, false, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
		if err != nil {
			return nil, false, err
		}
		if resp.StatusCode == http.StatusNotFound && method == http.MethodGet && absentOK {
			return nil, false, nil
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, false, fmt.Errorf("GitHub %s %s failed: HTTP %d", method, apiPath, resp.StatusCode)
		}
		return data, true, nil
	}

	for page := 1; ; page++ {
		data, _, err := apiCall(http.MethodGet, fmt.Sprintf("/releases?per_page=100&page=%d", page), nil, false)
		if err != nil {
			return err
		}
		var releases []struct {
			TagName string `json:"tag_name"`
		}
		if err := json.Unmarshal(data, &releases); err != nil {
			return err
		}
		for _, r := range releases {
			if r.TagName == tag {
				return fmt.Errorf("this release already exists, including any draft; published pins must not be overwritten")
			}
		}
		if len(releases) < 100 {
			break
		}
	}

	refPath := "/git/ref/tags/" + url.PathEscape(tag)
	_, found, err := apiCall(http.MethodGet, refPath, nil, true)
	if err != nil {
		return err
	}
	if !found {
		if _, _, err := apiCall(http.MethodPost, "/git/refs", map[string]string{
			"ref": "refs/tags/" + tag,
			"sha": commit,
		}, false); err != nil {
			return err
		}
	}
	data, _, err := apiCall(http.MethodGet, refPath, nil, false)
	if err != nil {
		return err
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"object"`
	}
	if err := json.Unmarshal(data, &ref); err != nil {
		return err
	}
	if ref.Ref != "refs/tags/"+tag {
		return fmt.Errorf("GitHub returned a different tag reference")
	}
	objType, objSHA := ref.Object.Type, ref.Object.SHA
	for i := 0; i < 16 && objType == "tag"; i++ {
		tagData, _, err := apiCall(http.MethodGet, "/git/tags/"+objSHA, nil, false)
		if err != nil {
			return err
		}
		var tagObj struct {
			Object struct {
				Type string `json:"type"`
				SHA  string `json:"sha"`
			} `json:"object"`
		}
		if err := json.Unmarshal(tagData, &tagObj); err != nil {
			return err
		}
		objType, objSHA = tagObj.Object.Type, tagObj.Object.SHA
	}
	if objType != "commit" || objSHA != commit {
		return fmt.Errorf("existing tag does not resolve to this exact verified commit")
	}
	fmt.Printf("Verified %s at %s; existing tags were not modified\n", tag, commit)
	return nil
}

func cmdVerifyReports(args []string) error {
	fs := flag.NewFlagSet("verify-reports", flag.ContinueOnError)
	inputsFlag := fs.String("inputs", "", "directory containing downloaded E2E reports")
	assetsFlag := fs.String("assets", "", "optional directory containing per-platform release assets")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *inputsFlag == "" {
		return fmt.Errorf("--inputs is required")
	}
	type e2eReport struct {
		Platform     string `json:"platform"`
		BinarySHA256 string `json:"binarySHA256"`
		TestCount    int    `json:"testCount"`
		PassedCount  int    `json:"passedCount"`
		FailedCount  int    `json:"failedCount"`
		Passed       bool   `json:"passed"`
	}
	seen := map[string]e2eReport{}
	err := filepath.Walk(*inputsFlag, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() || !strings.HasSuffix(info.Name(), "-report.json") {
			return nil
		}
		data, err := readBoundedRegular(p, 16*1024*1024)
		if err != nil {
			return err
		}
		var rep e2eReport
		if err := json.Unmarshal(data, &rep); err != nil {
			return fmt.Errorf("invalid report %s: %w", p, err)
		}
		if !supportedPlatforms[rep.Platform] {
			return fmt.Errorf("unsupported platform in report %s: %q", p, rep.Platform)
		}
		if _, dup := seen[rep.Platform]; dup {
			return fmt.Errorf("duplicate E2E report for platform %s", rep.Platform)
		}
		if !rep.Passed || rep.TestCount <= 0 || rep.PassedCount != rep.TestCount || rep.FailedCount != 0 {
			return fmt.Errorf("E2E report for %s did not pass cleanly (passed=%v total=%d passedCount=%d failedCount=%d)",
				rep.Platform, rep.Passed, rep.TestCount, rep.PassedCount, rep.FailedCount)
		}
		seen[rep.Platform] = rep
		return nil
	})
	if err != nil {
		return err
	}
	for plat := range supportedPlatforms {
		if _, ok := seen[plat]; !ok {
			return fmt.Errorf("missing E2E report for required platform %s", plat)
		}
	}
	if *assetsFlag != "" {
		records, err := filepath.Glob(filepath.Join(*assetsFlag, "*", "release-*.json"))
		if err != nil {
			return err
		}
		for _, recPath := range records {
			raw, err := readBoundedRegular(recPath, 4*1024*1024)
			if err != nil {
				return err
			}
			var rec struct {
				Platform string `json:"platform"`
				Package  struct {
					BinarySHA256 string `json:"binarySHA256"`
				} `json:"package"`
			}
			if err := json.Unmarshal(raw, &rec); err != nil {
				return err
			}
			rep, ok := seen[rec.Platform]
			if !ok {
				return fmt.Errorf("missing E2E report for staged platform %s", rec.Platform)
			}
			if rep.BinarySHA256 != rec.Package.BinarySHA256 {
				return fmt.Errorf("E2E tested binary SHA-256 differs from staged release binary for %s", rec.Platform)
			}
		}
	}
	summary := map[string]any{"passed": true, "platforms": len(seen)}
	out, _ := canonicalCompactJSON(summary)
	_, _ = os.Stdout.Write(out)
	return nil
}
