package workspace

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
)

func FindChart(root, file string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	root, err = filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", err
	}
	cand := file
	if !filepath.IsAbs(file) {
		cand = filepath.Join(root, file)
	}
	file, err = filepath.EvalSymlinks(cand)
	if err != nil {
		return "", err
	}
	if !wt.PathWithin(root, file) {
		return "", fmt.Errorf("chart input must stay inside source root")
	}
	info, err := os.Stat(file)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		file = filepath.Dir(file)
	}
	for dir, more := file, true; more && wt.PathWithin(root, dir); dir, more = filepath.Dir(dir), dir != root {
		st, e := os.Stat(filepath.Join(dir, "Chart.yaml"))
		if e == nil && st.Mode().IsRegular() {
			return dir, nil
		}
	}
	return "", fmt.Errorf("no ancestor Chart.yaml inside source root; select --chart or --root")
}

func validateRenderArguments(release, namespace, kube string, apis []string) error {
	bad := func(s string) bool { return strings.HasPrefix(s, "-") || strings.ContainsAny(s, "\x00\r\n") }
	if bad(release) || bad(namespace) || bad(kube) || slices.ContainsFunc(apis, bad) {
		return fmt.Errorf("render arguments must be literal values, not options")
	}
	return nil
}

func ResolveRenderRequest(ctx context.Context, options RenderOptions) (RenderRequest, error) {
	req := RenderRequest{
		Profile:     options.Profile,
		APIVersions: []string{},
		ValuesFiles: []RenderFileIdentity{},
		Inputs:      []RenderFileIdentity{},
		Links:       map[string]string{},
	}
	catalog, err := Prepare(ctx, options.Root, options.Target, options.Config, options.Roots)
	if err != nil {
		return req, err
	}
	req.Root, req.Roots = catalog.Input.Root, slices.Clone(options.Roots)
	slices.Sort(req.Roots)
	resolve := func(p string) (string, error) {
		if !filepath.IsAbs(p) {
			p = filepath.Join(req.Root, p)
		}
		evaled, err := filepath.EvalSymlinks(p)
		if err != nil {
			return "", err
		}
		resolved, err := filepath.Abs(evaled)
		if err != nil {
			return "", err
		}
		if !wt.PathWithin(req.Root, resolved) || (len(options.Roots) > 0 && Owner(options.Roots, resolved) != req.Root) {
			return "", fmt.Errorf("render inputs must stay inside source root")
		}
		if info, e := os.Lstat(p); e == nil && info.Mode()&os.ModeSymlink != 0 {
			req.Links[p] = resolved
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return resolved, nil
	}
	if options.File != "" {
		req.File, err = resolve(options.File)
		if err != nil {
			return req, err
		}
	}
	prof := RenderProfile{options.Chart, options.Values, options.ReleaseName, options.Namespace, options.KubeVersion, options.APIVersions}
	if options.Profile != "" {
		p, ok := catalog.Input.Config.RenderProfiles[options.Profile]
		if !ok {
			return req, fmt.Errorf("unknown render profile %q", options.Profile)
		}
		prof = p
	}
	if prof.Chart == "" {
		prof.Chart, err = FindChart(req.Root, cmp.Or(req.File, req.Root))
		if err != nil {
			return req, err
		}
	}
	req.Chart, err = resolve(prof.Chart)
	if err != nil {
		return req, err
	}
	if req.File != "" {
		nearest, e := FindChart(req.Root, req.File)
		if e != nil || nearest != req.Chart {
			return req, fmt.Errorf("render profile/chart must match the selected source's nearest owned chart")
		}
	}
	if _, e := ReadFile(ctx, filepath.Join(req.Chart, "Chart.yaml")); e != nil {
		return req, fmt.Errorf("chart metadata is unavailable: %v", e)
	}
	sel, included, e := selectFile(req.Root, cmp.Or(req.File, filepath.Join(req.Chart, "Chart.yaml")), catalog.Input.Config, options.Roots, false, true)
	if e != nil || !included {
		return req, fmt.Errorf("selected render source has no owning scope")
	}
	if options.Scope != "" && options.Scope != sel.scope {
		return req, fmt.Errorf("FILE_SCOPE_MISMATCH: selected chart/source belongs to scope %s", sel.scope)
	}
	for _, tgt := range catalog.Input.Targets {
		if tgt.Scope == sel.scope || (sel.scope == "" && len(catalog.Input.Targets) == 1) {
			req.Target = tgt
		}
	}
	if req.Target.Version == "" {
		return req, fmt.Errorf("select exactly one source scope with --file or --scope")
	}
	req.ReleaseName = cmp.Or(prof.ReleaseName, "argo-ls")
	req.Namespace = cmp.Or(prof.Namespace, "default")
	req.KubeVersion = cmp.Or(prof.KubeVersion, "1.31.0")
	req.APIVersions = append(req.APIVersions, prof.APIVersions...)
	if err := validateRenderArguments(req.ReleaseName, req.Namespace, req.KubeVersion, req.APIVersions); err != nil {
		return req, err
	}
	identities, totalBytes, visited := map[string]RenderFileIdentity{}, 0, map[string]bool{}
	acquire := func(p string) (RenderFileIdentity, error) {
		canonical, err := resolve(p)
		if err != nil {
			return RenderFileIdentity{}, err
		}
		if prev, ok := identities[canonical]; ok {
			return prev, nil
		}
		if len(identities) >= 10000 {
			return RenderFileIdentity{}, fmt.Errorf("render input exceeds 10000 files")
		}
		text, err := ReadFile(ctx, canonical)
		if err != nil {
			return RenderFileIdentity{}, err
		}
		totalBytes += len(text)
		if totalBytes > MaxRetainedText {
			return RenderFileIdentity{}, fmt.Errorf("render inputs exceed 128 MiB")
		}
		id := RenderFileIdentity{canonical, wt.SHA256Hex([]byte(text))}
		identities[canonical] = id
		return id, nil
	}
	var walk func(string) error
	walk = func(dir string) error {
		canonical, err := resolve(dir)
		if err != nil {
			return err
		}
		if visited[canonical] {
			return fmt.Errorf("cyclic or repeated chart directory link")
		}
		visited[canonical] = true
		return filepath.WalkDir(canonical, func(p string, entry fs.DirEntry, walkErr error) error {
			if e := cmp.Or(ctx.Err(), walkErr); e != nil {
				return e
			}
			if entry.Type()&os.ModeSymlink != 0 {
				target, err := resolve(p)
				if err != nil {
					return err
				}
				st, err := os.Stat(target)
				if err != nil {
					return err
				}
				if st.IsDir() {
					return walk(target)
				}
			}
			if !entry.IsDir() {
				if _, err := acquire(p); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := walk(req.Chart); err != nil {
		return req, err
	}
	req.ValuesFiles = make([]RenderFileIdentity, len(prof.Values))
	for i, v := range prof.Values {
		id, err := acquire(v)
		if err != nil {
			return req, err
		}
		req.ValuesFiles[i] = id
	}
	cfgFile := filepath.Join(req.Root, ".argocd-ls.yaml")
	_, cfgStatErr := os.Lstat(cfgFile)
	if cfgStatErr != nil && !os.IsNotExist(cfgStatErr) {
		return req, cfgStatErr
	}
	if cfgStatErr == nil {
		if _, err := acquire(cfgFile); err != nil {
			return req, err
		}
	}
	for _, id := range identities {
		req.Inputs = append(req.Inputs, id)
	}
	slices.SortFunc(req.Inputs, func(a, b RenderFileIdentity) int { return cmp.Compare(a.Path, b.Path) })
	rawReq, err := json.Marshal(req)
	if err != nil {
		return req, err
	}
	req.Fingerprint, req.Options = wt.SHA256Hex(rawReq), options
	req.Options.Root, req.Options.File, req.Options.Config = req.Root, req.File, nil
	return req, ctx.Err()
}

func (request RenderRequest) Revalidate(ctx context.Context) error {
	cur, err := ResolveRenderRequest(ctx, request.Options)
	if err != nil {
		return fmt.Errorf("render inputs changed: %w", err)
	}
	if cur.Fingerprint != request.Fingerprint {
		return fmt.Errorf("render inputs changed; request a fresh render action")
	}
	return nil
}
