package buildinfo

import (
	"runtime/debug"
	"strings"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
)

const Product, Server = "argo-cd", "argocd-ls"

var ServerVersion, SourceCommit, Dirty, BuildMode = "0.0.0-dev", "", "true", "development"

func Current() map[string]any {
	def := assets.DefaultVersion()
	var toolkitVersion, commit any
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == "github.com/lazysnail1024/k8s-crd-toolkit" {
				toolkitVersion = dep.Version
				break
			}
		}
	}
	if s := strings.TrimSpace(SourceCommit); s != "" {
		commit = s
	}
	return map[string]any{
		"product": Product, "serverVersion": ServerVersion, "adapterContractVersion": 1,
		"configSchemaVersions": []int{1, 2}, "reportSchemaVersions": []int{1}, "packFormatVersions": []int{},
		"toolkitVersion": toolkitVersion, "catalogHash": assets.CatalogHash(), "sourceCommit": commit,
		"dirty": Dirty != "false", "buildMode": BuildMode, "analysisReady": def != "",
		"defaultTargetVersion": def, "supportedVersions": assets.SupportedVersions(),
	}
}
