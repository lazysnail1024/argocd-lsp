package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lazysnail1024/argocd-lsp/internal/applog"
	"github.com/lazysnail1024/argocd-lsp/internal/lsp"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
)

func runServe(args []string, out, errOut io.Writer) int {
	fs := newFlagSet("serve", "Start the Argo CD Language Server Protocol server over stdio.")
	stdio := fs.Bool("stdio", false, "Serve LSP JSON-RPC messages over stdin and stdout (required).")
	logLevel := fs.String("log-level", "", "Structured log level on stderr: off, error, warn, info, debug (overrides ARGOCD_LS_LOG_LEVEL).")
	pprofAddr := fs.String("pprof", "", "Loopback host:port (e.g. 127.0.0.1:6060) for pprof diagnostics (overrides ARGOCD_LS_PPROF).")
	switch parseFlags(fs, args, out, errOut) {
	case flagHelp:
		return 0
	case flagError:
		return 2
	}
	if !*stdio {
		return exitErr(fmt.Errorf("serve requires --stdio"), errOut, nil)
	}

	var level applog.Level
	var err error
	if strings.TrimSpace(*logLevel) != "" {
		level, err = applog.ParseLevel(*logLevel)
	} else {
		level, err = applog.LevelFromEnv()
	}
	if err != nil {
		return exitErr(err, errOut, nil)
	}
	logger := applog.Discard()
	if level != applog.LevelOff {
		logger = applog.New(errOut, level)
	}

	addr := strings.TrimSpace(*pprofAddr)
	if addr == "" {
		addr = strings.TrimSpace(os.Getenv("ARGOCD_LS_PPROF"))
	}
	if addr != "" {
		if err := lsp.ValidateLoopbackAddr(addr); err != nil {
			return exitErr(err, errOut, nil)
		}
	}

	return lsp.RunWithOptions(os.Stdin, out, errOut, lsp.Options{
		Trace:     os.Getenv("ARGOCD_LS_TRACE") == "1",
		Logger:    logger,
		PprofAddr: addr,
		Renderer: func(ctx context.Context, req workspace.RenderRequest) (lsp.RenderResult, error) {
			rep, code, err := executeRender(ctx, req, "", "", false)
			if err != nil {
				return lsp.RenderResult{}, err
			}
			var dir, output string
			if rep.Renderer != nil {
				dir = rep.Renderer.Directory
				output = rep.Renderer.Output
			}
			if code >= 2 || rep.Renderer == nil {
				reason := fmt.Sprintf("render-check failed with exit %d", code)
				if len(rep.ConfigurationErrors) > 0 {
					reason += ": " + rep.ConfigurationErrors[0].Message
				}
				suffix := ""
				if dir != "" {
					suffix = "; retained evidence: " + dir
				}
				return lsp.RenderResult{}, fmt.Errorf("%s%s", reason, suffix)
			}
			repPath := filepath.Join(dir, "report.json")
			return lsp.RenderResult{
				Output:  output,
				Report:  repPath,
				Message: fmt.Sprintf("Argo CD render-check: analysisComplete=%v, %d diagnostics. Generated YAML: %s; report: %s", rep.AnalysisComplete, len(rep.Diagnostics), output, repPath),
			}, nil
		},
	})
}
