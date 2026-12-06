package lsp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func fixRequest(ctx context.Context, m message, latest completed, buffers map[string]buffer, epoch uint64, canEdit bool, roots []string, override string, events map[string]uint64) (any, int, string) {
	if p, ok := parseParams(m.Params); m.Method == "codeAction/resolve" && ok {
		if _, args, ok := parseCmd[renderArgument](p.Command, renderCmd); ok {
			if len(args) != 1 {
				return nil, -32602, "invalid render action"
			}
			req, err := renderCurrent(ctx, args[0], buffers, roots, override, events, false)
			if err != nil {
				return nil, -32801, fmt.Sprint(err)
			}
			return renderAction(req, args[0]), 0, ""
		}
	}
	if res, st, msg, handled := pinRequest(ctx, m, latest, buffers, epoch, canEdit, roots, override); handled {
		return res, st, msg
	}
	if m.Method == "textDocument/codeAction" {
		if !canEdit {
			return []any{}, 0, ""
		}
		if latest.epoch != epoch || latest.err != nil {
			return nil, -32801, "analysis changed"
		}
		p, ok := parseParams(m.Params)
		if !ok {
			return nil, -32602, "invalid codeAction params"
		}
		b, ok := buffers[p.TextDocument.URI]
		if !ok {
			return []any{}, 0, ""
		}
		actions := append([]any{}, renderActions(ctx, p.TextDocument.URI, buffers, roots, override, events)...)
		for _, sc := range latest.scopes {
			for _, doc := range sc.documents {
				if span, err := spanFromRange(doc.Snapshot, p.Range); string(doc.Snapshot.URI()) == p.TextDocument.URI && err == nil {
					for _, fix := range analysis.FixCandidatesInRange(ctx, doc, sc.documents, sc.options, span) {
						r := fix.Plan.Replacements[0]
						if r.Span.Start <= span.End && r.Span.End >= span.Start {
							data := fixData{
								URI:         p.TextDocument.URI,
								Revision:    uint64(b.snapshot.Revision()),
								Target:      doc.Target,
								InputTarget: inputTarget(latest, p.TextDocument.URI),
								FixCode:     fix.Code,
								Start:       r.Span.Start,
								End:         r.Span.End,
								NewText:     r.NewText,
							}
							actions = append(actions, codeActionItem{Title: fix.Title, Kind: "quickfix", Data: &data})
						}
					}
				}
			}
		}
		return actions, 0, ""
	}
	if m.Method == "codeAction/resolve" {
		var action codeActionItem
		env, ok := parseParams(m.Params)
		if json.Unmarshal(m.Params, &action) != nil || !ok {
			return nil, -32602, "invalid action"
		}
		data := env.Data
		b, ok := buffers[data.URI]
		if !canEdit || !ok || data.InputTarget != inputTarget(latest, data.URI) || latest.epoch != epoch || latest.err != nil || data.Revision != uint64(b.snapshot.Revision()) {
			return nil, -32801, "code action is stale"
		}
		for _, sc := range latest.scopes {
			for _, doc := range sc.documents {
				if string(doc.Snapshot.URI()) == data.URI && doc.Target == data.Target {
					for _, fix := range analysis.ResolveFix(ctx, doc, sc.documents, sc.options, source.Span{Start: data.Start, End: data.End}, data.FixCode, data.NewText) {
						if r := fix.Plan.Replacements[0]; fix.Code == data.FixCode && r.Span.Start == data.Start && r.Span.End == data.End && r.NewText == data.NewText {
							action.Edit = &workspaceEdit{
								DocumentChanges: []textDocumentEdit{docChange(data.URI, b.version, replacementEdit(doc.Snapshot, r.Span, r.NewText))},
							}
							return action, 0, ""
						}
					}
				}
			}
		}
		return nil, -32801, "action is no longer safe"
	}
	return nil, 0, ""
}

func pinRequest(ctx context.Context, m message, latest completed, buffers map[string]buffer, epoch uint64, canEdit bool, roots []string, override string) (any, int, string, bool) {
	p, ok := parseParams(m.Params)
	uri := p.TextDocument.URI
	if m.Method == "codeAction/resolve" {
		uri = p.Data.URI
	}
	file, err := workspace.PathFromURI(uri)
	if !ok || (m.Method == "codeAction/resolve" && p.Data.FixCode != "FIX_PIN_VERSION") || err != nil || filepath.Base(file) != ".argocd-ls.yaml" {
		return nil, 0, "", false
	}
	b, open := buffers[uri]
	if !canEdit || !open {
		if m.Method == "codeAction/resolve" {
			return nil, -32801, "configuration is no longer open for versioned editing", true
		}
		return []any{}, 0, "", true
	}
	if latest.epoch != epoch || latest.err != nil {
		return nil, -32801, "analysis changed", true
	}
	if m.Method == "codeAction/resolve" && (p.Data.Epoch != latest.editGeneration || p.Data.Revision != uint64(b.snapshot.Revision())) {
		return nil, -32801, "pin action is stale", true
	}
	idx := slices.IndexFunc(latest.inputs, func(in workspace.Input) bool { return in.Root == filepath.Dir(file) })
	if idx < 0 {
		return []any{}, 0, "", true
	}
	actions := []any{}
	for _, pin := range workspace.Pins(ctx, latest.inputs[idx], b.snapshot) {
		r := pin.Plan.Replacements[0]
		span, spanErr := spanFromRange(b.snapshot, p.Range)
		if (m.Method == "textDocument/codeAction" && (spanErr != nil || pin.Selection.Start > span.End || pin.Selection.End < span.Start)) || (m.Method != "textDocument/codeAction" && (p.Data.Target != pin.Version || p.Data.Start != r.Span.Start || p.Data.End != r.Span.End || p.Data.NewText != r.NewText)) {
			continue
		}
		next, err := edit.Apply(b.snapshot, b.snapshot.Revision()+1, pin.Plan)
		if err != nil {
			continue
		}
		copied := maps.Clone(buffers)
		var schemas *analysis.SchemaCache
		copied[uri] = buffer{snapshot: next, version: b.version, revision: next.Revision()}
		if latest.incremental != nil {
			schemas = latest.incremental.schemas
		}
		if after := analyze(ctx, epoch, roots, copied, override, completed{}, false, "", schemas); ctx.Err() != nil || after.err != nil || !pinSafe(latest, after, filepath.Dir(file), pin) {
			continue
		}
		if m.Method == "textDocument/codeAction" {
			data := fixData{
				URI:      uri,
				Epoch:    latest.editGeneration,
				Revision: uint64(b.snapshot.Revision()),
				Target:   pin.Version,
				FixCode:  "FIX_PIN_VERSION",
				Start:    r.Span.Start,
				End:      r.Span.End,
				NewText:  r.NewText,
			}
			actions = append(actions, codeActionItem{
				Title: "Pin " + pin.Scope + " to " + pin.Version,
				Kind:  "quickfix",
				Data:  &data,
			})
		} else {
			var action codeActionItem
			_ = json.Unmarshal(m.Params, &action)
			action.Edit = &workspaceEdit{
				DocumentChanges: []textDocumentEdit{docChange(uri, b.version, replacementEdit(b.snapshot, r.Span, r.NewText))},
			}
			return action, 0, "", true
		}
	}
	if m.Method == "codeAction/resolve" {
		return nil, -32801, "pin action is no longer safe", true
	}
	return actions, 0, "", true
}

func pinSafe(before, after completed, root string, pin workspace.Pin) bool {
	for _, res := range []completed{before, after} {
		found := false
		for _, sc := range res.scopes {
			if sc.root == root && (pin.Root || sc.scope == pin.Scope) {
				found = true
				if !sc.options.Complete {
					return false
				}
			}
		}
		if !found {
			return false
		}
	}
	counts := map[string]int{}
	for i, res := range []completed{before, after} {
		delta := -1
		if i == 0 {
			delta = 1
		}
		for _, p := range res.publications {
			for _, d := range p.diagnostics {
				if d.Severity == 1 {
					k := d.URI + "\n" + d.Code + "\n" + d.Message
					counts[k] += delta
					if counts[k] < 0 {
						return false
					}
				}
			}
		}
	}
	idx := slices.IndexFunc(after.inputs, func(in workspace.Input) bool { return in.Root == root })
	if idx < 0 {
		return false
	}
	in := after.inputs[idx]
	if pin.Root {
		return in.Config.TargetVersion == pin.Version
	}
	return slices.ContainsFunc(in.Config.Scopes, func(s workspace.Scope) bool { return s.Name == pin.Scope && s.TargetVersion == pin.Version })
}

func (s *workspaceIndex) renameRequest(ctx context.Context, m message, input *completed, buffers map[string]buffer, canEdit bool) (any, int, string, bool) {
	if !canEdit {
		ref := analysis.Refuse("CLIENT_CAPABILITY_MISSING", "client does not support versioned documentChanges")
		input.refusal = ref
		return nil, -32602, ref.Message, false
	}
	params, ok := parseParams(m.Params)
	if !ok {
		return nil, -32602, "invalid rename parameters", false
	}
	b, exists := buffers[params.TextDocument.URI]
	if !exists || b.unavailable != "" || input.err != nil {
		ref := analysis.Refuse("INPUT_UNAVAILABLE", "rename requires the current accepted open document")
		input.refusal = ref
		return nil, -32801, ref.Message, false
	}
	for _, sc := range input.scopes {
		for _, doc := range sc.documents {
			if string(doc.Snapshot.URI()) == params.TextDocument.URI && doc.Snapshot.Revision() == b.snapshot.Revision() && analysis.SourceRefRenamePosition(doc, params.Position) {
				target, err := analysis.PrepareSourceRefRename(ctx, doc, params.Position)
				var plan edit.Plan
				if err == nil {
					if m.Method == "textDocument/prepareRename" {
						return target, 0, "", true
					}
					plan, err = analysis.RenameSourceRef(ctx, doc, params.Position, params.NewName)
				}
				if err != nil {
					input.refusal = analysis.ExplainRefusal(err)
					if m.Method == "textDocument/prepareRename" {
						return nil, 0, "", true
					}
					return nil, -32602, err.Error(), true
				}
				edits := make([]analysis.TextEdit, len(plan.Replacements))
				for i, r := range plan.Replacements {
					edits[i] = replacementEdit(b.snapshot, r.Span, r.NewText)
				}
				return workspaceEdit{DocumentChanges: []textDocumentEdit{docChange(params.TextDocument.URI, b.version, edits...)}}, 0, "", true
			}
		}
	}
	ans, code, why := s.projectRenameRequest(ctx, m, input, buffers, params)
	return ans, code, why, false
}

func (s *workspaceIndex) projectRenameRequest(ctx context.Context, m message, input *completed, buffers map[string]buffer, params rpcParams) (any, int, string) {
	ans, err := s.runProjectRename(ctx, m, input, buffers, params)
	if err != nil {
		input.refusal = analysis.ExplainRefusal(err)
		if m.Method == "textDocument/prepareRename" {
			return nil, 0, ""
		}
		return nil, -32602, err.Error()
	}
	return ans, 0, ""
}

func (s *workspaceIndex) runProjectRename(ctx context.Context, m message, input *completed, buffers map[string]buffer, params rpcParams) (any, error) {
	if len(input.scopes) == 1 && strings.HasPrefix(input.scopes[0].scope, "isolated:") {
		return nil, analysis.Refuse("ISOLATED_DOCUMENT", "excluded documents cannot authorize cross-resource rename")
	}
	if input.queryProof == nil || input.queryProof.catalog == nil || len(input.scopes) != 1 {
		return nil, analysis.Refuse("INDEX_INCOMPLETE", "Project rename requires a ready configured scope")
	}
	if input.scopes[0].options.ControlPlaneNamespace == "" {
		return nil, analysis.Refuse("TARGET_UNKNOWN", "Project rename requires an explicit controlPlaneNamespace")
	}
	if input.scopes[0].options.ReferencePolicy != "closed" {
		return nil, analysis.Refuse("REFERENCE_SCOPE_OPEN", "Project rename requires an intentionally closed reference scope")
	}
	scope, err := s.completeQueryScope(ctx, input, params.TextDocument.URI)
	if err != nil {
		return nil, err
	}
	target, err := analysis.PrepareProjectRename(ctx, scope.documents, scope.options, params.TextDocument.URI, params.Position)
	if err != nil {
		return nil, err
	}
	byPath, ambiguous := make(map[string]buffer, len(buffers)), map[string]bool{}
	for u, b := range buffers {
		if p, e := workspace.PathFromURI(u); e == nil {
			b.uri = u
			ambiguous[p], byPath[p] = ambiguous[p] || byPath[p].uri != "", b
		}
	}
	full, analyzer := map[string][]analysis.Document{}, newAnalyzer(s.schemas, scope.documents)
	for _, uri := range target.URIs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path, err := workspace.PathFromURI(uri)
		if err != nil {
			return nil, err
		}
		b, opened := byPath[path]
		if ambiguous[path] {
			return nil, analysis.Refuse("AMBIGUOUS_BINDING", "multiple open spellings prevent a unique document-version proof")
		}
		if !opened || b.unavailable != "" {
			return nil, analysis.Refuse("AFFECTED_FILE_NOT_OPEN", "every affected Project file must be open with an accepted client version", analysis.Location{URI: uri})
		}
		if sha256.Sum256([]byte(b.snapshot.Text())) != input.queryProof.hashes[canonURI(path)] {
			return nil, analysis.Refuse("STALE_INPUT", "affected input changed during scope acquisition")
		}
		file, inc, skipped, e := input.queryProof.catalog.File(b.snapshot, path, true)
		if e != nil || !inc || skipped || file.Target.Scope != scope.scope {
			return nil, analysis.Refuse("STALE_INPUT", "affected input no longer belongs to the selected scope")
		}
		checked, e := analyzer.Analyze(ctx, b.snapshot, file.Target.Version)
		if e != nil || checked.Incomplete {
			return nil, analysis.Refuse("INDEX_INCOMPLETE", "an affected Project file cannot be completely analyzed")
		}
		full[path] = checked.Documents
		for i := range scope.files {
			if scope.files[i].Path == path {
				scope.files[i] = file
			}
		}
	}
	documents, replaced := []analysis.Document{}, map[string]bool{}
	for _, doc := range scope.documents {
		path, _ := workspace.PathFromURI(string(doc.Snapshot.URI()))
		if fresh, ok := full[path]; !ok {
			documents = append(documents, doc)
		} else if !replaced[path] {
			documents, replaced[path] = append(documents, fresh...), true
		}
	}
	scope.documents = documents
	input.scopes = []scopeResult{*scope}
	target, err = analysis.PrepareProjectRename(ctx, documents, scope.options, params.TextDocument.URI, params.Position)
	if err != nil {
		return nil, err
	}
	if m.Method == "textDocument/prepareRename" {
		return target, nil
	}
	plans, err := analysis.RenameProject(ctx, documents, scope.options, params.TextDocument.URI, params.Position, params.NewName)
	if err != nil {
		return nil, err
	}
	changes := make([]textDocumentEdit, len(plans))
	for i, pl := range plans {
		path, _ := workspace.PathFromURI(string(pl.Document.Snapshot.URI()))
		b := byPath[path]
		edits := make([]analysis.TextEdit, len(pl.Plan.Replacements))
		for j, r := range pl.Plan.Replacements {
			edits[j] = replacementEdit(b.snapshot, r.Span, r.NewText)
		}
		changes[i] = docChange(string(b.snapshot.URI()), b.version, edits...)
	}
	return workspaceEdit{DocumentChanges: changes}, nil
}
