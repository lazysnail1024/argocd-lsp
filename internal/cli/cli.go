package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	"github.com/lazysnail1024/argocd-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
)

type (
	Options     struct{ SchemaCache *analysis.SchemaCache }
	stringFlags []string

	cfgErr struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}

	rendererInfo struct {
		Output       string                         `json:"output"`
		Directory    string                         `json:"directory"`
		Profile      string                         `json:"profile"`
		ValuesFiles  []workspace.RenderFileIdentity `json:"valuesFiles"`
		Input        *workspace.RenderRequest       `json:"input"`
		Binary       string                         `json:"binary"`
		BinarySHA256 string                         `json:"binarySHA256"`
		Version      string                         `json:"version"`
		Command      []string                       `json:"command"`
		ReleaseName  string                         `json:"releaseName"`
		Namespace    string                         `json:"namespace"`
		KubeVersion  string                         `json:"kubeVersion"`
		APIVersions  []string                       `json:"apiVersions"`
		Chart        string                         `json:"chart"`
		Values       string                         `json:"values"`
		Stdout       string                         `json:"stdout"`
		Stderr       string                         `json:"stderr"`
		Exit         int                            `json:"exit"`
	}

	report struct {
		Product             string                `json:"product"`
		ToolVersion         string                `json:"toolVersion"`
		CatalogHash         string                `json:"catalogHash"`
		InputSource         string                `json:"inputSource"`
		ValidationScope     string                `json:"validationScope"`
		ReportSchemaVersion int                   `json:"reportSchemaVersion"`
		AnalysisComplete    bool                  `json:"analysisComplete"`
		NotEvaluated        []string              `json:"notEvaluated"`
		FilesAnalyzed       int                   `json:"filesAnalyzed"`
		ResourcesAnalyzed   int                   `json:"resourcesAnalyzed"`
		Targets             []workspace.Target    `json:"targets"`
		Diagnostics         []analysis.Diagnostic `json:"diagnostics"`
		ConfigurationErrors []cfgErr              `json:"configurationErrors"`
		ElapsedMilliseconds int64                 `json:"elapsedMilliseconds"`
		Renderer            *rendererInfo         `json:"renderer,omitempty"`
	}
)

type flagParseOutcome int

const (
	flagOK flagParseOutcome = iota
	flagHelp
	flagError
)

func (v *stringFlags) String() string     { return strings.Join(*v, ",") }
func (v *stringFlags) Set(s string) error { *v = append(*v, s); return nil }

func newReport(inputSource string, notEval []string, errs ...cfgErr) report {
	cfgErrs := errs
	if cfgErrs == nil {
		cfgErrs = []cfgErr{}
	}
	return report{
		Product:             buildinfo.Product,
		ToolVersion:         buildinfo.ServerVersion,
		CatalogHash:         assets.CatalogHash(),
		InputSource:         inputSource,
		ValidationScope:     "local-editing-contract",
		ReportSchemaVersion: 1,
		NotEvaluated:        notEval,
		Targets:             []workspace.Target{},
		Diagnostics:         []analysis.Diagnostic{},
		ConfigurationErrors: cfgErrs,
	}
}

func Run(args []string, out, errOut io.Writer) int {
	return RunWithOptions(args, out, errOut, Options{})
}

func exitErr(err error, errOut io.Writer, ctx context.Context) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(errOut, err)
	if ctx != nil && ctx.Err() != nil {
		return 3
	}
	return 2
}

func writeJSON(out, errOut io.Writer, v any) int {
	return exitErr(json.NewEncoder(out).Encode(v), errOut, nil)
}

func newFlagSet(name, summary string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		w := fs.Output()
		fmt.Fprintf(w, "Usage: argocd-ls %s [flags]\n\n%s\n\nFlags:\n", name, summary)
		fs.PrintDefaults()
	}
	return fs
}

func parseFlags(fs *flag.FlagSet, args []string, out, errOut io.Writer) flagParseOutcome {
	var buf bytes.Buffer
	fs.SetOutput(&buf)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = out.Write(buf.Bytes())
			return flagHelp
		}
		_, _ = errOut.Write(buf.Bytes())
		return flagError
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(errOut, "%s: unexpected positional argument(s): %s (run argocd-ls help)\n", fs.Name(), strings.Join(fs.Args(), " "))
		return flagError
	}
	return flagOK
}

func withCommandTimeout(parent context.Context, d time.Duration) (context.Context, func()) {
	sigCtx, stopSig := signal.NotifyContext(parent, os.Interrupt)
	ctx, cancel := context.WithTimeout(sigCtx, d)
	return ctx, func() { cancel(); stopSig() }
}

func writeReport(r report, format string, out, errOut io.Writer, exit int) int {
	var writeErr error
	printf := func(f string, a ...any) {
		if writeErr == nil {
			_, writeErr = fmt.Fprintf(out, f, a...)
		}
	}
	if format == "json" {
		writeErr = json.NewEncoder(out).Encode(r)
	} else {
		status := "incomplete"
		if r.AnalysisComplete {
			status = "complete"
		}
		printf("Files analyzed: %d; resources analyzed: %d; analysis %s.\n", r.FilesAnalyzed, r.ResourcesAnalyzed, status)
		for _, e := range r.ConfigurationErrors {
			printf("%s: %s\n", e.Code, e.Message)
		}
		sevs := map[int]string{1: "error", 2: "warning"}
		for _, d := range r.Diagnostics {
			printf("%s:%d:%d: %s [%s] %s\n", d.URI, d.Range.Start.Line+1, d.Range.Start.Character+1, cmp.Or(sevs[d.Severity], "info"), d.Code, d.Message)
		}
	}
	if writeErr != nil {
		fmt.Fprintln(errOut, writeErr)
		if exit == 3 {
			return 3
		}
		return 2
	}
	return exit
}

func RunWithOptions(args []string, out, errOut io.Writer, opts Options) int {
	if len(args) == 0 || slices.Contains([]string{"help", "--help", "-h"}, args[0]) {
		_, err := fmt.Fprintf(out,
			"argocd-ls (%s)\n"+
				"Commands:\n"+
				"  version [--json]\n"+
				"  explain-config [--root DIR] [--scope NAME] [--target-version VERSION]\n"+
				"  check [--root DIR] [--scope NAME] [--file PATH] [--target-version VERSION] [--format json|human] [--warnings-as-errors]\n"+
				"  explain-compatibility --file PATH [--root DIR] [--target-version VERSION]\n"+
				"  render-check [--root DIR] [--file PATH] [--profile NAME] [--values PATH ...]\n"+
				"  render-cache [--remove DIRECTORY]\n"+
				"  serve --stdio [--log-level LEVEL] [--pprof HOST:PORT]\n\n"+
				"Run 'argocd-ls <command> --help' for command flags.\n"+
				"Offline local schema and domain analysis; no cluster connection or official Argo CD lint.\n",
			buildinfo.BuildMode,
		)
		return exitErr(err, errOut, nil)
	}
	switch args[0] {
	case "version":
		return runVersion(args[1:], out, errOut)
	case "explain-config":
		return runExplainConfig(args[1:], out, errOut)
	case "explain-compatibility":
		return explainCompatibility(args[1:], out, errOut)
	case "render-cache":
		return runRenderCache(args[1:], out, errOut)
	case "render-check":
		return renderCheckContext(context.Background(), args[1:], out, errOut)
	case "check":
		return runCheck(args[1:], out, errOut, opts)
	case "serve":
		return runServe(args[1:], out, errOut)
	default:
		fmt.Fprintf(errOut, "Unknown or unimplemented command %q. Run argocd-ls help.\n", args[0])
		return 2
	}
}
