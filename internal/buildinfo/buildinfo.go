package buildinfo

import (
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
)

const Product, Server = "argo-cd", "argocd-ls"

var ServerVersion, SourceCommit, Dirty, BuildMode = "0.0.0-dev", "", "true", "development"

type Info struct {
	Product                string                       `json:"product"`
	ServerVersion          string                       `json:"serverVersion"`
	AdapterContractVersion int                          `json:"adapterContractVersion"`
	ConfigSchemaVersions   []int                        `json:"configSchemaVersions"`
	ReportSchemaVersions   []int                        `json:"reportSchemaVersions"`
	PackFormatVersions     []int                        `json:"packFormatVersions"`
	ToolkitVersion         *string                      `json:"toolkitVersion"`
	CatalogHash            string                       `json:"catalogHash"`
	SourceCommit           *string                      `json:"sourceCommit"`
	Dirty                  bool                         `json:"dirty"`
	BuildMode              string                       `json:"buildMode"`
	AnalysisReady          bool                         `json:"analysisReady"`
	DefaultTargetVersion   string                       `json:"defaultTargetVersion"`
	SupportedVersions      assets.SupportedVersionsInfo `json:"supportedVersions"`
	GoVersion              string                       `json:"goVersion"`
	Platform               string                       `json:"platform"`
}

func Current() Info {
	def := assets.DefaultVersion()
	var toolkitVersion, commit *string
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == "github.com/lazysnail1024/k8s-crd-toolkit" {
				v := dep.Version
				toolkitVersion = &v
				break
			}
		}
	}
	if s := strings.TrimSpace(SourceCommit); s != "" {
		commit = &s
	}
	return Info{
		Product:                Product,
		ServerVersion:          ServerVersion,
		AdapterContractVersion: 1,
		ConfigSchemaVersions:   []int{1, 2},
		ReportSchemaVersions:   []int{1},
		PackFormatVersions:     []int{},
		ToolkitVersion:         toolkitVersion,
		CatalogHash:            assets.CatalogHash(),
		SourceCommit:           commit,
		Dirty:                  Dirty != "false",
		BuildMode:              BuildMode,
		AnalysisReady:          def != "",
		DefaultTargetVersion:   def,
		SupportedVersions:      assets.SupportedVersions(),
		GoVersion:              runtime.Version(),
		Platform:               runtime.GOOS + "/" + runtime.GOARCH,
	}
}
