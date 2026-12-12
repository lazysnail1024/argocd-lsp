package workspace

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	yamlv3 "gopkg.in/yaml.v3"
)

func excludedDir(name string) bool {
	return name == ".git" || name == "node_modules" || name == "vendor" || name == ".argo-ls"
}

func Load(ctx context.Context, root, selectedScope, selectedFile, override string) (Input, error) {
	rem := MaxRetainedText
	return load(ctx, root, selectedScope, selectedFile, override, nil, nil, nil, &rem, false)
}

func LoadWithBuffers(ctx context.Context, root, selectedScope, selectedFile, override string, buffers map[string]source.Snapshot) (Input, error) {
	rem := MaxRetainedText
	return load(ctx, root, selectedScope, selectedFile, override, nil, buffers, nil, &rem, false)
}

func LoadBuffers(ctx context.Context, root, target string, config *string, buffers map[string]source.Snapshot, roots []string, remaining *int) (Input, error) {
	return load(ctx, root, "", "", target, config, buffers, roots, remaining, false)
}

func LoadOpenBuffers(ctx context.Context, root, target string, config *string, buffers map[string]source.Snapshot, roots []string, remaining *int) (Input, error) {
	return load(ctx, root, "", "", target, config, buffers, roots, remaining, true)
}

func Owner(roots []string, file string) string {
	owner := ""
	for _, r := range roots {
		if wt.PathWithin(r, file) && len(r) > len(owner) {
			owner = r
		}
	}
	return owner
}

func load(ctx context.Context, root, selectedScope, selectedFile, override string, configOverride *string, buffers map[string]source.Snapshot, roots []string, remaining *int, openOnly bool) (Input, error) {
	input := Input{Complete: !openOnly, Targets: []Target{}, Files: []File{}, LocalPaths: map[string]map[string]bool{}}
	if err := ctx.Err(); err != nil {
		return input, err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return input, err
	}
	root, err = filepath.EvalSymlinks(absRoot)
	if err != nil {
		return input, &Error{"INPUT_INCOMPLETE", fmt.Sprint(err)}
	}
	input.Root = root
	cfg, scopeTargets, deprecations, err := loadConfig(ctx, root, override, configOverride)
	if err != nil {
		return input, err
	}
	input.Config = cfg
	input.Deprecations = deprecations
	if _, scopeOK := scopeTargets[selectedScope]; selectedScope != "" && !scopeOK {
		return input, &Error{"SCOPE_UNKNOWN", "unknown scope " + selectedScope}
	}
	selected := ""
	if selectedFile != "" {
		cand := selectedFile
		if !filepath.IsAbs(selectedFile) {
			cand = filepath.Join(root, selectedFile)
		}
		selected, err = filepath.EvalSymlinks(cand)
		if err != nil {
			return input, &Error{"INPUT_INCOMPLETE", fmt.Sprint(err)}
		}
		if !wt.PathWithin(root, selected) {
			return input, &Error{"INPUT_INCOMPLETE", "selected file escapes root"}
		}
	}
	paths := []string{}
	if !openOnly {
		localPaths, err := (&Catalog{Input: input}).LocalPaths(ctx, nil)
		if err != nil {
			return input, err
		}
		input.LocalPaths = localPaths
		count := 0
		walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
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
			if !d.IsDir() && (strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml")) {
				paths = append(paths, p)
			}
			return nil
		})
		if walkErr != nil {
			return input, walkErr
		}
	}
	if selected != "" {
		paths = append(paths, selected)
	}
	for p := range buffers {
		if wt.PathWithin(root, p) {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	type pendingFile struct {
		resolved      string
		sel           fileSelection
		tgt           Target
		snap          source.Snapshot
		opened        bool
		readAttempted bool
		data          []byte
		readErr       error
	}
	seen, selectedOwner, resolver := map[string]bool{}, "", NewPathResolver()
	pending := make([]pendingFile, 0, len(paths))
	diskIndices := make([]int, 0, len(paths))
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return input, err
		}
		resolved, e := resolver.EvalSymlinks(p)
		_, opened := buffers[p]
		if os.IsNotExist(e) && opened {
			resolved, e = filepath.Clean(p), nil
		}
		if e != nil || seen[resolved] {
			input.Complete = input.Complete && e == nil
			continue
		}
		seen[resolved] = true
		snap, opened := buffers[resolved]
		sel, included, e := selectFile(root, resolved, cfg, roots, opened, resolved == selected)
		if e != nil {
			return input, e
		}
		if !included {
			continue
		}
		if resolved == selected {
			selectedOwner = sel.scope
		}
		if resolved == selected && selectedScope != "" && sel.scope != selectedScope {
			return input, &Error{"FILE_SCOPE_MISMATCH", "file does not belong to selected scope"}
		}
		if selectedScope != "" && sel.scope != selectedScope {
			continue
		}
		tgt := scopeTargets[sel.scope]
		idx := len(pending)
		pending = append(pending, pendingFile{resolved: resolved, sel: sel, tgt: tgt, snap: snap, opened: opened})
		if !opened {
			diskIndices = append(diskIndices, idx)
		}
	}
	errBudgetRetry := errors.New("budget retry")
	usedParallel := len(diskIndices) >= 4
	if usedParallel {
		workers := min(runtime.GOMAXPROCS(0), 8, len(diskIndices))
		initialRem := max(*remaining, 0)
		var nextIdx atomic.Int64
		var earliestErr atomic.Int64
		earliestErr.Store(int64(len(diskIndices)))
		var remMu sync.Mutex
		avail := initialRem
		reserve := func() int {
			remMu.Lock()
			defer remMu.Unlock()
			grant := min(avail, MaxFileText)
			avail -= grant
			return grant
		}
		refund := func(n int) {
			if n <= 0 {
				return
			}
			remMu.Lock()
			avail += n
			remMu.Unlock()
		}
		recordErr := func(di int) {
			for {
				cur := earliestErr.Load()
				if int64(di) >= cur {
					return
				}
				if earliestErr.CompareAndSwap(cur, int64(di)) {
					return
				}
			}
		}
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					i := int(nextIdx.Add(1) - 1)
					if i >= len(diskIndices) || int64(i) >= earliestErr.Load() || ctx.Err() != nil {
						return
					}
					pf := &pending[diskIndices[i]]
					granted := reserve()
					b, e := readStable(ctx, pf.resolved, granted)
					if e != nil {
						refund(granted)
						if we, ok := e.(*Error); ok && we.Code == "INPUT_BUDGET_EXCEEDED" && granted < min(initialRem, MaxFileText) {
							pf.readErr = errBudgetRetry
							pf.readAttempted = true
							recordErr(i)
							return
						}
						pf.readErr = e
						pf.readAttempted = true
						recordErr(i)
						return
					}
					refund(granted - len(b))
					pf.data = b
					pf.readAttempted = true
				}
			}()
		}
		wg.Wait()
	} else {
		for _, idx := range diskIndices {
			if err := ctx.Err(); err != nil {
				return input, err
			}
			pf := &pending[idx]
			pf.data, pf.readErr = readStable(ctx, pf.resolved, *remaining)
			pf.readAttempted = true
			if pf.readErr != nil {
				break
			}
			*remaining -= len(pf.data)
		}
	}
	for i := range pending {
		pf := &pending[i]
		snap, tgt := pf.snap, pf.tgt
		if !pf.opened {
			if usedParallel && (!pf.readAttempted || errors.Is(pf.readErr, errBudgetRetry)) {
				if err := ctx.Err(); err != nil {
					return input, err
				}
				for k := i; k < len(pending); k++ {
					if !pending[k].opened && pending[k].data != nil {
						pending[k].data = nil
						if pending[k].readErr == nil {
							pending[k].readAttempted = false
						}
					}
				}
				pf.data, pf.readErr = readStable(ctx, pf.resolved, *remaining)
				pf.readAttempted = true
			}
			input.AcquisitionReads++
			if pf.readErr != nil {
				if err := ctx.Err(); err != nil {
					return input, err
				}
				if _, ok := pf.readErr.(*Error); ok {
					return input, pf.readErr
				}
				return input, &Error{"INPUT_INCOMPLETE", pf.readErr.Error()}
			}
			if usedParallel {
				if len(pf.data) > *remaining {
					return input, &Error{"INPUT_BUDGET_EXCEEDED", "retained snapshot text exceeds 128 MiB"}
				}
				*remaining -= len(pf.data)
			}
			var snapErr error
			snap, snapErr = source.New(source.URI(FileURI(pf.resolved)), 1, string(pf.data))
			pending[i].data = nil
			if snapErr != nil {
				return input, snapErr
			}
		}
		if pf.sel.isolated {
			tgt.Scope = "isolated:" + pf.resolved
			tgt.ID += ":" + tgt.Scope
		}
		if IsHelmTemplate(root, pf.resolved, snap) {
			input.Skipped = append(input.Skipped, snap)
		} else {
			input.Files = append(input.Files, File{snap, tgt, selected == "" || selected == pf.resolved, pf.resolved})
		}
	}
	if !openOnly && len(input.Config.Repositories) > 0 {
		refs := []analysis.RepositoryReference{}
		for _, f := range input.Files {
			if err := ctx.Err(); err != nil {
				return input, err
			}
			input.RepositoryDecodes++
			for dec := yamlv3.NewDecoder(strings.NewReader(f.Snapshot.Text())); ; {
				if err := ctx.Err(); err != nil {
					return input, err
				}
				var value any
				if dec.Decode(&value) != nil {
					break
				}
				obj, _ := value.(map[string]any)
				found, e := analysis.RepositoryReferences(ctx, f.Snapshot, obj)
				if e != nil {
					input.Complete = false
					return input, cmp.Or(ctx.Err(), error(&Error{"INPUT_BUDGET_EXCEEDED", fmt.Sprint(e)}))
				}
				refs = append(refs, found...)
			}
		}
		localPaths, err := (&Catalog{Input: input}).LocalPaths(ctx, refs)
		if err != nil {
			return input, err
		}
		input.LocalPaths = localPaths
	}
	if selected != "" && selectedOwner == "" {
		return input, &Error{"INPUT_INCOMPLETE", "selected file was not indexed"}
	}
	if selected != "" && selectedScope == "" {
		selectedScope = selectedOwner
		input.Files = slices.DeleteFunc(input.Files, func(f File) bool { return f.Target.Scope != selectedScope })
	}
	for name, tgt := range scopeTargets {
		tgt.Complete = false
		if selectedScope == "" || name == selectedScope {
			input.Targets = append(input.Targets, tgt)
		}
	}
	slices.SortFunc(input.Targets, func(a, b Target) int { return cmp.Compare(a.ID, b.ID) })
	return input, nil
}

func match(pattern, name string) bool {
	if pattern == "**" {
		return true
	}
	if strings.HasSuffix(pattern, "/**") {
		prefix := pattern[:len(pattern)-3]
		if !strings.ContainsAny(prefix, "*?[\\") {
			return name == prefix || (len(name) > len(prefix) && name[len(prefix)] == '/' && strings.HasPrefix(name, prefix))
		}
	}
	if strings.HasPrefix(pattern, "**/") {
		rest := pattern[3:]
		if strings.IndexByte(rest, '/') < 0 && rest != "**" {
			base := name
			if slash := strings.LastIndexByte(name, '/'); slash >= 0 {
				base = name[slash+1:]
			}
			ok, _ := path.Match(rest, base)
			return ok
		}
	}
	if f, _, _ := strings.Cut(pattern, "/"); !strings.ContainsAny(f, "*?[\\") {
		if !(name == f || (len(name) > len(f) && name[len(f)] == '/' && strings.HasPrefix(name, f))) {
			return false
		}
	}
	if !strings.Contains(pattern, "**") {
		pr, nr := pattern, name
		for {
			ps, pRest, pMore := strings.Cut(pr, "/")
			ns, nRest, nMore := strings.Cut(nr, "/")
			ok, _ := path.Match(ps, ns)
			if !ok {
				return false
			}
			if !pMore || !nMore {
				return !pMore && !nMore
			}
			pr, nr = pRest, nRest
		}
	}
	ps, ns := strings.Split(pattern, "/"), strings.Split(name, "/")
	dp := make([]bool, len(ns)+1)
	dp[0] = true
	for _, pat := range ps {
		if pat == "**" {
			for j := 1; j <= len(ns); j++ {
				if dp[j-1] {
					dp[j] = true
				}
			}
			continue
		}
		for j := len(ns); j >= 1; j-- {
			if dp[j-1] {
				ok, _ := path.Match(pat, ns[j-1])
				dp[j] = ok
			} else {
				dp[j] = false
			}
		}
		dp[0] = false
	}
	return dp[len(ns)]
}

func checkFileSize(file string, n int64, limit int, cfgErr bool) error {
	if n > int64(limit) {
		if cfgErr {
			return &Error{"CONFIG_INVALID", "configuration exceeds 1 MiB"}
		}
		if n > MaxFileText {
			return fmt.Errorf("file exceeds input budget: %s", file)
		}
		return &Error{"INPUT_BUDGET_EXCEEDED", "retained snapshot text exceeds 128 MiB"}
	}
	return nil
}

func checkFileInfo(file string, info fs.FileInfo, limit int, cfgErr bool) error {
	if !info.Mode().IsRegular() {
		if cfgErr {
			return &Error{"CONFIG_INVALID", "configuration must be a regular file"}
		}
		return fmt.Errorf("input is not a readable regular file: %s", file)
	}
	return checkFileSize(file, info.Size(), limit, cfgErr)
}

func readBoundedOnce(ctx context.Context, file string, limit int, cfgErr bool) ([]byte, fs.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	before, err := os.Stat(file)
	if err != nil {
		return nil, nil, err
	}
	if err := checkFileInfo(file, before, limit, cfgErr); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if err := checkFileInfo(file, info, limit, cfgErr); err != nil {
		return nil, nil, err
	}
	sz := max(info.Size(), int64(0))
	capSize := min(int(sz)+1, limit+1)
	buf := make([]byte, 0, capSize)
	maxRead := limit + 1
	for len(buf) < maxRead {
		if len(buf) == cap(buf) {
			nextCap := min(cap(buf)*2, maxRead)
			next := make([]byte, len(buf), nextCap)
			copy(next, buf)
			buf = next
		}
		n, rErr := f.Read(buf[len(buf):min(cap(buf), maxRead)])
		buf = buf[:len(buf)+n]
		if rErr != nil {
			if rErr == io.EOF {
				break
			}
			wt.ReadBytes(ctx, len(buf), rErr)
			return nil, nil, cmp.Or(ctx.Err(), rErr)
		}
	}
	wt.ReadBytes(ctx, len(buf), nil)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := checkFileSize(file, int64(len(buf)), limit, cfgErr); err != nil {
		return nil, nil, err
	}
	return buf, before, nil
}

func readStable(ctx context.Context, file string, remaining int) (data []byte, err error) {
	finish := wt.Read(ctx)
	defer func() { finish(err) }()
	limit := min(remaining, MaxFileText)
	for attempt := range 3 {
		if attempt > 0 {
			wt.Add(ctx, "readRetries", 1)
		}
		b, before, e := readBoundedOnce(ctx, file, limit, false)
		if e != nil {
			return nil, e
		}
		after, e := os.Stat(file)
		if e == nil && before.Size() == after.Size() && before.ModTime() == after.ModTime() && len(b) == int(after.Size()) {
			return b, nil
		}
	}
	return nil, fmt.Errorf("file kept changing: %s", file)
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

// FindChartTemplates locates the enclosing Helm chart and its templates
// directory when file resides inside a valid chart templates tree within root.
// Returns false without touching the filesystem if file has no templates
// ancestor within root, and skips symlinked Chart.yaml or templates dirs.
func FindChartTemplates(root, file string) (chartDir, templatesDir string, ok bool) {
	if root == "" || file == "" || !wt.PathWithin(root, file) {
		return "", "", false
	}
	for d, more := filepath.Dir(file), true; more && wt.PathWithin(root, d); d, more = filepath.Dir(d), d != root {
		if filepath.Base(d) != "templates" {
			continue
		}
		parent := filepath.Dir(d)
		if parent == d || !wt.PathWithin(root, parent) {
			continue
		}
		chartInfo, err := os.Lstat(filepath.Join(parent, "Chart.yaml"))
		if err != nil || !chartInfo.Mode().IsRegular() {
			continue
		}
		tplInfo, err := os.Lstat(d)
		if err != nil || !tplInfo.IsDir() || tplInfo.Mode()&os.ModeSymlink != 0 {
			continue
		}
		return parent, d, true
	}
	return "", "", false
}

func FileURI(p string) string {
	s := filepath.ToSlash(p)
	if filepath.Separator == '\\' && len(s) >= 3 && s[1:3] == ":/" && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) {
		s = "/" + s
	}
	return (&url.URL{Scheme: "file", Path: s}).String()
}

func pathFromURIWith(uri string, eval func(string) (string, error)) (string, error) {
	var p string
	if filepath.Separator == '/' && strings.HasPrefix(uri, "file:///") && !strings.ContainsAny(uri[7:], "%?#\\") {
		p = uri[7:]
	} else {
		u, e := url.Parse(uri)
		if e != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") {
			return "", fmt.Errorf("only local file URIs are supported")
		}
		if filepath.Separator == '\\' && len(u.Path) >= 4 && u.Path[0] == '/' && u.Path[2:4] == ":/" && ((u.Path[1] >= 'A' && u.Path[1] <= 'Z') || (u.Path[1] >= 'a' && u.Path[1] <= 'z')) {
			u.Path = u.Path[1:]
		}
		p = filepath.FromSlash(u.Path)
		if !filepath.IsAbs(p) {
			return "", fmt.Errorf("absolute file URI required")
		}
	}
	real, e := eval(p)
	if e == nil {
		return real, nil
	}
	return filepath.Clean(p), nil
}

func PathFromURI(uri string) (string, error) { return pathFromURIWith(uri, filepath.EvalSymlinks) }
func NewPathResolver() *PathResolver         { return &PathResolver{cache: map[string]string{}} }
func (r *PathResolver) PathFromURI(uri string) (string, error) {
	return pathFromURIWith(uri, r.EvalSymlinks)
}

func (r *PathResolver) EvalSymlinks(p string) (string, error) {
	if strings.Contains(p, "..") {
		return filepath.EvalSymlinks(p)
	}
	clean := filepath.Clean(p)
	if hit, ok := r.cache[clean]; ok {
		return hit, nil
	}
	var real string
	if dir := filepath.Dir(clean); dir == clean {
		real = clean
	} else if runtime.GOOS != "windows" {
		parent, err := r.EvalSymlinks(dir)
		if err != nil {
			return "", err
		}
		cand := filepath.Join(parent, filepath.Base(clean))
		info, err := os.Lstat(cand)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			real = cand
		}
	}
	if real == "" {
		var err error
		real, err = filepath.EvalSymlinks(clean)
		if err != nil {
			return "", err
		}
	}
	r.cache[clean] = real
	return real, nil
}

func Prepare(ctx context.Context, root, override string, config *string, roots []string) (*Catalog, error) {
	rem := MaxRetainedText
	input, err := LoadOpenBuffers(ctx, root, override, config, nil, roots, &rem)
	if err != nil {
		return nil, err
	}
	c := &Catalog{Input: input, roots: slices.Clone(roots)}
	if _, err := c.LocalPaths(ctx, nil); err != nil {
		return c, err
	}
	return c, nil
}

func (c *Catalog) Select(file string, opened bool) (Target, bool, error) {
	sel, inc, err := selectFile(c.Input.Root, file, c.Input.Config, c.roots, opened, false)
	if err != nil || !inc {
		return Target{}, false, err
	}
	for _, t := range c.Input.Targets {
		if t.Scope == sel.scope {
			if sel.isolated {
				t.Scope = "isolated:" + file
				t.ID += ":" + t.Scope
			}
			return t, true, nil
		}
	}
	return Target{}, false, &Error{"SCOPE_UNKNOWN", "file scope is unavailable"}
}

func hasExcludedDirSegment(rel string) bool {
	rest := rel
	for {
		seg, after, more := strings.Cut(rest, "/")
		if excludedDir(seg) {
			return true
		}
		if !more {
			return false
		}
		rest = after
	}
}

func selectFile(root, file string, cfg Config, roots []string, opened, selected bool) (fileSelection, bool, error) {
	if !wt.PathWithin(root, file) || (len(roots) > 0 && Owner(roots, file) != root) {
		return fileSelection{}, false, nil
	}
	var rel string
	if filepath.Separator == '/' && len(file) > len(root) && strings.HasPrefix(file, root) {
		if root == "/" {
			rel = file[1:]
		} else if file[len(root)] == '/' {
			rel = file[len(root)+1:]
		}
	}
	if rel == "" {
		r, err := filepath.Rel(root, file)
		if err != nil {
			return fileSelection{}, false, err
		}
		rel = filepath.ToSlash(r)
	}
	owner := "root"
	if len(cfg.Scopes) != 0 {
		owner = "unassigned"
	}
	matches := 0
	for _, sc := range cfg.Scopes {
		for _, g := range sc.Include {
			if match(g, rel) {
				owner = sc.Name
				matches++
				break
			}
		}
	}
	if matches > 1 {
		return fileSelection{}, false, &Error{"SCOPE_OVERLAP", "file belongs to multiple scopes: " + rel}
	}
	excluded := hasExcludedDirSegment(rel)
	if !excluded {
		for _, g := range cfg.Exclude {
			if match(g, rel) {
				excluded = true
				break
			}
		}
	}
	return fileSelection{owner, excluded && opened}, !excluded || opened || selected, nil
}

func (c *Catalog) ScanExclusions() []string {
	out := []string{".git", "node_modules", "vendor", ".argo-ls"}
	for _, g := range c.Input.Config.Exclude {
		mid, ok1 := strings.CutPrefix(g, "**/")
		name, ok2 := strings.CutSuffix(mid, "/**")
		if ok1 && ok2 && name != "" && !strings.ContainsAny(name, "/\\*?[]{}") {
			out = append(out, name)
		}
	}
	return out
}

func (c *Catalog) LocalPaths(ctx context.Context, refs []analysis.RepositoryReference) (map[string]map[string]bool, error) {
	result := map[string]map[string]bool{}
	for _, repo := range c.Input.Config.Repositories {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		base, err := filepath.EvalSymlinks(filepath.Join(c.Input.Root, repo.Path))
		if err != nil {
			return nil, &Error{"CONFIG_INVALID", "repository mapping path is unavailable: " + repo.Path}
		}
		if !wt.PathWithin(c.Input.Root, base) {
			return nil, &Error{"CONFIG_INVALID", "repository mapping escapes root through symlink"}
		}
		key := repo.RepoURL + "\x00" + repo.TargetRevision
		if _, dup := result[key]; dup {
			return nil, &Error{"CONFIG_INVALID", "repository mapping must be unique for URL and revision"}
		}
		entries := map[string]bool{}
		result[key] = entries
		for _, ref := range refs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			clean := path.Clean(ref.Path)
			if _, exists := entries[clean]; ref.RepoURL == repo.RepoURL && ref.TargetRevision == repo.TargetRevision && !exists && !filepath.IsAbs(ref.Path) && wt.PathWithin(base, filepath.Join(base, ref.Path)) {
				resolved, e := filepath.EvalSymlinks(filepath.Join(base, ref.Path))
				entries[clean] = e == nil && wt.PathWithin(base, resolved)
			}
		}
	}
	return result, nil
}

func isSafeStaticRelPath(p string) bool {
	return p != "" &&
		!strings.Contains(p, "{{") &&
		!strings.Contains(p, "://") &&
		!strings.ContainsAny(p, "\x00\r\n\\") &&
		!strings.HasPrefix(p, "/") &&
		!filepath.IsAbs(p) &&
		filepath.VolumeName(p) == ""
}

// ResolveLocalFile resolves a single static relative file inside an explicitly
// configured repository mapping in O(1) without directory traversal or reading
// target file contents.
func (c *Catalog) ResolveLocalFile(ctx context.Context, repoURL, targetRevision, sourcePath, relPath string) (string, bool) {
	if c == nil || len(c.Input.Config.Repositories) == 0 || repoURL == "" || !isSafeStaticRelPath(relPath) {
		return "", false
	}
	if sourcePath != "" && !isSafeStaticRelPath(sourcePath) {
		return "", false
	}
	if ctx != nil && ctx.Err() != nil {
		return "", false
	}
	var matched *Repository
	for i := range c.Input.Config.Repositories {
		repo := &c.Input.Config.Repositories[i]
		if repo.RepoURL == repoURL && repo.TargetRevision == targetRevision {
			if matched != nil {
				return "", false
			}
			matched = repo
		}
	}
	if matched == nil || matched.Path == "" || filepath.IsAbs(matched.Path) {
		return "", false
	}
	root := c.Input.Root
	joinedBase := filepath.Join(root, matched.Path)
	if !wt.PathWithin(root, joinedBase) {
		return "", false
	}
	base, err := filepath.EvalSymlinks(joinedBase)
	if err != nil || !wt.PathWithin(root, base) {
		return "", false
	}
	if ctx != nil && ctx.Err() != nil {
		return "", false
	}
	var candidate string
	if sourcePath != "" {
		srcDir := filepath.Join(base, filepath.FromSlash(sourcePath))
		if !wt.PathWithin(base, srcDir) {
			return "", false
		}
		candidate = filepath.Join(srcDir, filepath.FromSlash(relPath))
	} else {
		candidate = filepath.Join(base, filepath.FromSlash(relPath))
	}
	if !wt.PathWithin(base, candidate) {
		return "", false
	}
	wt.Add(ctx, "localValueLookups", 1)
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil || !wt.PathWithin(root, resolved) || !wt.PathWithin(base, resolved) {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		return "", false
	}
	return FileURI(resolved), true
}

func (c *Catalog) File(snapshot source.Snapshot, canonical string, opened bool) (File, bool, bool, error) {
	tgt, included, err := c.Select(canonical, opened)
	if err != nil || !included {
		return File{}, included, false, err
	}
	return File{snapshot, tgt, true, canonical}, true, IsHelmTemplate(c.Input.Root, canonical, snapshot), nil
}
