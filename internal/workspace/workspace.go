// Package workspace owns filesystem scope, configuration and immutable inputs.
package workspace

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	yamlv3 "gopkg.in/yaml.v3"
	"sigs.k8s.io/yaml"
)

const MaxRetainedText, MaxFileText = 128 * 1024 * 1024, 5 * 1024 * 1024

var profileName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

type (
	Scope struct {
		Name          string   `json:"name"`
		Include       []string `json:"include"`
		TargetVersion string   `json:"targetVersion"`
	}
	Repository struct {
		RepoURL        string `json:"repoURL"`
		TargetRevision string `json:"targetRevision"`
		Path           string `json:"path"`
	}
	RenderProfile struct {
		Chart       string   `json:"chart"`
		Values      []string `json:"values,omitempty"`
		ReleaseName string   `json:"releaseName,omitempty"`
		Namespace   string   `json:"namespace,omitempty"`
		KubeVersion string   `json:"kubeVersion,omitempty"`
		APIVersions []string `json:"apiVersions,omitempty"`
	}
	Config struct {
		SchemaVersion         int                      `json:"schemaVersion"`
		TargetVersion         string                   `json:"targetVersion"`
		ReferencePolicy       string                   `json:"referencePolicy"`
		ControlPlaneNamespace string                   `json:"controlPlaneNamespace"`
		Exclude               []string                 `json:"exclude"`
		Scopes                []Scope                  `json:"scopes"`
		Repositories          []Repository             `json:"repositories"`
		RenderProfiles        map[string]RenderProfile `json:"renderProfiles,omitempty"`
	}
	Target struct {
		SchemaHash string `json:"schemaHash"`
		RulesetID  string `json:"rulesetId"`
		ID         string `json:"id"`
		Root       string `json:"root"`
		Scope      string `json:"scope"`
		Version    string `json:"version"`
		Source     string `json:"source"`
		ConfigHash string `json:"configHash"`
		Complete   bool   `json:"complete"`
	}
	File struct {
		Snapshot source.Snapshot
		Target   Target
		Output   bool
		Path     string
	}
	Input struct {
		RepositoryDecodes, AcquisitionReads int
		Skipped                             []source.Snapshot
		LocalPaths                          map[string]map[string]bool
		Root                                string
		Config                              Config
		Targets                             []Target
		Files                               []File
		Complete                            bool
	}
	RenderFileIdentity struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
	}
	RenderSourceIdentity struct {
		URI      string `json:"uri"`
		Version  int    `json:"version"`
		Revision uint64 `json:"revision"`
		SHA256   string `json:"sha256"`
	}
	RenderOptions struct {
		Root, Scope, File, Chart, Profile, Target, ReleaseName, Namespace, KubeVersion string
		Values, APIVersions, Roots                                                     []string
		Config                                                                         *string
	}
	RenderRequest struct {
		Roots       []string              `json:"roots"`
		Root        string                `json:"root"`
		File        string                `json:"file"`
		Chart       string                `json:"chart"`
		Profile     string                `json:"profile"`
		Target      Target                `json:"target"`
		ReleaseName string                `json:"releaseName"`
		Namespace   string                `json:"namespace"`
		KubeVersion string                `json:"kubeVersion"`
		APIVersions []string              `json:"apiVersions"`
		ValuesFiles []RenderFileIdentity  `json:"valuesFiles"`
		Inputs      []RenderFileIdentity  `json:"inputs"`
		Links       map[string]string     `json:"links"`
		Fingerprint string                `json:"fingerprint"`
		Source      *RenderSourceIdentity `json:"source,omitempty"`
		Options     RenderOptions         `json:"-"`
	}
	Pin struct {
		Root           bool
		Scope, Version string
		Selection      source.Span
		Plan           edit.Plan
	}
	Catalog struct {
		Input Input
		roots []string
	}
	PathResolver  struct{ cache map[string]string }
	Error         struct{ Code, Message string }
	fileSelection struct {
		scope    string
		isolated bool
	}
)

func (e *Error) Error() string          { return e.Message }
func failIf(bad bool, code, msg string) { wt.DoIf(bad, func() { wt.Bail(&Error{code, msg}) }) }
func excludedDir(name string) bool {
	return name == ".git" || name == "node_modules" || name == "vendor" || name == ".argo-ls"
}
func Load(ctx context.Context, root, selectedScope, selectedFile, override string) (Input, error) {
	rem := MaxRetainedText
	return load(ctx, root, selectedScope, selectedFile, override, nil, nil, nil, &rem, false)
}
func LoadBuffers(ctx context.Context, root, target string, config *string, buffers map[string]source.Snapshot, roots []string, remaining *int) (Input, error) {
	return load(ctx, root, "", "", target, config, buffers, roots, remaining, false)
}
func LoadOpenBuffers(ctx context.Context, root, target string, config *string, buffers map[string]source.Snapshot, roots []string, remaining *int) (Input, error) {
	return load(ctx, root, "", "", target, config, buffers, roots, remaining, true)
}
func Owner(roots []string, file string) (owner string) {
	wt.Each(roots, func(r string) { wt.Set(&owner, wt.PathWithin(r, file) && len(r) > len(owner), r) })
	return owner
}
func load(ctx context.Context, root, selectedScope, selectedFile, override string, configOverride *string, buffers map[string]source.Snapshot, roots []string, remaining *int, openOnly bool) (input Input, err error) {
	input = Input{Complete: !openOnly, Targets: []Target{}, Files: []File{}, LocalPaths: map[string]map[string]bool{}}
	defer wt.Catch(&err)
	wt.Chk(ctx.Err())
	root, e := filepath.EvalSymlinks(wt.Must(filepath.Abs(root)))
	failIf(e != nil, "INPUT_INCOMPLETE", fmt.Sprint(e))
	input.Root = root
	cfg, raw, cfgErr := Config{SchemaVersion: 1, ReferencePolicy: "open"}, []byte(nil), error(nil)
	if configOverride != nil {
		failIf(len(*configOverride) > 1<<20, "CONFIG_INVALID", "configuration exceeds 1 MiB")
		raw = []byte(*configOverride)
	} else {
		finish := wt.Read(ctx)
		raw, _, cfgErr = readBoundedOnce(ctx, filepath.Join(root, ".argocd-ls.yaml"), 1<<20, true)
		finish(cfgErr)
	}
	wt.Chk(ctx.Err())
	wt.ChkIf(cfgErr != nil && !os.IsNotExist(cfgErr), cfgErr)
	if cfgErr == nil {
		wt.Add(ctx, "configDecodes", 1)
		e = yaml.UnmarshalStrict(raw, &cfg)
		failIf(e != nil, "CONFIG_INVALID", fmt.Sprint(e))
	}
	failIf((cfg.SchemaVersion != 1 && cfg.SchemaVersion != 2) || (cfg.ReferencePolicy != "open" && cfg.ReferencePolicy != "closed"), "CONFIG_INVALID", "unsupported schemaVersion or referencePolicy")
	if cfgErr == nil && cfg.SchemaVersion == 1 && (cfg.RenderProfiles != nil || bytes.Contains(raw, []byte("renderProfiles"))) {
		presence := map[string]any{}
		wt.Call3(cfg.RenderProfiles == nil, wt.Add, ctx, "configDecodes", int64(1))
		wt.DoIf(cfg.RenderProfiles == nil, func() { _ = yaml.UnmarshalStrict(raw, &presence) })
		_, hasRP := presence["renderProfiles"]
		failIf(cfg.RenderProfiles != nil || hasRP, "CONFIG_INVALID", "renderProfiles requires schemaVersion: 2")
	}
	validateRenderProfiles(cfg.RenderProfiles)
	input.Config = cfg
	configHash, names, scopeTargets := wt.SHA256Hex(raw), map[string]bool{}, map[string]Target{}
	makeTarget := func(name, pin string) Target {
		ver, origin := cfg.TargetVersion, "root"
		wt.Set2(&ver, &origin, pin != "", pin, "scope")
		wt.Set2(&ver, &origin, override != "", override, "override")
		wt.Set2(&ver, &origin, ver == "", assets.DefaultVersion(), "default")
		failIf(ver == "", "TARGET_NOT_VERIFIED", "no verified default target")
		failIf(!assets.Known(ver), "TARGET_UNKNOWN", "unknown exact target "+ver)
		return Target{assets.BundleHash(ver), "argocd-local-static-1", name + ":" + ver, root, name, ver, origin, configHash, true}
	}
	chkGlob := func(g string) {
		failIf(g == "" || strings.HasPrefix(g, "/") || strings.Contains(g, "\\") || strings.Contains(g, ".."), "CONFIG_INVALID", fmt.Sprintf("invalid relative glob %q", g))
		wt.Each(strings.Split(g, "/"), func(s string) { _, e := path.Match(s, ""); failIf(e != nil, "CONFIG_INVALID", fmt.Sprint(e)) })
	}
	for _, sc := range cfg.Scopes {
		failIf(sc.Name == "" || sc.Name == "unassigned" || names[sc.Name] || len(sc.Include) == 0, "CONFIG_INVALID", "scope name must be unique and include nonempty")
		names[sc.Name] = true
		wt.Each(sc.Include, chkGlob)
		scopeTargets[sc.Name] = makeTarget(sc.Name, sc.TargetVersion)
	}
	wt.Each(cfg.Exclude, chkGlob)
	implicit := wt.Pick(len(cfg.Scopes) > 0, "unassigned", "root")
	scopeTargets[implicit] = makeTarget(implicit, "")
	_, scopeOK := scopeTargets[selectedScope]
	failIf(selectedScope != "" && !scopeOK, "SCOPE_UNKNOWN", "unknown scope "+selectedScope)
	for _, repo := range cfg.Repositories {
		failIf(repo.RepoURL == "" || repo.Path == "" || filepath.IsAbs(repo.Path) || !wt.PathWithin(root, filepath.Join(root, repo.Path)), "CONFIG_INVALID", "invalid or escaping repository mapping")
	}
	selected := ""
	if selectedFile != "" {
		selected, e = filepath.EvalSymlinks(wt.Pick(filepath.IsAbs(selectedFile), selectedFile, filepath.Join(root, selectedFile)))
		failIf(e != nil, "INPUT_INCOMPLETE", fmt.Sprint(e))
		failIf(!wt.PathWithin(root, selected), "INPUT_INCOMPLETE", "selected file escapes root")
	}
	paths := []string{}
	if !openOnly {
		input.LocalPaths = wt.Must((&Catalog{Input: input}).LocalPaths(ctx, nil))
		count := 0
		wt.Chk(filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if e := cmp.Or(err, ctx.Err()); e != nil {
				return e
			}
			if d.IsDir() && p != root {
				rel, _ := filepath.Rel(root, p)
				if excludedDir(d.Name()) || slices.ContainsFunc(cfg.Exclude, func(g string) bool {
					return strings.HasSuffix(g, "/**") && match(strings.TrimSuffix(g, "/**"), filepath.ToSlash(rel))
				}) {
					return filepath.SkipDir
				}
			}
			count++
			if count > 50000 {
				return &Error{"INPUT_INCOMPLETE", "workspace file budget exceeded"}
			}
			wt.AppendIf(&paths, !d.IsDir() && (strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml")), p)
			return nil
		}))
	}
	wt.AppendIf(&paths, selected != "", selected)
	for p := range buffers {
		wt.AppendIf(&paths, wt.PathWithin(root, p), p)
	}
	slices.Sort(paths)
	seen, selectedOwner, resolver := map[string]bool{}, "", NewPathResolver()
	for _, p := range paths {
		wt.Chk(ctx.Err())
		resolved, e := resolver.EvalSymlinks(p)
		_, opened := buffers[p]
		wt.Set2(&resolved, &e, os.IsNotExist(e) && opened, filepath.Clean(p), error(nil))
		if e != nil || seen[resolved] {
			input.Complete = input.Complete && e == nil
			continue
		}
		seen[resolved] = true
		snap, opened := buffers[resolved]
		sel, included, e := selectFile(root, resolved, cfg, roots, opened, resolved == selected)
		wt.Chk(e)
		if !included {
			continue
		}
		wt.Set(&selectedOwner, resolved == selected, sel.scope)
		failIf(resolved == selected && selectedScope != "" && sel.scope != selectedScope, "FILE_SCOPE_MISMATCH", "file does not belong to selected scope")
		if selectedScope != "" && sel.scope != selectedScope {
			continue
		}
		tgt := scopeTargets[sel.scope]
		if !opened {
			input.AcquisitionReads++
			b, e := readStable(ctx, resolved, *remaining)
			if e != nil {
				wt.Chk(ctx.Err())
				_, ok := e.(*Error)
				wt.Bail(wt.Pick[error](ok, e, &Error{"INPUT_INCOMPLETE", e.Error()}))
			}
			*remaining -= len(b)
			snap = wt.Must(source.New(source.URI(FileURI(resolved)), 1, string(b)))
		}
		wt.DoIf(sel.isolated, func() { tgt.Scope = "isolated:" + resolved; tgt.ID += ":" + tgt.Scope })
		helm := IsHelmTemplate(root, resolved, snap)
		wt.AppendIf(&input.Skipped, helm, snap)
		wt.AppendIf(&input.Files, !helm, File{snap, tgt, selected == "" || selected == resolved, resolved})
	}
	if !openOnly && len(input.Config.Repositories) > 0 {
		refs := []analysis.RepositoryReference{}
		for _, f := range input.Files {
			wt.Chk(ctx.Err())
			input.RepositoryDecodes++
			for dec := yamlv3.NewDecoder(strings.NewReader(f.Snapshot.Text())); ; {
				wt.Chk(ctx.Err())
				var value any
				if dec.Decode(&value) != nil {
					break
				}
				obj, _ := value.(map[string]any)
				found, e := analysis.RepositoryReferences(ctx, f.Snapshot, obj)
				wt.Set(&input.Complete, e != nil, false)
				wt.ChkIf(e != nil, cmp.Or(ctx.Err(), error(&Error{"INPUT_BUDGET_EXCEEDED", fmt.Sprint(e)})))
				refs = append(refs, found...)
			}
		}
		input.LocalPaths = wt.Must((&Catalog{Input: input}).LocalPaths(ctx, refs))
	}
	failIf(selected != "" && selectedOwner == "", "INPUT_INCOMPLETE", "selected file was not indexed")
	if selected != "" && selectedScope == "" {
		selectedScope = selectedOwner
		input.Files = slices.DeleteFunc(input.Files, func(f File) bool { return f.Target.Scope != selectedScope })
	}
	for name, tgt := range scopeTargets {
		tgt.Complete = false
		wt.AppendIf(&input.Targets, selectedScope == "" || name == selectedScope, tgt)
	}
	slices.SortFunc(input.Targets, func(a, b Target) int { return cmp.Compare(a.ID, b.ID) })
	return input, nil
}
func match(pattern, name string) bool {
	if f, _, _ := strings.Cut(pattern, "/"); !strings.ContainsAny(f, "*?[\\") && !strings.HasPrefix(name+"/", f+"/") {
		return false
	}
	ps, ns := strings.Split(pattern, "/"), strings.Split(name, "/")
	var walk func(int, int) bool
	walk = func(i, j int) bool {
		if i == len(ps) {
			return j == len(ns)
		}
		if ps[i] == "**" {
			return walk(i+1, j) || (j < len(ns) && walk(i, j+1))
		}
		ok, _ := path.Match(ps[i], wt.Pick(j < len(ns), ns[min(j, max(0, len(ns)-1))], ""))
		return j < len(ns) && ok && walk(i+1, j+1)
	}
	return walk(0, 0)
}
func readBoundedOnce(ctx context.Context, file string, limit int, cfgErr bool) (b []byte, before fs.FileInfo, err error) {
	defer wt.Catch(&err)
	tooBig := func(n int64) {
		failIf(n > int64(limit) && cfgErr, "CONFIG_INVALID", "configuration exceeds 1 MiB")
		wt.Reqf(n <= int64(limit) || n <= MaxFileText, "file exceeds input budget: %s", file)
		failIf(n > int64(limit), "INPUT_BUDGET_EXCEEDED", "retained snapshot text exceeds 128 MiB")
	}
	checkInfo := func(info fs.FileInfo) {
		failIf(!info.Mode().IsRegular() && cfgErr, "CONFIG_INVALID", "configuration must be a regular file")
		wt.Reqf(info.Mode().IsRegular(), "input is not a readable regular file: %s", file)
		tooBig(info.Size())
	}
	wt.Chk(ctx.Err())
	before = wt.Must(os.Stat(file))
	checkInfo(before)
	wt.Chk(ctx.Err())
	f := wt.Must(os.Open(file))
	defer f.Close()
	checkInfo(wt.Must(f.Stat()))
	b, e := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	wt.ReadBytes(ctx, len(b), e)
	wt.Chk(cmp.Or(ctx.Err(), e))
	tooBig(int64(len(b)))
	return b, before, nil
}
func readStable(ctx context.Context, file string, remaining int) (data []byte, err error) {
	finish := wt.Read(ctx)
	defer func() { finish(err) }()
	defer wt.Catch(&err)
	for attempt := range 3 {
		wt.Call3(attempt > 0, wt.Add, ctx, "readRetries", int64(1))
		b, before, e := readBoundedOnce(ctx, file, min(remaining, MaxFileText), false)
		wt.Chk(e)
		after, e := os.Stat(file)
		wt.SetStop(&data, e == nil && before.Size() == after.Size() && before.ModTime() == after.ModTime() && len(b) == int(after.Size()), b)
	}
	wt.Reqf(false, "file kept changing: %s", file)
	return nil, nil
}
func ReadFile(ctx context.Context, file string) (string, error) {
	b, err := readStable(ctx, file, MaxFileText)
	return string(b), err
}
func IsHelmTemplate(root, file string, snapshot source.Snapshot) bool {
	for d, more := filepath.Dir(file), strings.Contains(snapshot.Text(), "{{"); more && wt.PathWithin(root, d); d, more = filepath.Dir(d), d != root {
		if _, e := os.Stat(filepath.Join(filepath.Dir(d), "Chart.yaml")); filepath.Base(d) == "templates" && e == nil {
			return true
		}
	}
	return false
}
func FileURI(p string) string {
	s := filepath.ToSlash(p)
	wt.Set(&s, filepath.Separator == '\\' && len(s) >= 3 && s[1:3] == ":/" && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')), "/"+s)
	return (&url.URL{Scheme: "file", Path: s}).String()
}
func pathFromURIWith(uri string, eval func(string) (string, error)) (p string, err error) {
	defer wt.Catch(&err)
	u, e := url.Parse(uri)
	wt.Reqf(e == nil && u.Scheme == "file" && (u.Host == "" || u.Host == "localhost"), "only local file URIs are supported")
	wt.Set(&u.Path, filepath.Separator == '\\' && len(u.Path) >= 4 && u.Path[0] == '/' && u.Path[2:4] == ":/" && ((u.Path[1] >= 'A' && u.Path[1] <= 'Z') || (u.Path[1] >= 'a' && u.Path[1] <= 'z')), u.Path[min(1, len(u.Path)):])
	p = filepath.FromSlash(u.Path)
	wt.Reqf(filepath.IsAbs(p), "absolute file URI required")
	real, e := eval(p)
	return wt.Pick(e == nil, real, filepath.Clean(p)), nil
}
func PathFromURI(uri string) (string, error) { return pathFromURIWith(uri, filepath.EvalSymlinks) }
func NewPathResolver() *PathResolver         { return &PathResolver{cache: map[string]string{}} }
func (r *PathResolver) PathFromURI(uri string) (string, error) {
	return pathFromURIWith(uri, r.EvalSymlinks)
}
func (r *PathResolver) EvalSymlinks(p string) (real string, err error) {
	defer wt.Catch(&err)
	if strings.Contains(filepath.ToSlash(p), "..") {
		return filepath.EvalSymlinks(p)
	}
	clean := filepath.Clean(p)
	hit, ok := r.cache[clean]
	wt.SetStop(&real, ok, hit)
	if dir := filepath.Dir(clean); dir == clean {
		real = clean
	} else if runtime.GOOS != "windows" {
		if cand := filepath.Join(wt.Must(r.EvalSymlinks(dir)), filepath.Base(clean)); wt.Must(os.Lstat(cand)).Mode()&os.ModeSymlink == 0 {
			real = cand
		}
	}
	wt.DoIf(real == "", func() { real = wt.Must(filepath.EvalSymlinks(clean)) })
	r.cache[clean] = real
	return real, nil
}
func Prepare(ctx context.Context, root, override string, config *string, roots []string) (c *Catalog, err error) {
	defer wt.Catch(&err)
	rem := MaxRetainedText
	c = &Catalog{wt.Must(LoadOpenBuffers(ctx, root, override, config, nil, roots, &rem)), slices.Clone(roots)}
	_, err = c.LocalPaths(ctx, nil)
	return c, err
}
func (c *Catalog) Select(file string, opened bool) (tgt Target, included bool, err error) {
	defer wt.Catch(&err)
	sel, inc, e := selectFile(c.Input.Root, file, c.Input.Config, c.roots, opened, false)
	wt.Chk(e)
	wt.StopIf(!inc)
	i := slices.IndexFunc(c.Input.Targets, func(t Target) bool { return t.Scope == sel.scope })
	failIf(i < 0, "SCOPE_UNKNOWN", "file scope is unavailable")
	tgt = c.Input.Targets[i]
	wt.DoIf(sel.isolated, func() { tgt.Scope = "isolated:" + file; tgt.ID += ":" + tgt.Scope })
	return tgt, true, nil
}
func selectFile(root, file string, cfg Config, roots []string, opened, selected bool) (sel fileSelection, inc bool, err error) {
	defer wt.Catch(&err)
	wt.StopIf(!wt.PathWithin(root, file) || (len(roots) > 0 && Owner(roots, file) != root))
	rel, owner, matches := filepath.ToSlash(wt.Must(filepath.Rel(root, file))), wt.Pick(len(cfg.Scopes) != 0, "unassigned", "root"), 0
	for _, sc := range cfg.Scopes {
		hit := slices.ContainsFunc(sc.Include, func(g string) bool { return match(g, rel) })
		wt.Set2(&owner, &matches, hit, sc.Name, matches+1)
	}
	failIf(matches > 1, "SCOPE_OVERLAP", "file belongs to multiple scopes: "+rel)
	excluded := slices.ContainsFunc(cfg.Exclude, func(g string) bool { return match(g, rel) }) || slices.ContainsFunc(strings.Split(rel, "/"), excludedDir)
	return fileSelection{owner, excluded && opened}, !excluded || opened || selected, nil
}
func (c *Catalog) ScanExclusions() []string {
	out := []string{".git", "node_modules", "vendor", ".argo-ls"}
	for _, g := range c.Input.Config.Exclude {
		mid, ok1 := strings.CutPrefix(g, "**/")
		name, ok2 := strings.CutSuffix(mid, "/**")
		wt.AppendIf(&out, ok1 && ok2 && name != "" && !strings.ContainsAny(name, "/\\*?[]{}"), name)
	}
	return out
}
func (c *Catalog) LocalPaths(ctx context.Context, refs []analysis.RepositoryReference) (result map[string]map[string]bool, err error) {
	defer wt.Catch(&err)
	result = map[string]map[string]bool{}
	for _, repo := range c.Input.Config.Repositories {
		wt.Chk(ctx.Err())
		base, e := filepath.EvalSymlinks(filepath.Join(c.Input.Root, repo.Path))
		failIf(e != nil, "CONFIG_INVALID", "repository mapping path is unavailable: "+repo.Path)
		failIf(!wt.PathWithin(c.Input.Root, base), "CONFIG_INVALID", "repository mapping escapes root through symlink")
		key := repo.RepoURL + "\x00" + repo.TargetRevision
		_, dup := result[key]
		failIf(dup, "CONFIG_INVALID", "repository mapping must be unique for URL and revision")
		entries := map[string]bool{}
		result[key] = entries
		for _, ref := range refs {
			wt.Chk(ctx.Err())
			clean := path.Clean(ref.Path)
			if _, exists := entries[clean]; ref.RepoURL == repo.RepoURL && ref.TargetRevision == repo.TargetRevision && !exists && !filepath.IsAbs(ref.Path) && wt.PathWithin(base, filepath.Join(base, ref.Path)) {
				resolved, e := filepath.EvalSymlinks(filepath.Join(base, ref.Path))
				entries[clean] = e == nil && wt.PathWithin(base, resolved)
			}
		}
	}
	return result, nil
}
func (c *Catalog) File(snapshot source.Snapshot, canonical string, opened bool) (File, bool, bool, error) {
	tgt, included, err := c.Select(canonical, opened)
	return wt.Pick(err == nil && included, File{snapshot, tgt, true, canonical}, File{}), included, err == nil && included && IsHelmTemplate(c.Input.Root, canonical, snapshot), err
}
func FindChart(root, file string) (found string, err error) {
	defer wt.Catch(&err)
	root = wt.Must(filepath.EvalSymlinks(wt.Must(filepath.Abs(root))))
	file = wt.Must(filepath.EvalSymlinks(wt.Pick(filepath.IsAbs(file), file, filepath.Join(root, file))))
	wt.Reqf(wt.PathWithin(root, file), "chart input must stay inside source root")
	wt.Set(&file, !wt.Must(os.Stat(file)).IsDir(), filepath.Dir(file))
	for dir, more := file, true; more && wt.PathWithin(root, dir); dir, more = filepath.Dir(dir), dir != root {
		info, e := os.Stat(filepath.Join(dir, "Chart.yaml"))
		wt.SetStop(&found, e == nil && info.Mode().IsRegular(), dir)
	}
	wt.Reqf(false, "no ancestor Chart.yaml inside source root; select --chart or --root")
	return "", nil
}
func validateRenderProfiles(profiles map[string]RenderProfile) {
	relOK := func(p string) bool {
		c := filepath.Clean(p)
		return p != "" && !filepath.IsAbs(p) && filepath.VolumeName(p) == "" && !strings.Contains(p, "\\") && c != ".." && !strings.HasPrefix(c, ".."+string(filepath.Separator))
	}
	for name, p := range profiles {
		failIf(!profileName.MatchString(name) || !relOK(p.Chart), "CONFIG_INVALID", fmt.Sprintf("invalid render profile %s name or chart path", name))
		wt.Each(p.Values, func(v string) {
			failIf(!relOK(v), "CONFIG_INVALID", fmt.Sprintf("profile %s values must be root-relative paths without traversal", name))
		})
		e := validateRenderArguments(p.ReleaseName, p.Namespace, p.KubeVersion, p.APIVersions)
		failIf(e != nil, "CONFIG_INVALID", fmt.Sprintf("profile %s: %v", name, e))
	}
}
func validateRenderArguments(release, namespace, kube string, apis []string) error {
	bad := func(s string) bool { return strings.HasPrefix(s, "-") || strings.ContainsAny(s, "\x00\r\n") }
	return wt.Pick[error](bad(release) || bad(namespace) || bad(kube) || slices.ContainsFunc(apis, bad), fmt.Errorf("render arguments must be literal values, not options"), nil)
}
func ResolveRenderRequest(ctx context.Context, options RenderOptions) (req RenderRequest, err error) {
	req = RenderRequest{Profile: options.Profile, APIVersions: []string{}, ValuesFiles: []RenderFileIdentity{}, Inputs: []RenderFileIdentity{}, Links: map[string]string{}}
	defer wt.Catch(&err)
	catalog := wt.Must(Prepare(ctx, options.Root, options.Target, options.Config, options.Roots))
	req.Root, req.Roots = catalog.Input.Root, slices.Clone(options.Roots)
	slices.Sort(req.Roots)
	resolve := func(p string) string {
		p = wt.Pick(filepath.IsAbs(p), p, filepath.Join(req.Root, p))
		resolved := wt.Must(filepath.Abs(wt.Must(filepath.EvalSymlinks(p))))
		wt.Reqf(wt.PathWithin(req.Root, resolved) && (len(options.Roots) == 0 || Owner(options.Roots, resolved) == req.Root), "render inputs must stay inside source root")
		info, e := os.Lstat(p)
		wt.SetIf(e == nil && info.Mode()&os.ModeSymlink != 0, req.Links, p, resolved)
		wt.Chk(ctx.Err())
		return resolved
	}
	wt.DoIf(options.File != "", func() { req.File = resolve(options.File) })
	prof := RenderProfile{options.Chart, options.Values, options.ReleaseName, options.Namespace, options.KubeVersion, options.APIVersions}
	p, ok := catalog.Input.Config.RenderProfiles[options.Profile]
	wt.Reqf(options.Profile == "" || ok, "unknown render profile %q", options.Profile)
	wt.Set(&prof, options.Profile != "", p)
	wt.DoIf(prof.Chart == "", func() { prof.Chart = wt.Must(FindChart(req.Root, cmp.Or(req.File, req.Root))) })
	req.Chart = resolve(prof.Chart)
	if req.File != "" {
		nearest, e := FindChart(req.Root, req.File)
		wt.Reqf(e == nil && nearest == req.Chart, "render profile/chart must match the selected source's nearest owned chart")
	}
	_, e := ReadFile(ctx, filepath.Join(req.Chart, "Chart.yaml"))
	wt.Reqf(e == nil, "chart metadata is unavailable: %v", e)
	sel, included, e := selectFile(req.Root, cmp.Or(req.File, filepath.Join(req.Chart, "Chart.yaml")), catalog.Input.Config, options.Roots, false, true)
	wt.Reqf(e == nil && included, "selected render source has no owning scope")
	wt.Reqf(options.Scope == "" || options.Scope == sel.scope, "FILE_SCOPE_MISMATCH: selected chart/source belongs to scope %s", sel.scope)
	wt.Each(catalog.Input.Targets, func(tgt Target) {
		wt.Set(&req.Target, tgt.Scope == sel.scope || (sel.scope == "" && len(catalog.Input.Targets) == 1), tgt)
	})
	wt.Reqf(req.Target.Version != "", "select exactly one source scope with --file or --scope")
	req.ReleaseName, req.Namespace, req.KubeVersion, req.APIVersions = cmp.Or(prof.ReleaseName, "argo-ls"), cmp.Or(prof.Namespace, "default"), cmp.Or(prof.KubeVersion, "1.31.0"), append(req.APIVersions, prof.APIVersions...)
	wt.Chk(validateRenderArguments(req.ReleaseName, req.Namespace, req.KubeVersion, req.APIVersions))
	identities, totalBytes, visited := map[string]RenderFileIdentity{}, 0, map[string]bool{}
	acquire := func(p string) RenderFileIdentity {
		canonical := resolve(p)
		if prev, ok := identities[canonical]; ok {
			return prev
		}
		wt.Reqf(len(identities) < 10000, "render input exceeds 10000 files")
		text := wt.Must(ReadFile(ctx, canonical))
		totalBytes += len(text)
		wt.Reqf(totalBytes <= MaxRetainedText, "render inputs exceed 128 MiB")
		id := RenderFileIdentity{canonical, wt.SHA256Hex([]byte(text))}
		identities[canonical] = id
		return id
	}
	var walk func(string)
	walk = func(dir string) {
		canonical := resolve(dir)
		wt.Reqf(!visited[canonical], "cyclic or repeated chart directory link")
		visited[canonical] = true
		wt.Chk(filepath.WalkDir(canonical, func(p string, entry fs.DirEntry, walkErr error) error {
			wt.Chk(cmp.Or(ctx.Err(), walkErr))
			if entry.Type()&os.ModeSymlink != 0 {
				if target := resolve(p); wt.Must(os.Stat(target)).IsDir() {
					walk(target)
					return nil
				}
			}
			wt.DoIf(!entry.IsDir(), func() { acquire(p) })
			return nil
		}))
	}
	walk(req.Chart)
	req.ValuesFiles = wt.Map(prof.Values, acquire)
	cfgFile := filepath.Join(req.Root, ".argocd-ls.yaml")
	_, cfgStatErr := os.Lstat(cfgFile)
	wt.ChkIf(cfgStatErr != nil && !os.IsNotExist(cfgStatErr), cfgStatErr)
	wt.DoIf(cfgStatErr == nil, func() { acquire(cfgFile) })
	for _, id := range identities {
		req.Inputs = append(req.Inputs, id)
	}
	slices.SortFunc(req.Inputs, func(a, b RenderFileIdentity) int { return cmp.Compare(a.Path, b.Path) })
	req.Fingerprint, req.Options = wt.SHA256Hex(wt.Must(json.Marshal(req))), options
	req.Options.Root, req.Options.File, req.Options.Config = req.Root, req.File, nil
	return req, ctx.Err()
}
func (request RenderRequest) Revalidate(ctx context.Context) error {
	cur, err := ResolveRenderRequest(ctx, request.Options)
	return wt.Pick[error](err != nil, fmt.Errorf("render inputs changed: %w", err), wt.Pick[error](cur.Fingerprint != request.Fingerprint, fmt.Errorf("render inputs changed; request a fresh render action"), nil))
}
func Pins(ctx context.Context, input Input, snapshot source.Snapshot) []Pin {
	out, tree := []Pin{}, yamlv3.Node{}
	var safe func(*yamlv3.Node) bool
	safe = func(n *yamlv3.Node) bool {
		return n.Kind != yamlv3.AliasNode && n.Anchor == "" && n.Tag != "!!merge" && !slices.ContainsFunc(n.Content, func(c *yamlv3.Node) bool { return !safe(c) })
	}
	if !input.Complete || ctx.Err() != nil || yamlv3.Unmarshal([]byte(snapshot.Text()), &tree) != nil || len(tree.Content) != 1 || !safe(&tree) {
		return out
	}
	root, lines := tree.Content[0], strings.SplitAfter(snapshot.Text(), "\n")
	field := func(m *yamlv3.Node, key string) *yamlv3.Node {
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == key {
				return m.Content[i+1]
			}
		}
		return nil
	}
	offset := func(n *yamlv3.Node) int {
		if n == nil || n.Line < 1 || n.Line > len(lines) {
			return -1
		}
		pos, runes := 0, []rune(lines[n.Line-1])
		wt.Each(lines[:n.Line-1], func(l string) { pos += len(l) })
		return wt.Pick(n.Column-1 <= len(runes), pos+len(string(runes[:min(n.Column-1, len(runes))])), -1)
	}
	scalarLen := func(node *yamlv3.Node, raw string) (n int) {
		switch {
		case node.Kind != yamlv3.ScalarNode || len(raw) == 0:
		case node.Style == yamlv3.SingleQuotedStyle:
			for i := 1; i < len(raw) && raw[i] != '\r' && raw[i] != '\n'; i++ {
				if raw[i] == '\'' {
					if i+1 < len(raw) && raw[i+1] == '\'' {
						i++
					} else {
						n = i + 1
						break
					}
				}
			}
		case node.Style == yamlv3.DoubleQuotedStyle:
			for i, esc := 1, false; i < len(raw) && raw[i] != '\r' && raw[i] != '\n'; i++ {
				if raw[i] == '"' && !esc {
					n = i + 1
					break
				}
				esc = raw[i] == '\\' && !esc
			}
		case node.Style == 0:
			n = len(node.Value)
		}
		return wt.Pick(n == 0 || n > len(raw) || strings.ContainsAny(raw[:min(n, len(raw))], "\r\n"), 0, n)
	}
	add := func(isRoot bool, scope string, m, anchor *yamlv3.Node) {
		defer wt.CatchStop()
		wt.StopIf(m == nil || m.Kind != yamlv3.MappingNode || ctx.Err() != nil)
		ver := ""
		wt.Each(input.Targets, func(t Target) { wt.Set(&ver, t.Scope == scope, t.Version) })
		existing := field(m, "targetVersion")
		wt.StopIf(ver == "" || ver == "auto" || (existing != nil && existing.Value == ver))
		span, selection, old, newText := source.Span{}, source.Span{}, "", ""
		encoded, _ := json.Marshal(ver)
		if existing != nil {
			start := offset(existing)
			wt.StopIf(existing.Kind != yamlv3.ScalarNode || existing.Tag != "!!str" || strings.ContainsAny(existing.Value, "\r\n") || start < 0)
			raw := snapshot.Text()[start:]
			n := scalarLen(existing, raw)
			wt.StopIf(n == 0)
			newText = wt.Pick(existing.Style == yamlv3.SingleQuotedStyle, "'"+ver+"'", wt.Pick(existing.Style == 0, ver, string(encoded)))
			span, old, selection = source.Span{Start: start, End: start + n}, raw[:n], source.Span{Start: start, End: start + n}
		} else {
			anchorStart := offset(anchor)
			wt.StopIf(m.Style&yamlv3.FlowStyle != 0 || anchorStart < 0 || scalarLen(anchor, snapshot.Text()[anchorStart:]) == 0)
			end := 0
			wt.Each(lines[:anchor.Line], func(l string) { end += len(l) })
			nl := wt.Pick(strings.HasSuffix(lines[anchor.Line-1], "\r\n"), "\r\n", "\n")
			newText = wt.Pick(strings.HasSuffix(lines[anchor.Line-1], "\n"), "", nl) + strings.Repeat(" ", m.Column-1) + "targetVersion: " + string(encoded) + nl
			span, selection = source.Span{Start: end, End: end}, source.Span{Start: anchorStart, End: end}
		}
		out = append(out, Pin{isRoot, scope, ver, selection, edit.Plan{BaseRevision: snapshot.Revision(), Replacements: []edit.Replacement{{Span: span, ExpectedText: old, NewText: newText}}}})
	}
	add(true, wt.Pick(len(input.Config.Scopes) > 0, "unassigned", "root"), root, field(root, "schemaVersion"))
	if scopes := field(root, "scopes"); scopes != nil && scopes.Kind == yamlv3.SequenceNode {
		for _, sc := range scopes.Content {
			if name := field(sc, "name"); name != nil {
				add(false, name.Value, sc, name)
			}
		}
	}
	return out
}
