package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func explainCompatibility(ctx context.Context, analyzer *analysis.CompatibilityAnalyzer, m message, previous completed, buffers map[string]buffer, roots []string, override string, trace io.Writer) (*analysis.CompatibilityReport, string, completed, error) {
	var input completed
	uri := queryURI(m)
	b, opened := buffers[uri]
	if !opened || b.unavailable != "" {
		return nil, "", input, analysis.Refuse("INPUT_UNAVAILABLE", "compatibility explanation requires an accepted open buffer")
	}
	path, err := workspace.PathFromURI(uri)
	if err != nil {
		return nil, "", input, err
	}
	root := workspace.Owner(roots, path)
	if root == "" {
		return nil, "", input, analysis.Refuse("OUTSIDE_WORKSPACE", "document is outside the roots supplied by the client")
	}
	config, err := renderConfiguration(root, buffers)
	if err != nil {
		return nil, "", input, err
	}
	catalog, err := workspace.Prepare(ctx, root, override, config, roots)
	if err != nil {
		return nil, "", input, err
	}
	file, included, skipped, err := catalog.File(b.snapshot, path, true)
	if err != nil {
		return nil, "", input, err
	}
	if !included {
		return nil, "", input, analysis.Refuse("OUTSIDE_WORKSPACE", "document has no owning workspace target")
	}
	checked, reused := findCachedCheck(ctx, previous, b.snapshot, file.Target)
	if skipped {
		checked = analysis.Result{Incomplete: true}
	} else if !reused {
		checked, err = analyzer.Analyze(ctx, b.snapshot)
		if err != nil {
			return nil, "", input, err
		}
	}
	cfgSrc := "disk-or-defaults"
	if config != nil {
		cfgSrc = "buffer"
	}
	identity := inputIdentity{
		Source:        "buffer",
		URI:           uri,
		Version:       b.version,
		Revision:      uint64(b.snapshot.Revision()),
		SHA256:        sha256Text(b.snapshot.Text()),
		ConfigHash:    file.Target.ConfigHash,
		ConfigSource:  cfgSrc,
		TargetVersion: file.Target.Version,
		TargetSource:  file.Target.Source,
	}
	report, _, msg, err := analyzer.Explain(ctx, checked, file.Target.Version, root, file.Target.Scope, identity, skipped, trace)
	if err != nil {
		return nil, "", input, err
	}
	input.scopes = []scopeResult{{
		checked:   map[source.URI]analysis.Result{b.snapshot.URI(): checked},
		root:      root,
		scope:     file.Target.Scope,
		files:     []workspace.File{file},
		documents: checked.Documents,
		options:   analysis.DomainOptions{},
	}}
	return report, msg, input, nil
}

func explainActions(p rpcParams, buffers map[string]buffer, roots []string) []any {
	b, opened := buffers[p.TextDocument.URI]
	path, err := workspace.PathFromURI(p.TextDocument.URI)
	if !opened || b.unavailable != "" || err != nil || workspace.Owner(roots, path) == "" {
		return nil
	}
	result := []any{}
	arg := explainArgument{p.TextDocument.URI, b.version, uint64(b.snapshot.Revision()), p.Range.Start}
	for _, spec := range [][3]string{
		{"source.argocd.explainAnalysis", "Explain current Argo CD analysis", explainCmd},
		{"source.argocd.explainCompatibility", "Explain Argo CD compatibility candidates", compatCmd},
	} {
		if len(p.Context.Only) == 0 || slices.ContainsFunc(p.Context.Only, func(k string) bool { return spec[0] == k || strings.HasPrefix(spec[0], k+".") }) {
			result = append(result, codeActionItem{
				Title: spec[1],
				Kind:  spec[0],
				Command: &lspCommand{
					Title:     spec[1],
					Command:   spec[2],
					Arguments: []explainArgument{arg},
				},
			})
		}
	}
	return result
}

func explainRequest(m message, buffers map[string]buffer) (message, *analysis.Refusal, bool) {
	out := m
	cmd, args, ok := parseCmd[explainArgument](m.Params, explainCmd, compatCmd)
	if !ok {
		return out, nil, false
	}
	if len(args) != 1 {
		return out, analysis.Refuse("INPUT_UNAVAILABLE", "explain analysis requires one current document argument"), true
	}
	arg := args[0]
	b, opened := buffers[arg.URI]
	if !opened || b.unavailable != "" || b.version != arg.Version || uint64(b.snapshot.Revision()) != arg.Revision {
		return out, analysis.Refuse("STALE_INPUT", "analysis explanation action is stale; request it again"), true
	}
	var payload textDocumentPosParams
	payload.TextDocument.URI = arg.URI
	payload.Position = arg.Position
	params, err := json.Marshal(payload)
	if err != nil {
		return out, analysis.ExplainRefusal(err), true
	}
	out.Method = analysisStatusM
	if cmd == compatCmd {
		out.Method = compatibilityM
	}
	out.Params = params
	return out, nil, true
}

func (s *workspaceIndex) explainAnalysis(ctx context.Context, m message, input *completed, buffers map[string]buffer, roots []string, canEdit bool, candReport *referenceCandidatesReport, candMsg string) (analysisStatusReport, string) {
	reasons := []*analysis.Refusal{}
	ops := []operationStatus{}
	opLines := []string{}
	id := inputIdentity{Source: "disk"}
	rootPath, scope, phase, docComp, wsComp := "", "", "pending", false, false
	addOp := func(name string, allowed bool, ref *analysis.Refusal, count int, hasCount bool) {
		op := operationStatus{Operation: name, Allowed: allowed}
		if ref != nil {
			op.ReasonCode, op.Message, op.NextStep = ref.ReasonCode, ref.Message, ref.NextStep
			if len(ref.RelatedLocations) > 0 {
				op.RelatedLocations = ref.RelatedLocations
			}
		}
		if hasCount {
			c := count
			op.ResultCount = &c
		}
		ops = append(ops, op)
		if allowed {
			if hasCount {
				opLines = append(opLines, fmt.Sprintf("%s: available for this input and selection (%d locations)", name, count))
			} else {
				opLines = append(opLines, name+": available for this input and selection")
			}
		} else if ref != nil {
			opLines = append(opLines, name+": "+ref.ReasonCode+" \u2014 "+ref.Message+" "+ref.NextStep)
			for _, loc := range ref.RelatedLocations {
				opLines = append(opLines, "Affected file: "+loc.URI)
			}
		}
	}
	build := func() (analysisStatusReport, string) {
		out := analysisStatusReport{
			Root:                rootPath,
			Roots:               slices.Clone(roots),
			Scope:               scope,
			Phase:               phase,
			InputIdentity:       id,
			Completeness:        completenessStatus{Document: docComp, Workspace: wsComp},
			Reasons:             reasons,
			Operations:          ops,
			ReferenceCandidates: candReport,
		}
		lines := []string{
			fmt.Sprintf("Argo CD analysis \u2014 %s input, version %d", id.Source, id.Version),
			fmt.Sprintf("Root: %s\nScope: %s\nPhase: %s", rootPath, scope, phase),
			fmt.Sprintf("Current document complete: %t; workspace scope complete: %t", docComp, wsComp),
		}
		if candMsg != "" {
			lines = append(lines, candMsg)
		}
		for _, r := range reasons {
			lines = append(lines, r.ReasonCode+": "+r.Message+" "+r.NextStep)
		}
		return out, strings.Join(append(lines, opLines...), "\n")
	}
	params, ok := parseParams(m.Params)
	if !ok {
		reasons = append(reasons, analysis.Refuse("INPUT_UNAVAILABLE", "invalid analysis status params"))
		return build()
	}
	uri := params.TextDocument.URI
	if path, err := workspace.PathFromURI(uri); err == nil {
		rootPath = workspace.Owner(roots, path)
	}
	id.URI = uri
	if b, opened := buffers[uri]; opened {
		id.Source, id.Version, id.Revision, id.SHA256 = "buffer", b.version, uint64(b.revision), sha256Text(b.snapshot.Text())
	}
	for _, sc := range input.scopes {
		if checked, found := sc.checked[source.URI(uri)]; found {
			rootPath, scope, docComp, wsComp = sc.root, sc.scope, !checked.Incomplete && input.err == nil, sc.options.Complete && !input.documentOnly
			target := inputTarget(*input, uri)
			_, _, cfgOpen := findBufferPath(buffers, configFile(sc.root))
			cfgSrc := "disk-or-defaults"
			if cfgOpen {
				cfgSrc = "buffer"
			}
			id.ConfigHash, id.TargetVersion, id.TargetSource, id.ConfigSource = target.ConfigHash, target.Version, target.Source, cfgSrc
			if !wsComp {
				addOp("references", false, incompleteScopeReason(scope), 0, false)
			} else if full, err := s.completeQueryScope(ctx, input, uri); err != nil {
				addOp("references", false, analysis.ExplainRefusal(err), 0, false)
			} else if locs, lim := analysis.ReferencesExplained(full.documents, full.options, uri, params.Position, false); lim != nil {
				addOp("references", false, lim, 0, false)
			} else {
				addOp("references", true, nil, len(locs), true)
			}
			break
		}
	}
	phase = s.analysisPhase(ctx, rootPath, wsComp)
	if rootPath == "" {
		reasons = append(reasons, analysis.Refuse("OUTSIDE_WORKSPACE", "document is outside the roots supplied by the client"))
	} else if input.err != nil {
		reasons = append(reasons, analysis.ExplainRefusal(input.err))
	} else if !docComp {
		reasons = append(reasons, analysis.Refuse("INPUT_UNAVAILABLE", "the current document has not completed independent analysis"))
	}
	if !wsComp {
		reasons = append(reasons, incompleteScopeReason(scope))
		if strings.HasPrefix(scope, "isolated:") {
			phase = "isolated"
		}
	}
	answer, _, _, _ := s.renameRequest(ctx, message{ID: m.ID, Method: "textDocument/prepareRename", Params: m.Params}, input, buffers, canEdit)
	ref := input.refusal
	if answer == nil && ref == nil {
		ref = analysis.Refuse("NOT_RENAME_TARGET", "position is not a supported rename binding")
	}
	addOp("rename", answer != nil, ref, 0, false)
	return build()
}

func incompleteScopeReason(scope string) *analysis.Refusal {
	if strings.HasPrefix(scope, "isolated:") {
		return analysis.Refuse("ISOLATED_DOCUMENT", "excluded documents receive independent analysis without entering the workspace index")
	}
	return analysis.Refuse("INDEX_INCOMPLETE", "selected workspace scope is not completely analyzed; absence of references is unproved")
}

func (s *workspaceIndex) analysisPhase(ctx context.Context, rootPath string, complete bool) string {
	if complete {
		return "complete"
	}
	if s.queryReadLock(ctx) != nil {
		return "cancelled"
	}
	defer s.mu.RUnlock()
	root := s.roots[rootPath]
	if root == nil || root.catalog == nil {
		return "acquisition"
	}
	if root.err != nil {
		return "incomplete"
	}
	if !root.discovered || !root.scanComplete {
		return "discovery"
	}
	if root.pending != 0 {
		return "analysis"
	}
	return "incomplete"
}
