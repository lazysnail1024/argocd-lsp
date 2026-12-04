// Command devtool provides pure-Go build, legal packaging, release staging,
// Helm installation, compatibility metadata, and E2E report verification tools.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const modulePath = "github.com/lazysnail1024/argocd-lsp"

var supportedPlatforms = map[string]bool{
	"linux/amd64":   true,
	"linux/arm64":   true,
	"darwin/amd64":  true,
	"darwin/arm64":  true,
	"windows/amd64": true,
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]
	var err error
	switch sub {
	case "native-build":
		err = cmdNativeBuild(args)
	case "native-package":
		err = cmdNativePackage(args)
	case "release-version":
		err = cmdReleaseVersion(args)
	case "release-stage":
		err = cmdReleaseStage(args)
	case "release-collect":
		err = cmdReleaseCollect(args)
	case "release-verify-tag":
		err = cmdReleaseVerifyTag(args)
	case "verify-reports":
		err = cmdVerifyReports(args)
	case "install-helm":
		err = cmdInstallHelm(args)
	case "compat-metadata":
		err = cmdCompatMetadata(args)
	case "normalize-schemas":
		err = cmdNormalizeSchemas(args)
	case "vendor-c":
		err = cmdVendorC(args)
	case "-h", "--help", "help":
		usage()
		return
	default:
		err = fmt.Errorf("unknown subcommand %q", sub)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `Usage: devtool <subcommand> [flags]
Subcommands:
  native-build       Build an isolated native binary and provenance manifest
  native-package     Validate build manifest and create deterministic legal archive
  release-version    Validate clean source commit and VERSION
  release-stage      Stage per-platform raw binary, archive, and release record
  release-collect    Validate all five platforms and generate SHA256SUMS
  release-verify-tag Verify release does not exist and bind tag to exact commit
  verify-reports     Verify all five platform E2E JSON reports passed
  install-helm       Download and verify checksum-pinned Linux Helm 3 or 4
  compat-metadata    Generate or check internal/assets/compatibility.json
  normalize-schemas  Normalize collected CRDs and update runtime catalog
  vendor-c           Restore vendored C parser sources and verify toolkit snapshot`)
}

func findRepoRoot(explicit string) (string, error) {
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err2 := os.Stat(filepath.Join(dir, "VERSION")); err2 == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate repository root containing go.mod and VERSION")
		}
		dir = parent
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readBoundedRegular(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("expected bounded regular file: %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("expected bounded regular file: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("input exceeds size limit: %s", path)
	}
	return data, nil
}

func canonicalPrettyJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func canonicalCompactJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func validateOutputPath(root, out string) (string, error) {
	abs, err := filepath.Abs(out)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(abs); err == nil || !os.IsNotExist(err) {
		return "", fmt.Errorf("output must not already exist: %s", abs)
	}
	rel, err := filepath.Rel(root, abs)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) == 0 || (parts[0] != "artifacts" && parts[0] != "build" && parts[0] != "dist") {
			return "", fmt.Errorf("in-checkout outputs must be under artifacts, build or dist")
		}
	}
	return abs, nil
}

func expectedGoVersion(root string) (string, error) {
	data, err := readBoundedRegular(filepath.Join(root, "go.mod"), 1024*1024)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "go" {
			return "go" + fields[1], nil
		}
	}
	return "", fmt.Errorf("go version directive missing from go.mod")
}
