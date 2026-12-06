package cli

import (
	"context"
	"io"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	"github.com/lazysnail1024/argocd-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
)

type explainConfigResponse struct {
	Product                    string                      `json:"product"`
	SchemaVersion              int                         `json:"schemaVersion"`
	Root                       string                      `json:"root"`
	Config                     workspace.Config            `json:"config"`
	Targets                    []workspace.Target          `json:"targets"`
	AnalysisReady              bool                        `json:"analysisReady"`
	InputSource                string                      `json:"inputSource"`
	Coverage                   string                      `json:"coverage"`
	WorkspaceDiscoveryComplete bool                        `json:"workspaceDiscoveryComplete"`
	Deprecations               []workspace.DeprecationNote `json:"deprecations,omitempty"`
}

func runExplainConfig(args []string, out, errOut io.Writer) int {
	fs := newFlagSet("explain-config", "Inspect resolved .argocd-ls.yaml configuration, scopes, targets, and migration notices.")
	root := fs.String("root", ".", "Workspace root directory.")
	scope := fs.String("scope", "", "Named scope from .argocd-ls.yaml to evaluate.")
	target := fs.String("target-version", "", "Override Argo CD target version (e.g. auto, 2.14.11, 3.3.6).")
	switch parseFlags(fs, args, out, errOut) {
	case flagHelp:
		return 0
	case flagError:
		return 2
	}
	ctx, cleanup := withCommandTimeout(context.Background(), 5*time.Second)
	defer cleanup()
	input, err := workspace.Load(ctx, *root, *scope, "", *target)
	if err != nil {
		return exitErr(err, errOut, ctx)
	}
	return writeJSON(out, errOut, explainConfigResponse{
		Product:                    buildinfo.Product,
		SchemaVersion:              1,
		Root:                       input.Root,
		Config:                     input.Config,
		Targets:                    input.Targets,
		AnalysisReady:              assets.DefaultVersion() != "",
		InputSource:                "disk",
		Coverage:                   "configuration-only",
		WorkspaceDiscoveryComplete: input.Complete,
		Deprecations:               input.Deprecations,
	})
}
