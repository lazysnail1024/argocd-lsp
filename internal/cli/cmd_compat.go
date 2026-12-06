package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

type compatDiskIdentity struct {
	Source        string `json:"source"`
	URI           string `json:"uri"`
	SHA256        string `json:"sha256"`
	ConfigHash    string `json:"configHash"`
	ConfigSource  string `json:"configSource"`
	TargetVersion string `json:"targetVersion"`
	TargetSource  string `json:"targetSource"`
}

func explainCompatibility(args []string, out, errOut io.Writer) int {
	fs := newFlagSet("explain-compatibility", "Explain Argo CD version compatibility for a single YAML manifest.")
	root := fs.String("root", ".", "Workspace root directory.")
	file := fs.String("file", "", "Path to the YAML file to evaluate (required).")
	target := fs.String("target-version", "", "Override Argo CD target version (e.g. auto, 2.14.11, 3.3.6).")
	switch parseFlags(fs, args, out, errOut) {
	case flagHelp:
		return 0
	case flagError:
		return 2
	}
	if *file == "" {
		fmt.Fprintln(errOut, "explain-compatibility requires --file PATH")
		return 2
	}
	ctx, cleanup := withCommandTimeout(context.Background(), 5*time.Second)
	defer cleanup()

	catalog, err := workspace.Prepare(ctx, *root, *target, nil, nil)
	if err != nil {
		return exitErr(err, errOut, ctx)
	}
	rawPath := *file
	if !filepath.IsAbs(rawPath) {
		rawPath = filepath.Join(catalog.Input.Root, rawPath)
	}
	resolved, err := filepath.EvalSymlinks(rawPath)
	if err != nil {
		return exitErr(err, errOut, ctx)
	}
	selected, err := filepath.Abs(resolved)
	if err != nil {
		return exitErr(err, errOut, ctx)
	}
	selection, included, err := catalog.Select(selected, true)
	if err != nil {
		return exitErr(err, errOut, ctx)
	}
	if !included {
		return exitErr(fmt.Errorf("selected file is outside the workspace root"), errOut, ctx)
	}
	text, err := workspace.ReadFile(ctx, selected)
	if err != nil {
		return exitErr(err, errOut, ctx)
	}
	snap, err := source.New(source.URI(workspace.FileURI(selected)), 1, text)
	if err != nil {
		return exitErr(err, errOut, ctx)
	}
	analyzer := new(analysis.CompatibilityAnalyzer)
	checked := analysis.Result{Incomplete: true}
	skipped := workspace.IsHelmTemplate(catalog.Input.Root, selected, snap)
	if !skipped {
		checked, err = analyzer.Analyze(ctx, snap)
		if err != nil {
			return exitErr(err, errOut, ctx)
		}
	}
	identity := compatDiskIdentity{
		Source:        "disk",
		URI:           string(snap.URI()),
		SHA256:        wt.SHA256Hex([]byte(text)),
		ConfigHash:    selection.ConfigHash,
		ConfigSource:  "disk-or-defaults",
		TargetVersion: selection.Version,
		TargetSource:  selection.Source,
	}
	var traceOut io.Writer
	if os.Getenv("ARGOCD_LS_TRACE") == "1" {
		traceOut = errOut
	}
	rep, comp, _, err := analyzer.Explain(ctx, checked, selection.Version, catalog.Input.Root, selection.Scope, identity, skipped, traceOut)
	if err != nil {
		return exitErr(err, errOut, ctx)
	}
	if err := json.NewEncoder(out).Encode(rep); err != nil {
		return exitErr(err, errOut, ctx)
	}
	if comp {
		return 0
	}
	return 2
}
