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
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/rendercache"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

type (
	renderCacheRemovedResponse struct {
		Removed string `json:"removed"`
	}
	renderCacheListResponse struct {
		Entries []rendercache.Entry `json:"entries"`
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
		lockInfo    os.FileInfo
	}
)

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	b.budget.mu.Lock()
	defer b.budget.mu.Unlock()
	if len(p) > b.budget.remaining {
		b.budget.exceeded = true
		p = p[:b.budget.remaining]
		b.budget.cancel()
	}
	b.budget.remaining -= len(p)
	_, _ = b.buffer.Write(p)
	return n, nil
}

func runRenderCache(args []string, out, errOut io.Writer) int {
	fs := newFlagSet("render-cache", "List or remove retained Helm render-check evidence directories.")
	remove := fs.String("remove", "", "Path of a cached render-check directory to delete.")
	switch parseFlags(fs, args, out, errOut) {
	case flagHelp:
		return 0
	case flagError:
		return 2
	}
	if *remove != "" {
		if err := rendercache.Remove(*remove); err != nil {
			return exitErr(err, errOut, nil)
		}
		return writeJSON(out, errOut, renderCacheRemovedResponse{Removed: *remove})
	}
	entries, err := rendercache.List()
	if err != nil {
		return exitErr(err, errOut, nil)
	}
	return writeJSON(out, errOut, renderCacheListResponse{Entries: entries})
}

func renderCheckContext(parent context.Context, args []string, out, errOut io.Writer) int {
	fs := newFlagSet("render-check", "Render a Helm chart locally and validate the generated Argo CD YAML.")
	root := fs.String("root", ".", "Workspace root directory.")
	scope := fs.String("scope", "", "Named scope from .argocd-ls.yaml to evaluate.")
	target := fs.String("target-version", "", "Override Argo CD target version (e.g. auto, 2.14.11, 3.3.6).")
	chart := fs.String("chart", "", "Helm chart directory to render.")
	file := fs.String("file", "", "File inside a Helm chart used to locate Chart.yaml.")
	profile := fs.String("profile", "", "Named render profile from schemaVersion: 2 .argocd-ls.yaml.")
	helm := fs.String("helm-binary", "", "Explicit absolute path to the helm executable.")
	output := fs.String("output", "", "Custom output directory outside the chart for retained render artifacts.")
	format := fs.String("format", "human", "Output format: human or json.")
	warnErr := fs.Bool("warnings-as-errors", false, "Exit with code 1 when warning diagnostics are present.")
	release := fs.String("release-name", "argo-ls", "Helm release name passed to 'helm template'.")
	namespace := fs.String("namespace", "default", "Kubernetes namespace passed to 'helm template'.")
	kube := fs.String("kube-version", "1.31.0", "Kubernetes version passed to 'helm template'.")
	apis, values := stringFlags{}, stringFlags{}
	fs.Var(&apis, "api-version", "Additional Kubernetes API version passed to 'helm template' (repeatable).")
	fs.Var(&values, "values", "Values YAML file passed to 'helm template' (repeatable).")

	switch parseFlags(fs, args, out, errOut) {
	case flagHelp:
		return 0
	case flagError:
		return 2
	}
	if *format != "json" && *format != "human" {
		fmt.Fprintln(errOut, "format must be json or human")
		return 2
	}
	explicitRoot, conflicting := false, ""
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "root" {
			explicitRoot = true
		}
		if slices.Contains([]string{"chart", "values", "release-name", "namespace", "kube-version", "api-version"}, f.Name) {
			conflicting = f.Name
		}
	})
	if *profile != "" && conflicting != "" {
		fmt.Fprintf(errOut, "--profile cannot be combined with render parameter override --%s\n", conflicting)
		return 2
	}
	ctx, cleanup := withCommandTimeout(parent, 30*time.Second)
	defer cleanup()

	rep, exit, err := runRenderCheckWorkflow(ctx, renderCheckInput{
		root:             *root,
		explicitRoot:     explicitRoot,
		scope:            *scope,
		file:             *file,
		chart:            *chart,
		profile:          *profile,
		target:           *target,
		release:          *release,
		namespace:        *namespace,
		kube:             *kube,
		values:           values,
		apis:             apis,
		helm:             *helm,
		output:           *output,
		warningsAsErrors: *warnErr,
	})
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintln(errOut, err)
			return 2
		}
		failRep, ex := renderFailureReport(ctx, err, nil, "filesystem")
		return writeReport(failRep, *format, out, errOut, ex)
	}
	if *format == "human" && rep.Renderer != nil && rep.Renderer.Output != "" {
		if _, err := fmt.Fprintf(out, "Helm %s generated %s; analysisComplete=%v\n", rep.Renderer.Version, rep.Renderer.Output, rep.AnalysisComplete); err != nil {
			fmt.Fprintln(errOut, err)
			if exit == 3 {
				return 3
			}
			return 2
		}
	}
	return writeReport(rep, *format, out, errOut, exit)
}

type renderCheckInput struct {
	root             string
	explicitRoot     bool
	scope            string
	file             string
	chart            string
	profile          string
	target           string
	release          string
	namespace        string
	kube             string
	values           []string
	apis             []string
	helm             string
	output           string
	warningsAsErrors bool
}

func runRenderCheckWorkflow(ctx context.Context, in renderCheckInput) (report, int, error) {
	if in.profile == "" && in.chart == "" {
		start := cmp.Or(in.file, ".")
		if !in.explicitRoot {
			abs, err := filepath.Abs(start)
			if err != nil {
				return report{}, 2, err
			}
			foundRoot, err := workspace.FindChart(filepath.VolumeName(abs)+string(filepath.Separator), abs)
			if err != nil {
				return report{}, 2, err
			}
			in.root = foundRoot
			if in.file != "" {
				in.file = abs
			}
			start = cmp.Or(in.file, ".")
		}
		foundChart, err := workspace.FindChart(in.root, start)
		if err != nil {
			return report{}, 2, err
		}
		in.chart = foundChart
	}
	req, err := workspace.ResolveRenderRequest(ctx, workspace.RenderOptions{
		Root:        in.root,
		Scope:       in.scope,
		File:        in.file,
		Chart:       in.chart,
		Profile:     in.profile,
		Target:      in.target,
		ReleaseName: in.release,
		Namespace:   in.namespace,
		KubeVersion: in.kube,
		Values:      in.values,
		APIVersions: in.apis,
	})
	if err != nil {
		return report{}, 2, err
	}
	return executeRender(ctx, req, in.helm, in.output, in.warningsAsErrors)
}

func renderFailureReport(ctx context.Context, commandErr error, renderer *rendererInfo, inputSource string) (report, int) {
	exit := 2
	reason := "RENDER_FAILED"
	if ctx.Err() != nil {
		exit = 3
		if ctx.Err() == context.DeadlineExceeded {
			reason = "RENDER_DEADLINE_EXCEEDED"
		} else {
			reason = "RENDER_CANCELLED"
		}
	}
	r := newReport(inputSource, []string{"rendered-analysis"}, cfgErr{Code: reason, Message: commandErr.Error()})
	r.Renderer = renderer
	return r, exit
}

func executeRender(ctx context.Context, request workspace.RenderRequest, helm, output string, warningsAsErrors bool) (report, int, error) {
	if _, err := workspace.Load(ctx, request.Root, request.Target.Scope, request.File, request.Options.Target); err != nil {
		return report{}, 2, err
	}
	if err := request.Revalidate(ctx); err != nil {
		return report{}, 2, err
	}
	if output == "" {
		cacheBase, err := os.UserCacheDir()
		if err != nil {
			return report{}, 2, err
		}
		if _, err := renderOutputPath(filepath.Join(cacheBase, "argocd-ls", "render"), request.Chart); err != nil {
			return report{}, 2, fmt.Errorf("default render cache placement: %v", err)
		}
	} else {
		resolved, err := renderOutputPath(output, request.Chart)
		if err != nil {
			return report{}, 2, err
		}
		output = resolved
		if err := renderOutputInputs(output, request); err != nil {
			return report{}, 2, err
		}
	}
	if helm == "" {
		found, err := exec.LookPath("helm")
		if err != nil {
			return report{}, 2, fmt.Errorf("Helm is unavailable on PATH: %v", err)
		}
		helm = found
	}
	if !filepath.IsAbs(helm) {
		return report{}, 2, fmt.Errorf("helm binary must be an explicit absolute path")
	}
	temp, err := os.MkdirTemp("", "argocd-helm-environment-")
	if err != nil {
		return report{}, 2, err
	}
	defer os.RemoveAll(temp)
	env := append(os.Environ(),
		"HELM_CACHE_HOME="+filepath.Join(temp, "cache"),
		"HELM_CONFIG_HOME="+filepath.Join(temp, "config"),
		"HELM_DATA_HOME="+filepath.Join(temp, "data"),
	)
	run := func(arguments []string) ([]byte, []byte, int, error) {
		cmdCtx, stop := context.WithCancel(ctx)
		defer stop()
		cmd := exec.CommandContext(cmdCtx, helm, arguments...)
		cmd.Env = env
		cmd.WaitDelay = 500 * time.Millisecond
		resume, cleanup, e := prepareCommand(cmd)
		if e != nil {
			return nil, nil, -1, e
		}
		var once sync.Once
		terminate := func() error {
			var ce error
			once.Do(func() { ce = cleanup() })
			return ce
		}
		defer terminate()
		cmd.Cancel = terminate
		budget := &outputBudget{remaining: 10 << 20, cancel: stop}
		stdout := boundedOutput{budget: budget}
		stderr := boundedOutput{budget: budget}
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if e = cmd.Start(); e == nil {
			e = resume()
			if e != nil {
				_ = cmd.Process.Kill()
			}
			e = cmp.Or(e, cmd.Wait())
		}
		code := -1
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		if budget.exceeded {
			e = fmt.Errorf("Helm output exceeds 10 MiB")
		}
		return stdout.buffer.Bytes(), stderr.buffer.Bytes(), code, e
	}

	valSingle := ""
	if len(request.ValuesFiles) == 1 {
		valSingle = request.ValuesFiles[0].Path
	}
	info := &rendererInfo{
		Profile:     request.Profile,
		ValuesFiles: request.ValuesFiles,
		Input:       &request,
		Binary:      helm,
		ReleaseName: request.ReleaseName,
		Namespace:   request.Namespace,
		KubeVersion: request.KubeVersion,
		APIVersions: request.APIVersions,
		Chart:       request.Chart,
		Values:      valSingle,
		Exit:        -1,
	}
	fail := func(e error) (report, int, error) {
		rep, exit := renderFailureReport(ctx, e, info, "helm-generated")
		return rep, exit, nil
	}

	verArgs := []string{"version", "--short"}
	binHash, hErr := rendererHash(ctx, helm)
	if hErr != nil {
		info.Command = append([]string{helm}, verArgs...)
		return fail(hErr)
	}
	info.BinarySHA256 = binHash
	verBytes, verStderr, verCode, runErr := run(verArgs)
	if runErr != nil {
		info.Command = append([]string{helm}, verArgs...)
		info.Stdout = string(verBytes)
		info.Stderr = string(verStderr)
		info.Exit = verCode
		return fail(runErr)
	}
	ver := strings.TrimSpace(string(verBytes))
	info.Version = ver
	if !strings.HasPrefix(ver, "v3.") && !strings.HasPrefix(ver, "v4.") {
		return report{}, 2, fmt.Errorf("Helm 3 or 4 is required; found %s", ver)
	}
	if err := request.Revalidate(ctx); err != nil {
		return report{}, 2, err
	}
	curHash, hErr := rendererHash(ctx, helm)
	if hErr != nil || curHash != binHash {
		return report{}, 2, fmt.Errorf("Helm executable changed before rendering")
	}

	command := []string{
		"template", request.ReleaseName, request.Chart,
		"--namespace", request.Namespace,
		"--kube-version", request.KubeVersion,
		"--include-crds",
	}
	for _, v := range request.ValuesFiles {
		command = append(command, "--values", v.Path)
	}
	for _, a := range request.APIVersions {
		command = append(command, "--api-versions", a)
	}

	var store *rendercache.Store
	var custom *customRenderOutput
	sealed := false
	if output == "" {
		s, err := rendercache.Create()
		if err != nil {
			return report{}, 2, err
		}
		store = s
		defer func() {
			if sealed {
				_ = store.Close()
			} else {
				_ = store.Abort()
			}
		}()
		output = store.Directory
		if _, err := renderOutputPath(output, request.Chart); err != nil {
			return report{}, 2, fmt.Errorf("default render cache placement changed: %v", err)
		}
	} else {
		c, err := openCustomRenderOutput(output, request.Chart)
		if err != nil {
			return report{}, 2, err
		}
		custom = c
		defer func() { _ = custom.close() }()
	}
	info.Directory = output

	write := func(name string, data []byte) error {
		if store != nil {
			return store.Write(name, data)
		}
		return custom.write(name, data)
	}
	persist := func(r report) error {
		data, e := json.MarshalIndent(r, "", "  ")
		return cmp.Or(
			write("helm.stdout", []byte(info.Stdout)),
			write("helm.stderr", []byte(info.Stderr)),
			e,
			write("report.json", append(data, '\n')),
		)
	}
	seal := func() error {
		if store != nil {
			if err := store.Seal(); err != nil {
				return err
			}
			sealed = true
			return nil
		}
		return custom.check()
	}
	checkUnchanged := func(msg string) error {
		if e := cmp.Or(ctx.Err(), request.Revalidate(ctx)); e != nil {
			return e
		}
		cur, e := rendererHash(ctx, helm)
		if e != nil || cur != binHash {
			return fmt.Errorf("%s", msg)
		}
		return nil
	}

	rendered, stderr, code, renderErr := run(command)
	info.Command = append([]string{helm}, command...)
	info.Stdout = string(rendered)
	info.Stderr = string(stderr)
	info.Exit = code
	if renderErr == nil {
		renderErr = checkUnchanged("Helm executable changed while rendering")
	}
	if renderErr != nil {
		rep, exit := renderFailureReport(ctx, renderErr, info, "helm-generated")
		if e := cmp.Or(persist(rep), seal()); e != nil {
			return fail(fmt.Errorf("retain render evidence: %w", e))
		}
		return rep, exit, nil
	}

	genOut := filepath.Join(output, "generated.yaml")
	info.Output = genOut
	if e := write("generated.yaml", rendered); e != nil {
		info.Output = ""
		return fail(e)
	}
	var rep report
	var exit int
	if len(rendered) > workspace.MaxFileText {
		rep, exit = renderFailureReport(ctx, fmt.Errorf("file exceeds input budget: %s", genOut), info, "helm-generated")
	} else {
		resolvedGenOut, resErr := filepath.EvalSymlinks(genOut)
		if resErr != nil {
			resolvedGenOut = genOut
		}
		snap, snapErr := source.New(source.URI(workspace.FileURI(resolvedGenOut)), 1, string(rendered))
		if snapErr != nil {
			rep, exit = renderFailureReport(ctx, snapErr, info, "helm-generated")
		} else {
			rep, exit = checkReportContextWithBuffers(ctx, output, "", genOut, request.Target.Version, warningsAsErrors, Options{}, map[string]source.Snapshot{resolvedGenOut: snap})
		}
	}
	rep.Renderer = info
	rep.InputSource = "helm-generated"
	if ctx.Err() != nil {
		rep, exit = renderFailureReport(ctx, ctx.Err(), info, "helm-generated")
	}
	finalErr := checkUnchanged("Helm executable changed before render publication")
	if finalErr == nil && custom != nil {
		finalErr = custom.verifyArtifact("generated.yaml", rendered)
	}
	if finalErr != nil {
		rep, exit = renderFailureReport(ctx, finalErr, info, "helm-generated")
	}
	if e := persist(rep); e != nil {
		return fail(fmt.Errorf("retain render evidence: %w", e))
	}
	if finalErr == nil {
		postErr := checkUnchanged("Helm executable changed before render publication")
		if postErr == nil && custom != nil {
			postErr = custom.verifyArtifact("generated.yaml", rendered)
		}
		if postErr != nil {
			rep, exit = renderFailureReport(ctx, postErr, info, "helm-generated")
			if e := persist(rep); e != nil {
				return fail(fmt.Errorf("retain render evidence: %w", e))
			}
		}
	}
	if e := seal(); e != nil {
		return fail(fmt.Errorf("retain render evidence: %w", e))
	}
	return rep, exit, nil
}

func renderOutputPath(output, chart string) (string, error) {
	ancestor, err := filepath.Abs(output)
	if err != nil {
		return "", err
	}
	var suffix []string
	for _, e := os.Lstat(ancestor); e != nil; _, e = os.Lstat(ancestor) {
		if !os.IsNotExist(e) {
			return "", e
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", fmt.Errorf("output has no existing parent")
		}
		suffix = append(suffix, filepath.Base(ancestor))
		ancestor = parent
	}
	resolved, err := filepath.EvalSymlinks(ancestor)
	if err != nil {
		return "", err
	}
	for i := len(suffix) - 1; i >= 0; i-- {
		resolved = filepath.Join(resolved, suffix[i])
	}
	rel, err := filepath.Rel(chart, resolved)
	if err != nil || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
		return "", fmt.Errorf("render output must be outside the source chart")
	}
	return resolved, nil
}

func renderOutputInputs(output string, request workspace.RenderRequest) error {
	for _, name := range []string{"generated.yaml", "helm.stdout", "helm.stderr", "report.json"} {
		p := filepath.Join(output, name)
		info, err := os.Lstat(p)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if info != nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
			return fmt.Errorf("render output must be a regular file: %s", name)
		}
		for _, in := range request.Inputs {
			if p == in.Path {
				return fmt.Errorf("render output would overwrite a selected input: %s", name)
			}
			other, _ := os.Stat(in.Path)
			if info != nil && other != nil && os.SameFile(info, other) {
				return fmt.Errorf("render output aliases a selected input: %s", name)
			}
		}
	}
	return nil
}

func rendererHash(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("renderer must be a regular file: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fst, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fst.Mode().IsRegular() {
		return "", fmt.Errorf("renderer must be a regular file: %s", path)
	}
	hash := sha256.New()
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := f.Read(buf)
		if err != nil && err != io.EOF {
			return "", cmp.Or(ctx.Err(), err)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		_, _ = hash.Write(buf[:n])
		if err == io.EOF {
			break
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

const customRenderLockName = ".argocd-render.lock"

func openCustomRenderOutput(path, chart string) (*customRenderOutput, error) {
	if err := os.MkdirAll(path, 0755); err != nil {
		return nil, err
	}
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("custom render output must be a directory, not a symlink")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	out := &customRenderOutput{path: path, chart: chart, root: root, identity: before}
	f, err := out.root.Open(".")
	if err != nil {
		out.root.Close()
		return nil, err
	}
	st, err := f.Stat()
	_ = f.Close()
	if err != nil {
		out.root.Close()
		return nil, err
	}
	if !os.SameFile(before, st) {
		out.root.Close()
		return nil, fmt.Errorf("custom render output changed while opening")
	}
	if err := out.check(); err != nil {
		out.root.Close()
		return nil, err
	}
	lf, err := out.root.OpenFile(customRenderLockName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		out.root.Close()
		if errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("custom render output directory is already in use by another render-check run; select a distinct output directory")
		}
		return nil, err
	}
	lockInfo, statErr := lf.Stat()
	closeErr := lf.Close()
	if statErr != nil || closeErr != nil {
		_ = out.root.Remove(customRenderLockName)
		out.root.Close()
		return nil, cmp.Or(statErr, closeErr)
	}
	out.lockInfo = lockInfo
	return out, nil
}

func (o *customRenderOutput) close() error {
	if o == nil || o.root == nil {
		return nil
	}
	if o.lockInfo != nil {
		// POSIX unlinkat has no atomic unlink-if-same-inode primitive, so a same-UID
		// adversary swapping the lock entry between Lstat and Remove is an irreducible
		// kernel TOCTOU boundary (modeled explicitly in formal/tla/RenderWorkflow.tla).
		if cur, err := o.root.Lstat(customRenderLockName); err == nil && cur.Mode().IsRegular() && cur.Mode()&os.ModeSymlink == 0 && os.SameFile(o.lockInfo, cur) {
			_ = o.root.Remove(customRenderLockName)
		}
		o.lockInfo = nil
	}
	return o.root.Close()
}

func (o *customRenderOutput) check() error {
	cur, err := os.Lstat(o.path)
	if err != nil || !cur.IsDir() || cur.Mode()&os.ModeSymlink != 0 || !os.SameFile(o.identity, cur) {
		return fmt.Errorf("custom render output directory changed; select a fresh output directory")
	}
	canonical, err := renderOutputPath(o.path, o.chart)
	if err != nil || canonical != o.path {
		return fmt.Errorf("custom render output placement changed")
	}
	if o.lockInfo != nil {
		lcur, lerr := o.root.Lstat(customRenderLockName)
		if lerr != nil || !lcur.Mode().IsRegular() || lcur.Mode()&os.ModeSymlink != 0 || !os.SameFile(o.lockInfo, lcur) {
			return fmt.Errorf("custom render output lock changed during run")
		}
	}
	return nil
}

func (o *customRenderOutput) verifyArtifact(name string, expected []byte) error {
	if err := o.check(); err != nil {
		return err
	}
	info, err := o.root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("render artifact changed or is not a regular file: %s", name)
	}
	f, err := o.root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return fmt.Errorf("render artifact changed while verifying: %s", name)
	}
	got, err := io.ReadAll(io.LimitReader(f, int64(len(expected))+1))
	if err != nil {
		return err
	}
	if !bytes.Equal(got, expected) {
		return fmt.Errorf("render artifact content changed before publication: %s", name)
	}
	return nil
}

func (o *customRenderOutput) write(name string, data []byte) error {
	if filepath.Base(name) != name || name == customRenderLockName {
		return fmt.Errorf("invalid render artifact name")
	}
	if err := o.check(); err != nil {
		return err
	}
	before, err := o.root.Lstat(name)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if before != nil && (!before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0) {
		return fmt.Errorf("render output must be a regular file: %s", name)
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmp := ".argocd-render-write-" + hex.EncodeToString(nonce[:])
	mode := os.FileMode(0644)
	if before != nil {
		mode = before.Mode().Perm()
	}
	f, err := o.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer o.root.Remove(tmp)
	_, writeErr := f.Write(data)
	if err := cmp.Or(writeErr, f.Close(), o.check()); err != nil {
		return err
	}
	if before == nil {
		if err := o.root.Link(tmp, name); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("render output appeared during write: %s", name)
			}
			return err
		}
		return o.verifyArtifact(name, data)
	}
	// Overwriting an existing file uses Lstat + Rename inside os.Root. POSIX renameat
	// never writes through a symlink target (it replaces the directory entry itself),
	// but has no atomic rename-if-same-inode primitive; a same-UID swap between Lstat
	// and Rename is an irreducible kernel TOCTOU boundary (modeled in RenderWorkflow.tla).
	after, err := o.root.Lstat(name)
	if err != nil || !after.Mode().IsRegular() || after.Mode()&os.ModeSymlink != 0 || !os.SameFile(before, after) {
		return fmt.Errorf("render output changed during write: %s", name)
	}
	if err := o.root.Rename(tmp, name); err != nil {
		return err
	}
	return o.verifyArtifact(name, data)
}
