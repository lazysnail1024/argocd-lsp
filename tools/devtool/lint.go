package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
)

var (
	reMDLink       = regexp.MustCompile(`\[[^\]]+\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	reModReplace   = regexp.MustCompile(`(?m)^\s*replace\b`)
	reModToolkit   = regexp.MustCompile(`github\.com/lazysnail1024/k8s-crd-toolkit\s+(\S+)`)
	forbiddenBases = map[string]bool{
		"AGENTS.md": true, "CLAUDE.md": true, "GEMINI.md": true,
		"DESIGN.md": true, "FAILURE_MODES.md": true, ".cursorrules": true, ".windsurfrules": true,
	}
)

func hasCJK(s string) bool {
	for _, r := range s {
		if (r >= 0x3000 && r <= 0x303F) || (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0xFF00 && r <= 0xFFEF) {
			return true
		}
	}
	return false
}

func isASCII(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

func gitFiles(root string, args ...string) []string {
	out := wt.Must(exec.Command("git", append([]string{"-C", root, "ls-files"}, args...)...).Output())
	var res []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if l != "" {
			res = append(res, filepath.ToSlash(l))
		}
	}
	return res
}

func checkMarkdownLinks(root, rel string, data []byte, errs *[]string) {
	baseDir := filepath.Dir(filepath.Join(root, filepath.FromSlash(rel)))
	cleanRoot := filepath.Clean(root)
	inFence := false
	for idx, line := range strings.Split(string(data), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		for _, m := range reMDLink.FindAllStringSubmatch(line, -1) {
			target := strings.TrimSpace(m[1])
			if target == "" || strings.HasPrefix(target, "#") || strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			pathPart, _, _ := strings.Cut(target, "#")
			if pathPart == "" {
				continue
			}
			resolved := filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(pathPart)))
			relToRoot, err := filepath.Rel(cleanRoot, resolved)
			if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
				*errs = append(*errs, fmt.Sprintf("%s:%d: link escapes repository root: %s", rel, idx+1, target))
				continue
			}
			if _, err := os.Stat(resolved); err != nil {
				*errs = append(*errs, fmt.Sprintf("%s:%d: broken relative link: %s", rel, idx+1, target))
			}
		}
	}
}

func cmdLintRepo(args []string) error {
	return runCaught(func() {
		fl := parseStrFlags("lint-repo", args, map[string]string{"root": ""})
		root := findRepoRoot(fl["root"])
		var errs []string

		tracked := gitFiles(root)
		active := gitFiles(root, "--cached", "--others", "--exclude-standard")

		// 1. Committed hygiene & no vendor/raw schemas.
		for _, rel := range tracked {
			base := filepath.Base(rel)
			if forbiddenBases[base] || strings.HasSuffix(base, "_SCENARIOS.md") || strings.HasSuffix(base, ".py") {
				errs = append(errs, fmt.Sprintf("forbidden tracked file: %s", rel))
			}
			for _, pfx := range []string{"artifacts/", "vendor/", "dist/", "build/"} {
				if strings.HasPrefix(rel, pfx) {
					errs = append(errs, fmt.Sprintf("forbidden tracked directory %s: %s", pfx, rel))
				}
			}
			if strings.HasPrefix(rel, "schemas/") && (strings.HasSuffix(rel, ".yaml") || strings.HasSuffix(rel, ".yml") || strings.HasSuffix(rel, ".json")) {
				errs = append(errs, fmt.Sprintf("raw CRD schema file must not be tracked under schemas/: %s", rel))
			}
		}

		// 2. Toolkit contract hash lock & go.mod alignment.
		var lock struct {
			ContractFile          string `json:"contractFile"`
			ContractSha256        string `json:"contractSha256"`
			ImplementationVersion string `json:"implementationVersion"`
		}
		readJSON(filepath.Join(root, "contracts", "toolkit.lock.json"), 1<<20, &lock)
		contractPath := filepath.Join(root, "contracts", lock.ContractFile)
		contractBytes := readReg(contractPath, 4<<20)
		if got := wt.SHA256Hex(contractBytes); got != lock.ContractSha256 {
			errs = append(errs, fmt.Sprintf("contracts/%s SHA-256 %s != toolkit.lock.json %s", lock.ContractFile, got, lock.ContractSha256))
		}
		goModBytes := readReg(filepath.Join(root, "go.mod"), 1<<20)
		if reModReplace.Match(goModBytes) {
			errs = append(errs, "go.mod must not contain replace directives")
		}
		if m := reModToolkit.FindSubmatch(goModBytes); m == nil || string(m[1]) != lock.ImplementationVersion {
			errs = append(errs, fmt.Sprintf("go.mod k8s-crd-toolkit version does not match toolkit.lock.json %q", lock.ImplementationVersion))
		}

		// 3. No internal toolkit imports or cross-LSP imports.
		envMap, envSlice := sanitizedBuildEnv()
		goBin := resolveGoBin(envMap)
		cmd := exec.Command(goBin, "list", "-mod=readonly", "-deps", "./cmd/...", "./internal/...")
		cmd.Dir, cmd.Env = root, envSlice
		depsOut, err := cmd.CombinedOutput()
		if err != nil {
			errs = append(errs, fmt.Sprintf("go list -deps failed: %v\n%s", err, string(depsOut)))
		} else {
			for _, dep := range strings.Split(strings.TrimSpace(string(depsOut)), "\n") {
				if strings.Contains(dep, "k8s-crd-toolkit/") && strings.Contains(dep, "/internal/") && !strings.HasPrefix(dep, "github.com/lazysnail1024/k8s-crd-toolkit/yamlview/internal/") {
					errs = append(errs, fmt.Sprintf("forbidden toolkit internal dependency: %s", dep))
				}
				if strings.Contains(dep, "argo-workflows-lsp") {
					errs = append(errs, fmt.Sprintf("forbidden cross-LSP dependency: %s", dep))
				}
			}
		}

		// 4. Active file checks: ASCII Go, no CJK, no -mod=vendor in CI/tools, valid Markdown links.
		for _, rel := range active {
			full := filepath.Join(root, filepath.FromSlash(rel))
			info, err := os.Lstat(full)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			b, err := os.ReadFile(full)
			if err != nil {
				continue
			}
			if strings.HasSuffix(rel, ".go") && !isASCII(b) {
				errs = append(errs, fmt.Sprintf("%s contains non-ASCII bytes (escape Unicode literals)", rel))
			}
			if strings.HasPrefix(rel, ".github/workflows/") && strings.Contains(string(b), "-mod=vendor") {
				errs = append(errs, fmt.Sprintf("%s must not use -mod=vendor", rel))
			}
			if rel != "contracts/"+lock.ContractFile && !strings.HasPrefix(filepath.Base(rel), "LICENSE") && !strings.HasPrefix(rel, "compat/") && hasCJK(string(b)) {
				errs = append(errs, fmt.Sprintf("%s contains CJK characters in committed content", rel))
			}
			if strings.HasSuffix(rel, ".md") && rel != "contracts/"+lock.ContractFile {
				checkMarkdownLinks(root, rel, b, &errs)
			}
		}

		if len(errs) > 0 {
			slices.Sort(errs)
			wt.Reqf(false, "lint-repo failed (%d issues):\n  %s", len(errs), strings.Join(errs, "\n  "))
		}
		fmt.Printf("lint-repo ok (%d active files checked)\n", len(active))
	})
}
