package cli

import (
	"fmt"
	"io"

	"github.com/lazysnail1024/argocd-lsp/internal/buildinfo"
)

func runVersion(args []string, out, errOut io.Writer) int {
	fs := newFlagSet("version", "Print argocd-ls build, Go toolchain, toolkit, and embedded catalog metadata.")
	asJSON := fs.Bool("json", false, "Emit version and embedded catalog metadata as JSON.")
	switch parseFlags(fs, args, out, errOut) {
	case flagHelp:
		return 0
	case flagError:
		return 2
	}
	info := buildinfo.Current()
	if *asJSON {
		return writeJSON(out, errOut, info)
	}
	toolkit := "unknown"
	if info.ToolkitVersion != nil && *info.ToolkitVersion != "" {
		toolkit = *info.ToolkitVersion
	}
	catalogShort := info.CatalogHash
	if len(catalogShort) > 12 {
		catalogShort = catalogShort[:12]
	}
	_, err := fmt.Fprintf(out,
		"%s %s (local editing contract; %s build)\n"+
			"Environment: %s %s\n"+
			"Toolkit: %s\n"+
			"Catalog: %s (%d releases: %s..%s; default %s)\n",
		buildinfo.Server, info.ServerVersion, info.BuildMode,
		info.GoVersion, info.Platform,
		toolkit,
		catalogShort, info.SupportedVersions.ReleaseCount, info.SupportedVersions.Min, info.SupportedVersions.Max, info.DefaultTargetVersion,
	)
	return exitErr(err, errOut, nil)
}
