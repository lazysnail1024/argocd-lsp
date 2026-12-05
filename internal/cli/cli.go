package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	"github.com/lazysnail1024/argocd-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argocd-lsp/internal/lsp"
	"github.com/lazysnail1024/argocd-lsp/internal/rendercache"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

type (
	M           = map[string]any
	Options     struct{ SchemaCache *analysis.SchemaCache }
	stringFlags []string
	cfgErr      struct {
		Code    string `json:"code"`
		Message string `json:"message"`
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
		Renderer            M                     `json:"renderer,omitempty"`
	}
	outputBudget struct {
		mu        sync.Mutex
		remaining int
		exceeded  bool
		cancel    context.CancelFunc
	}
	boundedOutput struct {
		buffer bytes.Buffer
		budget *outputBudget
	}
	customRenderOutput struct {
		path, chart string
		root        *os.Root
		identity    os.FileInfo
	}
)

func (v *stringFlags) String() string     { return strings.Join(*v, ",") }
func (v *stringFlags) Set(s string) error { *v = append(*v, s); return nil }
func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	b.budget.mu.Lock()
	defer b.budget.mu.Unlock()
	if len(p) > b.budget.remaining {
		b.budget.exceeded, p = true, p[:b.budget.remaining]
		b.budget.cancel()
	}
	b.budget.remaining -= len(p)
	_, _ = b.buffer.Write(p)
	return n, nil
}
func newReport(inputSource string, notEval []string, errs ...cfgErr) report {
	return report{Product: buildinfo.Product, ToolVersion: buildinfo.ServerVersion, CatalogHash: assets.CatalogHash(), InputSource: inputSource, ValidationScope: "local-editing-contract", ReportSchemaVersion: 1, NotEvaluated: notEval, Targets: []workspace.Target{}, Diagnostics: []analysis.Diagnostic{}, ConfigurationErrors: wt.Pick(errs != nil, errs, []cfgErr{})}
}
func Run(args []string, out, errOut io.Writer) int {
	return RunWithOptions(args, out, errOut, Options{})
}
func exitErr(err error, errOut io.Writer, ctx context.Context) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(errOut, err)
	return wt.Pick(ctx != nil && ctx.Err() != nil, 3, 2)
}
func writeJSON(out, errOut io.Writer, v any) int {
	return exitErr(json.NewEncoder(out).Encode(v), errOut, nil)
}
func parseFlags(fs *flag.FlagSet, args []string, errOut io.Writer) bool {
	fs.SetOutput(errOut)
	if fs.Parse(args) != nil {
		return false
	}
	wt.DoIf(fs.NArg() != 0, func() {
		fmt.Fprintf(errOut, "%s: unexpected positional argument(s): %s (run argocd-ls help)\n", fs.Name(), strings.Join(fs.Args(), " "))
	})
	return fs.NArg() == 0
}
func withCommandTimeout(parent context.Context, d time.Duration) (context.Context, func()) {
	sigCtx, stopSig := signal.NotifyContext(parent, os.Interrupt)
	ctx, cancel := context.WithTimeout(sigCtx, d)
	return ctx, func() { cancel(); stopSig() }
}
func RunWithOptions(args []string, out, errOut io.Writer, opts Options) (exit int) {
	defer wt.CatchStop()
	if len(args) == 0 || slices.Contains([]string{"help", "--help", "-h"}, args[0]) {
		_, err := fmt.Fprintf(out, "argocd-ls (%s)\nCommands:\n  version [--json]\n  explain-config [--root DIR] [--scope NAME] [--target-version VERSION]\n  check [--root DIR] [--scope NAME] [--file PATH] [--target-version VERSION] [--format json|human] [--warnings-as-errors]\n  explain-compatibility --file PATH [--root DIR] [--target-version VERSION]\n  render-check [--root DIR] [--file PATH] [--profile NAME] [--values PATH ...]\n  render-cache [--remove DIRECTORY]\n  serve --stdio\n\nOffline local schema and domain analysis; no cluster connection or official Argo CD lint.\n", buildinfo.BuildMode)
		return exitErr(err, errOut, nil)
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	mustFlags := func() { wt.SetStop(&exit, !parseFlags(fs, args[1:], errOut), 2) }
	switch args[0] {
	case "version":
		asJSON := fs.Bool("json", false, "")
		mustFlags()
		if *asJSON {
			return writeJSON(out, errOut, buildinfo.Current())
		}
		_, err := fmt.Fprintf(out, "%s %s (local editing contract; %s build)\n", buildinfo.Server, buildinfo.ServerVersion, buildinfo.BuildMode)
		return exitErr(err, errOut, nil)
	case "explain-config":
		root, scope, target := fs.String("root", ".", ""), fs.String("scope", "", ""), fs.String("target-version", "", "")
		mustFlags()
		ctx, cleanup := withCommandTimeout(context.Background(), 5*time.Second)
		defer cleanup()
		input, e := workspace.Load(ctx, *root, *scope, "", *target)
		wt.SetStop(&exit, e != nil, exitErr(e, errOut, ctx))
		return writeJSON(out, errOut, M{"product": buildinfo.Product, "schemaVersion": 1, "root": input.Root, "config": input.Config, "targets": input.Targets, "analysisReady": assets.DefaultVersion() != "", "inputSource": "disk", "coverage": "configuration-only", "workspaceDiscoveryComplete": input.Complete})
	case "explain-compatibility":
		return explainCompatibility(args[1:], out, errOut)
	case "render-cache":
		remove := fs.String("remove", "", "")
		mustFlags()
		if *remove != "" {
			e := rendercache.Remove(*remove)
			return wt.Pick(e != nil, func() int { return exitErr(e, errOut, nil) }, func() int { return writeJSON(out, errOut, M{"removed": *remove}) })()
		}
		entries, e := rendercache.List()
		return wt.Pick(e != nil, func() int { return exitErr(e, errOut, nil) }, func() int { return writeJSON(out, errOut, M{"entries": entries}) })()
	case "render-check":
		return renderCheckContext(context.Background(), args[1:], out, errOut)
	case "check":
		format, root, scope, file, target, warnErr := fs.String("format", "human", ""), fs.String("root", ".", ""), fs.String("scope", "", ""), fs.String("file", "", ""), fs.String("target-version", "", ""), fs.Bool("warnings-as-errors", false, "")
		mustFlags()
		if *format != "json" && *format != "human" {
			return exitErr(fmt.Errorf("format must be json or human"), errOut, nil)
		}
		rep, code := checkReportContextWithOptions(context.Background(), *root, *scope, *file, *target, *warnErr, opts)
		return writeReport(rep, *format, out, errOut, code)
	case "serve":
		stdio := fs.Bool("stdio", false, "")
		mustFlags()
		if !*stdio {
			return exitErr(fmt.Errorf("serve requires --stdio"), errOut, nil)
		}
		return lsp.Run(os.Stdin, out, errOut, func(ctx context.Context, req workspace.RenderRequest) (lsp.RenderResult, error) {
			rep, code, err := executeRender(ctx, req, "", "", false)
			if err != nil {
				return lsp.RenderResult{}, err
			}
			dir, _ := rep.Renderer["directory"].(string)
			output, _ := rep.Renderer["output"].(string)
			if code >= 2 || rep.Renderer == nil {
				reason := fmt.Sprintf("render-check failed with exit %d", code)
				wt.DoIf(len(rep.ConfigurationErrors) > 0, func() { reason += ": " + rep.ConfigurationErrors[0].Message })
				return lsp.RenderResult{}, fmt.Errorf("%s%s", reason, wt.Pick(dir != "", "; retained evidence: "+dir, ""))
			}
			repPath := filepath.Join(dir, "report.json")
			return lsp.RenderResult{Output: output, Report: repPath, Message: fmt.Sprintf("Argo CD render-check: analysisComplete=%v, %d diagnostics. Generated YAML: %s; report: %s", rep.AnalysisComplete, len(rep.Diagnostics), output, repPath)}, nil
		})
	default:
		fmt.Fprintf(errOut, "Unknown or unimplemented command %q. Run argocd-ls help.\n", args[0])
		return 2
	}
}
func checkReportContextWithOptions(parent context.Context, root, scope, file, target string, warningsAsErrors bool, opts Options) (report, int) {
	start := time.Now()
	r := newReport("filesystem", []string{"controller-admission-and-runtime", "source-hydration", "helm-value-file-expansion", "template-function-availability", "templatePatch-effects", "controller-generators", "complex-project-policy", "CEL"})
	ctx, cleanup := withCommandTimeout(parent, 5*time.Second)
	defer cleanup()
	input, loadErr := workspace.Load(ctx, root, scope, file, target)
	if loadErr != nil {
		e, ok := loadErr.(*workspace.Error)
		code := "INPUT_INCOMPLETE"
		wt.DoIf(ok, func() { code = e.Code })
		r.ConfigurationErrors = append(r.ConfigurationErrors, cfgErr{code, loadErr.Error()})
	} else {
		docs, scopeInc, scopeCounts, outputs := map[string][]analysis.Document{}, map[string]bool{}, map[string][2]int{}, map[string]bool{}
		analyzer := new(analysis.Analyzer)
		analyzer.SetSchemaCache(opts.SchemaCache)
		wt.AppendIf(&r.NotEvaluated, len(input.Skipped) > 0, "unrendered-helm-templates")
		slices.SortStableFunc(input.Files, func(a, b workspace.File) int {
			return cmp.Or(cmp.Compare(a.Target.Scope, b.Target.Scope), cmp.Compare(a.Snapshot.URI(), b.Snapshot.URI()))
		})
		type parsedFile struct {
			file analysis.ParsedFile
			err  error
		}
		pCtx, pCancel := context.WithCancel(ctx)
		ready, pDone := make(chan parsedFile), make(chan struct{})
		go func() {
			defer func() { close(ready); close(pDone) }()
			for _, f := range input.Files {
				if pCtx.Err() != nil {
					return
				}
				parsed, err := analysis.ParseFile(pCtx, f.Snapshot)
				select {
				case ready <- parsedFile{parsed, err}:
				case <-pCtx.Done():
					return
				}
			}
		}()
		defer func() { pCancel(); <-pDone }()
		for _, f := range input.Files {
			parsed, ok := parsedFile{}, false
			wt.DoIf(ctx.Err() == nil, func() { parsed, ok = <-ready })
			if !ok {
				break
			}
			outputs[string(f.Snapshot.URI())] = f.Output
			res, e := analysis.Result{}, parsed.err
			wt.DoIf(e == nil, func() { res, e = analyzer.AnalyzeParsed(ctx, parsed.file, f.Target.Version) })
			if e != nil {
				scopeInc[f.Target.Scope], r.ConfigurationErrors = true, append(r.ConfigurationErrors, cfgErr{"ANALYSIS_INCOMPLETE", e.Error()})
				continue
			}
			scopeInc[f.Target.Scope], docs[f.Target.Scope] = scopeInc[f.Target.Scope] || res.Incomplete, append(docs[f.Target.Scope], res.Documents...)
			counts := scopeCounts[f.Target.Scope]
			scopeCounts[f.Target.Scope] = [2]int{counts[0] + wt.B2i(!res.Incomplete), counts[1] + len(res.Documents)}
			wt.Each(wt.Pick(f.Output, res.Diagnostics, nil), func(d analysis.Diagnostic) {
				d.TargetID = f.Target.ID
				r.Diagnostics = append(r.Diagnostics, d)
			})
		}
		for _, tgt := range input.Targets {
			sc := tgt.Scope
			for _, d := range analysis.Domain(docs[sc], analysis.DomainOptions{Context: ctx, LocalPaths: input.LocalPaths, ControlPlaneNamespace: input.Config.ControlPlaneNamespace, ReferencePolicy: input.Config.ReferencePolicy, Complete: input.Complete && !scopeInc[sc]}) {
				d.TargetID = tgt.ID
				wt.AppendIf(&r.Diagnostics, outputs[d.URI], d)
			}
			tgt.Complete = ctx.Err() == nil && input.Complete && !scopeInc[sc] && assets.Verified(tgt.Version)
			r.Targets = append(r.Targets, tgt)
			wt.Set2(&r.FilesAnalyzed, &r.ResourcesAnalyzed, ctx.Err() == nil, r.FilesAnalyzed+scopeCounts[sc][0], r.ResourcesAnalyzed+scopeCounts[sc][1])
			wt.AppendIf(&r.ConfigurationErrors, !assets.Verified(tgt.Version), cfgErr{"TARGET_NOT_VERIFIED", "selected target local editing contract is not verified"})
		}
	}
	r.AnalysisComplete = loadErr == nil && len(r.ConfigurationErrors) == 0 && !slices.ContainsFunc(r.Targets, func(t workspace.Target) bool { return !t.Complete })
	exit := wt.Pick(r.AnalysisComplete, wt.Pick(slices.ContainsFunc(r.Diagnostics, func(d analysis.Diagnostic) bool { return d.Severity == 1 || (warningsAsErrors && d.Severity == 2) }), 1, 0), 2)
	if e := ctx.Err(); e != nil {
		r.AnalysisComplete, exit = false, 3
		r.ConfigurationErrors = append(slices.DeleteFunc(r.ConfigurationErrors, func(c cfgErr) bool { return c.Code == "TARGET_NOT_VERIFIED" || c.Code == "ANALYSIS_INCOMPLETE" }), cfgErr{wt.Pick(errors.Is(e, context.DeadlineExceeded), "ANALYSIS_DEADLINE_EXCEEDED", "ANALYSIS_CANCELLED"), e.Error()})
	}
	r.ElapsedMilliseconds = time.Since(start).Milliseconds()
	return r, exit
}
func writeReport(r report, format string, out, errOut io.Writer, exit int) int {
	writeErr := error(nil)
	printf := func(f string, a ...any) { wt.DoIf(writeErr == nil, func() { _, writeErr = fmt.Fprintf(out, f, a...) }) }
	if format == "json" {
		writeErr = json.NewEncoder(out).Encode(r)
	} else {
		printf("Files analyzed: %d; resources analyzed: %d; analysis %s.\n", r.FilesAnalyzed, r.ResourcesAnalyzed, wt.Pick(r.AnalysisComplete, "complete", "incomplete"))
		for _, e := range r.ConfigurationErrors {
			printf("%s: %s\n", e.Code, e.Message)
		}
		sevs := map[int]string{1: "error", 2: "warning"}
		for _, d := range r.Diagnostics {
			printf("%s:%d:%d: %s [%s] %s\n", d.URI, d.Range.Start.Line+1, d.Range.Start.Character+1, cmp.Or(sevs[d.Severity], "info"), d.Code, d.Message)
		}
	}
	wt.DoIf(writeErr != nil, func() { fmt.Fprintln(errOut, writeErr) })
	return wt.Pick(writeErr != nil, wt.Pick(exit == 3, 3, 2), exit)
}
func explainCompatibility(args []string, out, errOut io.Writer) (exit int) {
	fs := flag.NewFlagSet("explain-compatibility", flag.ContinueOnError)
	root, file, target := fs.String("root", ".", ""), fs.String("file", "", ""), fs.String("target-version", "", "")
	if !parseFlags(fs, args, errOut) || *file == "" {
		wt.DoIf(*file == "", func() { fmt.Fprintln(errOut, "explain-compatibility requires --file PATH") })
		return 2
	}
	ctx, cleanup := withCommandTimeout(context.Background(), 5*time.Second)
	defer cleanup()
	var err error
	defer func() { wt.DoIf(err != nil, func() { exit = exitErr(err, errOut, ctx) }) }()
	defer wt.Catch(&err)
	catalog := wt.Must(workspace.Prepare(ctx, *root, *target, nil, nil))
	selected := wt.Must(filepath.Abs(wt.Must(filepath.EvalSymlinks(wt.Pick(filepath.IsAbs(*file), *file, filepath.Join(catalog.Input.Root, *file))))))
	selection, included, e := catalog.Select(selected, true)
	wt.Chk(e)
	wt.Reqf(included, "selected file is outside the workspace root")
	text := wt.Must(workspace.ReadFile(ctx, selected))
	snap := wt.Must(source.New(source.URI(workspace.FileURI(selected)), 1, text))
	analyzer, checked, skipped := new(analysis.CompatibilityAnalyzer), analysis.Result{Incomplete: true}, workspace.IsHelmTemplate(catalog.Input.Root, selected, snap)
	wt.DoIf(!skipped, func() { checked = wt.Must(analyzer.Analyze(ctx, snap)) })
	identity := M{"source": "disk", "uri": string(snap.URI()), "sha256": wt.SHA256Hex([]byte(text)), "configHash": selection.ConfigHash, "configSource": "disk-or-defaults", "targetVersion": selection.Version, "targetSource": selection.Source}
	rep, comp, _, e := analyzer.Explain(ctx, checked, selection.Version, catalog.Input.Root, selection.Scope, identity, skipped, wt.Pick[io.Writer](os.Getenv("ARGOCD_LS_TRACE") == "1", errOut, nil))
	wt.Chk(e)
	wt.Chk(json.NewEncoder(out).Encode(rep))
	return wt.Pick(comp, 0, 2)
}
func renderCheckContext(parent context.Context, args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("render-check", flag.ContinueOnError)
	root, scope, target, chart := fs.String("root", ".", ""), fs.String("scope", "", ""), fs.String("target-version", "", ""), fs.String("chart", "", "")
	file, profile, helm, output := fs.String("file", "", ""), fs.String("profile", "", ""), fs.String("helm-binary", "", ""), fs.String("output", "", "")
	format, warnErr := fs.String("format", "human", ""), fs.Bool("warnings-as-errors", false, "")
	release, namespace, kube := fs.String("release-name", "argo-ls", ""), fs.String("namespace", "default", ""), fs.String("kube-version", "1.31.0", "")
	apis, values := stringFlags{}, stringFlags{}
	fs.Var(&apis, "api-version", "")
	fs.Var(&values, "values", "")
	if !parseFlags(fs, args, errOut) || (*format != "json" && *format != "human") {
		wt.DoIf(*format != "json" && *format != "human", func() { fmt.Fprintln(errOut, "format must be json or human") })
		return 2
	}
	explicitRoot, conflicting := false, ""
	fs.Visit(func(f *flag.Flag) {
		wt.Set(&explicitRoot, f.Name == "root", true)
		wt.Set(&conflicting, slices.Contains([]string{"chart", "values", "release-name", "namespace", "kube-version", "api-version"}, f.Name), f.Name)
	})
	if *profile != "" && conflicting != "" {
		fmt.Fprintf(errOut, "--profile cannot be combined with render parameter override --%s\n", conflicting)
		return 2
	}
	ctx, cleanup := withCommandTimeout(parent, 30*time.Second)
	defer cleanup()
	rep, exit := report{}, 0
	if err := func() (err error) {
		defer wt.Catch(&err)
		if *profile == "" && *chart == "" {
			start := cmp.Or(*file, ".")
			if !explicitRoot {
				abs := wt.Must(filepath.Abs(start))
				*root, *file = wt.Must(workspace.FindChart(filepath.VolumeName(abs)+string(filepath.Separator), abs)), wt.Pick(*file != "", abs, "")
				start = cmp.Or(*file, ".")
			}
			*chart = wt.Must(workspace.FindChart(*root, start))
		}
		req := wt.Must(workspace.ResolveRenderRequest(ctx, workspace.RenderOptions{Root: *root, Scope: *scope, File: *file, Chart: *chart, Profile: *profile, Target: *target, ReleaseName: *release, Namespace: *namespace, KubeVersion: *kube, Values: values, APIVersions: apis}))
		rep, exit, err = executeRender(ctx, req, *helm, *output, *warnErr)
		return err
	}(); err != nil {
		if ctx.Err() == nil {
			fmt.Fprintln(errOut, err)
			return 2
		}
		failRep, ex := renderFailureReport(ctx, err, nil, "filesystem")
		return writeReport(failRep, *format, out, errOut, ex)
	}
	if genOut, _ := rep.Renderer["output"].(string); *format == "human" && genOut != "" {
		if _, err := fmt.Fprintf(out, "Helm %s generated %s; analysisComplete=%v\n", rep.Renderer["version"], genOut, rep.AnalysisComplete); err != nil {
			fmt.Fprintln(errOut, err)
			return wt.Pick(exit == 3, 3, 2)
		}
	}
	return writeReport(rep, *format, out, errOut, exit)
}
func renderFailureReport(ctx context.Context, commandErr error, renderer M, inputSource string) (report, int) {
	exit, reason := wt.Pick(ctx.Err() != nil, 3, 2), wt.Pick(ctx.Err() != nil, wt.Pick(ctx.Err() == context.DeadlineExceeded, "RENDER_DEADLINE_EXCEEDED", "RENDER_CANCELLED"), "RENDER_FAILED")
	r := newReport(inputSource, []string{"rendered-analysis"}, cfgErr{reason, commandErr.Error()})
	r.Renderer = renderer
	return r, exit
}
func executeRender(ctx context.Context, request workspace.RenderRequest, helm, output string, warningsAsErrors bool) (rep report, exit int, err error) {
	exit = 2
	defer wt.Catch(&err)
	wt.Must(workspace.Load(ctx, request.Root, request.Target.Scope, request.File, request.Options.Target))
	wt.Chk(request.Revalidate(ctx))
	if output == "" {
		_, e := renderOutputPath(filepath.Join(wt.Must(os.UserCacheDir()), "argocd-ls", "render"), request.Chart)
		wt.Reqf(e == nil, "default render cache placement: %v", e)
	} else {
		output = wt.Must(renderOutputPath(output, request.Chart))
		wt.Chk(renderOutputInputs(output, request))
	}
	if helm == "" {
		found, e := exec.LookPath("helm")
		wt.Reqf(e == nil, "Helm is unavailable on PATH: %v", e)
		helm = found
	}
	wt.Reqf(filepath.IsAbs(helm), "helm binary must be an explicit absolute path")
	temp := wt.Must(os.MkdirTemp("", "argocd-helm-environment-"))
	defer os.RemoveAll(temp)
	env := append(os.Environ(), "HELM_CACHE_HOME="+filepath.Join(temp, "cache"), "HELM_CONFIG_HOME="+filepath.Join(temp, "config"), "HELM_DATA_HOME="+filepath.Join(temp, "data"))
	run := func(arguments []string) ([]byte, []byte, int, error) {
		cmdCtx, stop := context.WithCancel(ctx)
		defer stop()
		cmd := exec.CommandContext(cmdCtx, helm, arguments...)
		cmd.Env, cmd.WaitDelay = env, 500*time.Millisecond
		resume, cleanup, e := prepareCommand(cmd)
		if e != nil {
			return nil, nil, -1, e
		}
		var once sync.Once
		terminate := func() error { var ce error; once.Do(func() { ce = cleanup() }); return ce }
		defer terminate()
		cmd.Cancel = terminate
		budget := &outputBudget{remaining: 10 << 20, cancel: stop}
		stdout, stderr := boundedOutput{budget: budget}, boundedOutput{budget: budget}
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if e = cmd.Start(); e == nil {
			e = resume()
			wt.DoIf(e != nil, func() { _ = cmd.Process.Kill() })
			e = cmp.Or(e, cmd.Wait())
		}
		code := -1
		wt.DoIf(cmd.ProcessState != nil, func() { code = cmd.ProcessState.ExitCode() })
		wt.DoIf(budget.exceeded, func() { e = fmt.Errorf("Helm output exceeds 10 MiB") })
		return stdout.buffer.Bytes(), stderr.buffer.Bytes(), code, e
	}
	valSingle := ""
	wt.DoIf(len(request.ValuesFiles) == 1, func() { valSingle = request.ValuesFiles[0].Path })
	info := M{"output": "", "directory": "", "profile": request.Profile, "valuesFiles": request.ValuesFiles, "input": &request, "binary": helm, "binarySHA256": "", "version": "", "command": []string(nil), "releaseName": request.ReleaseName, "namespace": request.Namespace, "kubeVersion": request.KubeVersion, "apiVersions": request.APIVersions, "chart": request.Chart, "values": valSingle, "stdout": "", "stderr": "", "exit": -1}
	failRep := func(e error) { rep, exit = renderFailureReport(ctx, e, info, "helm-generated") }
	stopFail := func(e error) {
		if e != nil {
			failRep(e)
			wt.StopIf(true)
		}
	}
	verArgs := []string{"version", "--short"}
	binHash, hErr := rendererHash(ctx, helm)
	wt.SetIf(hErr != nil, info, "command", any(append([]string{helm}, verArgs...)))
	stopFail(hErr)
	info["binarySHA256"] = binHash
	verBytes, verStderr, verCode, runErr := run(verArgs)
	wt.DoIf(runErr != nil, func() {
		info["command"], info["stdout"], info["stderr"], info["exit"] = append([]string{helm}, verArgs...), string(verBytes), string(verStderr), verCode
	})
	stopFail(runErr)
	ver := strings.TrimSpace(string(verBytes))
	info["version"] = ver
	wt.Reqf(strings.HasPrefix(ver, "v3.") || strings.HasPrefix(ver, "v4."), "Helm 3 or 4 is required; found %s", ver)
	wt.Chk(request.Revalidate(ctx))
	curHash, hErr := rendererHash(ctx, helm)
	wt.Reqf(hErr == nil && curHash == binHash, "Helm executable changed before rendering")
	command := []string{"template", request.ReleaseName, request.Chart, "--namespace", request.Namespace, "--kube-version", request.KubeVersion, "--include-crds"}
	wt.Each(request.ValuesFiles, func(v workspace.RenderFileIdentity) { command = append(command, "--values", v.Path) })
	wt.Each(request.APIVersions, func(a string) { command = append(command, "--api-versions", a) })
	store, custom := (*rendercache.Store)(nil), (*customRenderOutput)(nil)
	if output == "" {
		store = wt.Must(rendercache.Create())
		defer store.Close()
		output = store.Directory
		_, e := renderOutputPath(output, request.Chart)
		wt.Reqf(e == nil, "default render cache placement changed: %v", e)
	} else {
		custom = wt.Must(openCustomRenderOutput(output, request.Chart))
		defer custom.root.Close()
	}
	info["directory"] = output
	write := func(name string, data []byte) error {
		return wt.Pick(store != nil, func() error { return store.Write(name, data) }, func() error { return custom.write(name, data) })()
	}
	persist := func(r report) error {
		data, e := json.MarshalIndent(r, "", "  ")
		return cmp.Or(write("helm.stdout", []byte(info["stdout"].(string))), write("helm.stderr", []byte(info["stderr"].(string))), e, write("report.json", append(data, '\n')))
	}
	seal := func() error {
		return wt.Pick(store != nil, func() error { return store.Seal() }, func() error { return custom.check() })()
	}
	artifactFail := func(e error) { wt.DoIf(e != nil, func() { stopFail(fmt.Errorf("retain render evidence: %w", e)) }) }
	checkUnchanged := func(msg string) error {
		if e := cmp.Or(ctx.Err(), request.Revalidate(ctx)); e != nil {
			return e
		}
		cur, e := rendererHash(ctx, helm)
		return wt.Pick(e != nil || cur != binHash, fmt.Errorf("%s", msg), nil)
	}
	rendered, stderr, code, renderErr := run(command)
	info["command"], info["stdout"], info["stderr"], info["exit"] = append([]string{helm}, command...), string(rendered), string(stderr), code
	wt.DoIf(renderErr == nil, func() { renderErr = checkUnchanged("Helm executable changed while rendering") })
	if renderErr != nil {
		failRep(renderErr)
		artifactFail(cmp.Or(persist(rep), seal()))
		return rep, exit, nil
	}
	genOut := filepath.Join(output, "generated.yaml")
	info["output"] = genOut
	e := write("generated.yaml", rendered)
	wt.SetIf(e != nil, info, "output", any(""))
	stopFail(e)
	rep, exit = checkReportContextWithOptions(ctx, output, "", genOut, request.Target.Version, warningsAsErrors, Options{})
	rep.Renderer, rep.InputSource = info, "helm-generated"
	wt.Call1(ctx.Err() != nil, failRep, ctx.Err())
	artifactFail(persist(rep))
	if finalErr := checkUnchanged("Helm executable changed before render publication"); finalErr != nil {
		failRep(finalErr)
		artifactFail(persist(rep))
	}
	artifactFail(seal())
	return rep, exit, nil
}
func renderOutputPath(output, chart string) (resolved string, err error) {
	defer wt.Catch(&err)
	ancestor, suffix := wt.Must(filepath.Abs(output)), []string{}
	for _, e := os.Lstat(ancestor); e != nil; _, e = os.Lstat(ancestor) {
		wt.ChkIf(!os.IsNotExist(e), e)
		parent := filepath.Dir(ancestor)
		wt.Reqf(parent != ancestor, "output has no existing parent")
		suffix, ancestor = append(suffix, filepath.Base(ancestor)), parent
	}
	resolved = wt.Must(filepath.EvalSymlinks(ancestor))
	for i := len(suffix) - 1; i >= 0; i-- {
		resolved = filepath.Join(resolved, suffix[i])
	}
	rel, e := filepath.Rel(chart, resolved)
	wt.Reqf(e == nil && (rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))), "render output must be outside the source chart")
	return resolved, nil
}
func renderOutputInputs(output string, request workspace.RenderRequest) (err error) {
	defer wt.Catch(&err)
	for _, name := range []string{"generated.yaml", "helm.stdout", "helm.stderr", "report.json"} {
		p := filepath.Join(output, name)
		info, e := os.Lstat(p)
		wt.ChkIf(!os.IsNotExist(e), e)
		wt.Reqf(info == nil || (info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0), "render output must be a regular file: %s", name)
		for _, in := range request.Inputs {
			wt.Reqf(p != in.Path, "render output would overwrite a selected input: %s", name)
			other, _ := os.Stat(in.Path)
			wt.Reqf(info == nil || other == nil || !os.SameFile(info, other), "render output aliases a selected input: %s", name)
		}
	}
	return nil
}
func rendererHash(ctx context.Context, path string) (sum string, err error) {
	defer wt.Catch(&err)
	wt.Chk(ctx.Err())
	wt.Reqf(wt.Must(os.Stat(path)).Mode().IsRegular(), "renderer must be a regular file: %s", path)
	f := wt.Must(os.Open(path))
	defer f.Close()
	wt.Reqf(wt.Must(f.Stat()).Mode().IsRegular(), "renderer must be a regular file: %s", path)
	hash, buf := sha256.New(), make([]byte, 32*1024)
	for n, e := 0, error(nil); e != io.EOF; {
		wt.Chk(ctx.Err())
		n, e = f.Read(buf)
		wt.Chk(cmp.Or(ctx.Err(), wt.Pick[error](e == io.EOF, nil, e)))
		_, _ = hash.Write(buf[:n])
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
func openCustomRenderOutput(path, chart string) (out *customRenderOutput, err error) {
	defer func() { wt.DoIf(err != nil && out != nil && out.root != nil, func() { out.root.Close(); out = nil }) }()
	defer wt.Catch(&err)
	wt.Chk(os.MkdirAll(path, 0755))
	before := wt.Must(os.Lstat(path))
	wt.Reqf(before.IsDir() && before.Mode()&os.ModeSymlink == 0, "custom render output must be a directory, not a symlink")
	out = &customRenderOutput{path, chart, wt.Must(os.OpenRoot(path)), before}
	f := wt.Must(out.root.Open("."))
	defer f.Close()
	wt.Reqf(os.SameFile(before, wt.Must(f.Stat())), "custom render output changed while opening")
	wt.Chk(out.check())
	return out, nil
}
func (o *customRenderOutput) check() (err error) {
	defer wt.Catch(&err)
	cur, e := os.Lstat(o.path)
	wt.Reqf(e == nil && cur.IsDir() && cur.Mode()&os.ModeSymlink == 0 && os.SameFile(o.identity, cur), "custom render output directory changed; select a fresh output directory")
	canonical, e := renderOutputPath(o.path, o.chart)
	wt.Reqf(e == nil && canonical == o.path, "custom render output placement changed")
	return nil
}
func (o *customRenderOutput) write(name string, data []byte) (err error) {
	defer wt.Catch(&err)
	wt.Reqf(filepath.Base(name) == name, "invalid render artifact name")
	wt.Chk(o.check())
	before, e := o.root.Lstat(name)
	wt.ChkIf(!os.IsNotExist(e), e)
	wt.Reqf(before == nil || (before.Mode().IsRegular() && before.Mode()&os.ModeSymlink == 0), "render output must be a regular file: %s", name)
	nonce := [16]byte{}
	wt.Must(rand.Read(nonce[:]))
	tmp, mode := ".argocd-render-write-"+hex.EncodeToString(nonce[:]), os.FileMode(0644)
	wt.DoIf(before != nil, func() { mode = before.Mode().Perm() })
	f := wt.Must(o.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode))
	defer o.root.Remove(tmp)
	_, writeErr := f.Write(data)
	wt.Chk(cmp.Or(writeErr, f.Close(), o.check()))
	after, e := o.root.Lstat(name)
	wt.Reqf(before != nil || os.IsNotExist(e), "render output appeared during write: %s", name)
	wt.Reqf(before == nil || (e == nil && after.Mode().IsRegular() && after.Mode()&os.ModeSymlink == 0 && os.SameFile(before, after)), "render output changed during write: %s", name)
	return o.root.Rename(tmp, name)
}
