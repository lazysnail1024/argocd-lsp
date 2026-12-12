package lsp

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
)

func (s *Server) handleRenderCommand(m message) *rpcErr {
	_, args, ok := parseCmd[renderArgument](m.Params, renderCmd)
	if s.renderer == nil || !ok || len(args) != 1 {
		return newRPCErr(-32602, "unsupported render command")
	}
	if s.renderBusy {
		return newRPCErr(-32803, "render-check is already running")
	}
	if _, dup := s.requests[string(m.ID)]; dup {
		return newRPCErr(-32600, "duplicate request id")
	}
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	s.requests[string(m.ID)] = pendingQuery{ctx: ctx, stop: stop}
	s.renderBusy = true
	copied, selRoots, target, rEvents, diskGen, startRenderGen := maps.Clone(s.buffers), slices.Clone(s.roots), s.override, s.ws.renderEvents(s.roots), maps.Clone(s.diskGen), s.renderGeneration
	go func() {
		var res RenderResult
		var proof *renderProof
		diskValidated := false
		req, err := renderCurrent(ctx, args[0], copied, selRoots, target, rEvents, true)
		if err == nil {
			proof = &renderProof{argument: args[0], request: req, override: target, opened: map[string]uint64{}, diskGeneration: diskGen[req.Root]}
			for uri, b := range copied {
				if path, e := workspace.PathFromURI(uri); e == nil && renderInput(req, path) {
					proof.opened[uri] = uint64(b.revision)
				}
			}
			req.Source = &workspace.RenderSourceIdentity{
				URI:      args[0].URI,
				Version:  args[0].Version,
				Revision: args[0].Revision,
				SHA256:   sha256Text(copied[args[0].URI].snapshot.Text()),
			}
			res, err = s.renderer(ctx, req)
			if err == nil {
				if !proof.diskValid(ctx, copied) {
					err = fmt.Errorf("render inputs changed while running; request a fresh render action")
				} else {
					diskValidated = true
				}
			}
		}
		sendOrDone(s.rendered, renderResponse{
			ctx:                ctx,
			id:                 m.ID,
			result:             res,
			proof:              proof,
			err:                err,
			diskValidated:      diskValidated,
			validatedRenderGen: startRenderGen,
		}, s.done)
	}()
	return nil
}

func renderConfiguration(root string, buffers map[string]buffer) (*string, error) {
	var result *string
	for uri, b := range buffers {
		if file, e := workspace.PathFromURI(uri); e == nil && file == configFile(root) {
			if b.unavailable != "" {
				return nil, fmt.Errorf("configuration buffer is unavailable")
			}
			text := b.snapshot.Text()
			if result != nil && *result != text {
				return nil, fmt.Errorf("configuration aliases disagree")
			}
			result = &text
		}
	}
	return result, nil
}

func renderSource(ctx context.Context, uri string, buffers map[string]buffer, roots []string) (string, string, bool) {
	b, ok := buffers[uri]
	path, err := workspace.PathFromURI(uri)
	root := workspace.Owner(roots, path)
	if !ok || b.unavailable != "" || err != nil || root == "" || !analysis.HelmSourceOwned(ctx, b.snapshot) {
		return root, path, false
	}
	_, err = workspace.FindChart(root, path)
	return root, path, err == nil
}

func resolveRender(ctx context.Context, uri, profile string, buffers map[string]buffer, roots []string, target string) (workspace.RenderRequest, error) {
	root, path, ok := renderSource(ctx, uri, buffers, roots)
	if !ok {
		return workspace.RenderRequest{}, fmt.Errorf("render requires an owned open chart source inside the workspace")
	}
	cfg, err := renderConfiguration(root, buffers)
	if err != nil {
		return workspace.RenderRequest{}, err
	}
	return workspace.ResolveRenderRequest(ctx, workspace.RenderOptions{
		Root:    root,
		File:    path,
		Profile: profile,
		Target:  target,
		Config:  cfg,
		Roots:   roots,
	})
}

func renderAction(req workspace.RenderRequest, arg renderArgument) codeActionItem {
	title := "Render chart and check Argo CD (saved files)"
	if req.Profile != "" {
		title = "Render profile " + req.Profile + " and check Argo CD (saved files)"
	}
	return codeActionItem{
		Title: title,
		Kind:  "source",
		Command: &lspCommand{
			Title:     title,
			Command:   renderCmd,
			Arguments: []any{arg},
		},
	}
}

func renderActions(ctx context.Context, uri string, buffers map[string]buffer, roots []string, target string, events map[string]uint64) []any {
	root, _, ok := renderSource(ctx, uri, buffers, roots)
	if !ok {
		return nil
	}
	cfg, err := renderConfiguration(root, buffers)
	if err != nil {
		return nil
	}
	catalog, err := workspace.Prepare(ctx, root, target, cfg, roots)
	if err != nil {
		return nil
	}
	b := buffers[uri]
	var actions []any
	for _, name := range append([]string{""}, slices.Sorted(maps.Keys(catalog.Input.Config.RenderProfiles))...) {
		if req, err := resolveRender(ctx, uri, name, buffers, roots, target); err == nil {
			actions = append(actions, renderAction(req, renderArgument{uri, b.version, uint64(b.revision), events[root], name, req.Fingerprint}))
		}
	}
	return actions
}

func renderInput(req workspace.RenderRequest, file string) bool {
	var info os.FileInfo
	return wt.PathWithin(req.Chart, file) || file == configFile(req.Root) || slices.ContainsFunc(req.Inputs, func(in workspace.RenderFileIdentity) bool {
		if in.Path == file {
			return true
		}
		if info == nil {
			info, _ = os.Stat(file)
		}
		other, _ := os.Stat(in.Path)
		return info != nil && other != nil && os.SameFile(info, other)
	})
}

func renderInputsSaved(ctx context.Context, req workspace.RenderRequest, buffers map[string]buffer) error {
	for uri, opened := range buffers {
		if file, err := workspace.PathFromURI(uri); err == nil && renderInput(req, file) {
			if text, err := workspace.ReadFile(ctx, file); err != nil || opened.unavailable != "" || text != opened.snapshot.Text() {
				return fmt.Errorf("save all open chart, configuration and selected values files before render-check: %s", file)
			}
		}
	}
	return nil
}

func renderCurrent(ctx context.Context, arg renderArgument, buffers map[string]buffer, roots []string, target string, events map[string]uint64, requireSaved bool) (workspace.RenderRequest, error) {
	b, ok := buffers[arg.URI]
	path, e := workspace.PathFromURI(arg.URI)
	root := workspace.Owner(roots, path)
	if !ok || e != nil || root == "" || b.version != arg.Version || uint64(b.revision) != arg.Revision || events[root] != arg.RootEvent {
		return workspace.RenderRequest{}, fmt.Errorf("render action is stale; request it again")
	}
	req, err := resolveRender(ctx, arg.URI, arg.Profile, buffers, roots, target)
	if err != nil {
		return workspace.RenderRequest{}, fmt.Errorf("render action is stale: %v", err)
	}
	if requireSaved {
		if err := renderInputsSaved(ctx, req, buffers); err != nil {
			return workspace.RenderRequest{}, err
		}
	}
	if req.Fingerprint != arg.Fingerprint {
		return workspace.RenderRequest{}, fmt.Errorf("render action is stale; inputs changed, request it again")
	}
	return req, nil
}

func (proof *renderProof) stateValid(ctx context.Context, buffers map[string]buffer, roots []string, target string, events, disk map[string]uint64) bool {
	if proof == nil || ctx.Err() != nil || proof.override != target {
		return false
	}
	cur := slices.Clone(roots)
	slices.Sort(cur)
	path, err := workspace.PathFromURI(proof.argument.URI)
	if !slices.Equal(cur, proof.request.Roots) || err != nil || workspace.Owner(roots, path) != proof.request.Root || events[proof.request.Root] != proof.argument.RootEvent || disk[proof.request.Root] != proof.diskGeneration {
		return false
	}
	for uri, rev := range proof.opened {
		b, open := buffers[uri]
		if !open || uint64(b.revision) != rev {
			return false
		}
	}
	return true
}

func (proof *renderProof) diskValid(ctx context.Context, buffers map[string]buffer) bool {
	if proof == nil || ctx.Err() != nil {
		return false
	}
	if renderInputsSaved(ctx, proof.request, buffers) != nil {
		return false
	}
	return proof.request.Revalidate(ctx) == nil
}

func (proof *renderProof) valid(ctx context.Context, buffers map[string]buffer, roots []string, target string, events, disk map[string]uint64) bool {
	return proof.stateValid(ctx, buffers, roots, target, events, disk) && proof.diskValid(ctx, buffers)
}
