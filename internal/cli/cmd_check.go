package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func runCheck(args []string, out, errOut io.Writer, opts Options) int {
	fs := newFlagSet("check", "Run offline schema and domain validation across a workspace or file.")
	format := fs.String("format", "human", "Output format: human or json.")
	root := fs.String("root", ".", "Workspace root directory.")
	scope := fs.String("scope", "", "Named scope from .argocd-ls.yaml to evaluate.")
	file := fs.String("file", "", "Single YAML file path to report diagnostics for.")
	target := fs.String("target-version", "", "Override Argo CD target version (e.g. auto, 2.14.11, 3.3.6).")
	warnErr := fs.Bool("warnings-as-errors", false, "Exit with code 1 when warning diagnostics are present.")
	switch parseFlags(fs, args, out, errOut) {
	case flagHelp:
		return 0
	case flagError:
		return 2
	}
	if *format != "json" && *format != "human" {
		return exitErr(fmt.Errorf("format must be json or human"), errOut, nil)
	}
	rep, code := checkReportContextWithOptions(context.Background(), *root, *scope, *file, *target, *warnErr, opts)
	return writeReport(rep, *format, out, errOut, code)
}

func checkReportContextWithOptions(parent context.Context, root, scope, file, target string, warningsAsErrors bool, opts Options) (report, int) {
	return checkReportContextWithBuffers(parent, root, scope, file, target, warningsAsErrors, opts, nil)
}

func checkReportContextWithBuffers(parent context.Context, root, scope, file, target string, warningsAsErrors bool, opts Options, buffers map[string]source.Snapshot) (report, int) {
	start := time.Now()
	r := newReport("filesystem", []string{
		"controller-admission-and-runtime",
		"source-hydration",
		"helm-value-file-expansion",
		"template-function-availability",
		"templatePatch-effects",
		"controller-generators",
		"complex-project-policy",
		"CEL",
	})
	ctx, cleanup := withCommandTimeout(parent, 5*time.Second)
	defer cleanup()
	var input workspace.Input
	var loadErr error
	if len(buffers) > 0 {
		input, loadErr = workspace.LoadWithBuffers(ctx, root, scope, file, target, buffers)
	} else {
		input, loadErr = workspace.Load(ctx, root, scope, file, target)
	}
	if loadErr != nil {
		code := "INPUT_INCOMPLETE"
		var we *workspace.Error
		if errors.As(loadErr, &we) {
			code = we.Code
		}
		r.ConfigurationErrors = append(r.ConfigurationErrors, cfgErr{Code: code, Message: loadErr.Error()})
	} else {
		docs := map[string][]analysis.Document{}
		scopeInc := map[string]bool{}
		scopeCounts := map[string][2]int{}
		outputs := map[string]bool{}
		sharedCache := opts.SchemaCache
		if sharedCache == nil {
			sharedCache = analysis.NewSchemaCache(analysis.DefaultSchemaCacheEntries)
		}
		if len(input.Skipped) > 0 {
			r.NotEvaluated = append(r.NotEvaluated, "unrendered-helm-templates")
		}
		slices.SortStableFunc(input.Files, func(a, b workspace.File) int {
			return cmp.Or(cmp.Compare(a.Target.Scope, b.Target.Scope), cmp.Compare(a.Snapshot.URI(), b.Snapshot.URI()))
		})
		type fileOutcome struct {
			parsed analysis.ParsedFile
			res    analysis.Result
			err    error
		}
		outcomes := make([]fileOutcome, len(input.Files))
		if len(input.Files) >= 2 {
			workers := min(runtime.GOMAXPROCS(0), len(input.Files))
			var nextIdx atomic.Int64
			var wg sync.WaitGroup
			wg.Add(workers)
			for range workers {
				go func() {
					defer wg.Done()
					wa := new(analysis.Analyzer)
					wa.SetSchemaCache(sharedCache)
					for {
						if ctx.Err() != nil {
							return
						}
						i := int(nextIdx.Add(1) - 1)
						if i >= len(input.Files) {
							return
						}
						f := input.Files[i]
						parsed, err := analysis.ParseFile(ctx, f.Snapshot)
						if err != nil {
							outcomes[i] = fileOutcome{err: err}
							continue
						}
						wa.BeginFile()
						res, err := wa.AnalyzeParsed(ctx, parsed, f.Target.Version)
						outcomes[i] = fileOutcome{parsed: parsed, res: res, err: err}
					}
				}()
			}
			wg.Wait()
		} else if len(input.Files) == 1 && ctx.Err() == nil {
			f := input.Files[0]
			parsed, err := analysis.ParseFile(ctx, f.Snapshot)
			if err != nil {
				outcomes[0] = fileOutcome{err: err}
			} else {
				wa := new(analysis.Analyzer)
				wa.SetSchemaCache(sharedCache)
				res, err := wa.AnalyzeParsed(ctx, parsed, f.Target.Version)
				outcomes[0] = fileOutcome{parsed: parsed, res: res, err: err}
			}
		}
		budgetAnalyzer := new(analysis.Analyzer)
		budgetAnalyzer.SetSchemaCache(sharedCache)
		serialBudget := false
		for i, f := range input.Files {
			if ctx.Err() != nil {
				break
			}
			outputs[string(f.Snapshot.URI())] = f.Output
			res, e := outcomes[i].res, outcomes[i].err
			if e == nil {
				if serialBudget || !budgetAnalyzer.ReuseProjections(res.Documents) {
					serialBudget = true
					res, e = budgetAnalyzer.AnalyzeParsed(ctx, outcomes[i].parsed, f.Target.Version)
				}
			}
			if e != nil {
				scopeInc[f.Target.Scope] = true
				r.ConfigurationErrors = append(r.ConfigurationErrors, cfgErr{Code: "ANALYSIS_INCOMPLETE", Message: e.Error()})
				continue
			}
			scopeInc[f.Target.Scope] = scopeInc[f.Target.Scope] || res.Incomplete
			docs[f.Target.Scope] = append(docs[f.Target.Scope], res.Documents...)
			counts := scopeCounts[f.Target.Scope]
			completeFile := 0
			if !res.Incomplete {
				completeFile = 1
			}
			scopeCounts[f.Target.Scope] = [2]int{counts[0] + completeFile, counts[1] + len(res.Documents)}
			if f.Output {
				for _, d := range res.Diagnostics {
					d.TargetID = f.Target.ID
					r.Diagnostics = append(r.Diagnostics, d)
				}
			}
		}
		for _, tgt := range input.Targets {
			sc := tgt.Scope
			for _, d := range analysis.Domain(docs[sc], analysis.DomainOptions{
				Context:               ctx,
				LocalPaths:            input.LocalPaths,
				ControlPlaneNamespace: input.Config.ControlPlaneNamespace,
				ReferencePolicy:       input.Config.ReferencePolicy,
				Complete:              input.Complete && !scopeInc[sc],
			}) {
				d.TargetID = tgt.ID
				if outputs[d.URI] {
					r.Diagnostics = append(r.Diagnostics, d)
				}
			}
			tgt.Complete = ctx.Err() == nil && input.Complete && !scopeInc[sc] && assets.Verified(tgt.Version)
			r.Targets = append(r.Targets, tgt)
			if ctx.Err() == nil {
				r.FilesAnalyzed += scopeCounts[sc][0]
				r.ResourcesAnalyzed += scopeCounts[sc][1]
			}
			if !assets.Verified(tgt.Version) {
				r.ConfigurationErrors = append(r.ConfigurationErrors, cfgErr{
					Code:    "TARGET_NOT_VERIFIED",
					Message: "selected target local editing contract is not verified",
				})
			}
		}
	}
	r.AnalysisComplete = loadErr == nil && len(r.ConfigurationErrors) == 0 && !slices.ContainsFunc(r.Targets, func(t workspace.Target) bool { return !t.Complete })
	exit := 2
	if r.AnalysisComplete {
		if slices.ContainsFunc(r.Diagnostics, func(d analysis.Diagnostic) bool { return d.Severity == 1 || (warningsAsErrors && d.Severity == 2) }) {
			exit = 1
		} else {
			exit = 0
		}
	}
	if e := ctx.Err(); e != nil {
		r.AnalysisComplete = false
		exit = 3
		reason := "ANALYSIS_CANCELLED"
		if errors.Is(e, context.DeadlineExceeded) {
			reason = "ANALYSIS_DEADLINE_EXCEEDED"
		}
		r.ConfigurationErrors = append(
			slices.DeleteFunc(r.ConfigurationErrors, func(c cfgErr) bool { return c.Code == "TARGET_NOT_VERIFIED" || c.Code == "ANALYSIS_INCOMPLETE" }),
			cfgErr{Code: reason, Message: e.Error()},
		)
	}
	r.ElapsedMilliseconds = time.Since(start).Milliseconds()
	return r, exit
}
