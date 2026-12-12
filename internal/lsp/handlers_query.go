package lsp

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func (s *Server) runQueryWorker(ctx context.Context, snap querySnapshot) queryResult {
	var trace bytes.Buffer
	m := snap.msg
	input := snap.input
	res := queryResult{ctx: ctx, id: m.ID, epoch: snap.epoch}
	switch m.Method {
	case compatibilityM:
		var traceOut io.Writer
		if s.traceEnabled {
			traceOut = &trace
		}
		rep, msg, in, err := explainCompatibility(ctx, s.compat, m, snap.localInput, snap.buffers, snap.roots, snap.override, traceOut)
		input = in
		if err != nil {
			res.code, res.why, input.refusal = -32803, err.Error(), analysis.ExplainRefusal(err)
		} else {
			res.answer = rep
			if snap.showExplanation {
				res.explainMsg = msg
			}
			res.proof = newReadProof(m, input, snap.buffers, snap.roots, snap.override, snap.diskGen)
			res.proof.localize(queryURI(m))
		}
	case refCandM:
		res.answer, res.candidateLoc, res.candidateMsg, res.candidateProof, input.refusal = s.ws.resolveReferenceCandidate(ctx, m, snap.buffers, snap.roots, snap.override, snap.diskGen)
		if input.refusal != nil {
			res.code, res.why = -32801, input.refusal.Message
		}
	case analysisStatusM:
		input = s.ws.query(ctx, m, input, snap.localInput, snap.buffers, snap.roots, snap.override, snap.epoch)
		rep, repMsg, _, cProof, err := s.ws.referenceCandidates(ctx, m, snap.buffers, snap.roots, snap.override, snap.diskGen)
		status, msg := s.ws.explainAnalysis(ctx, m, &input, snap.buffers, snap.roots, snap.editable, rep, repMsg)
		if err != nil {
			res.code, res.why, input.refusal = -32801, fmt.Sprint(err), analysis.Refuse("STALE_INPUT", "Candidate inputs changed; retry the current selection.")
		} else if snap.showExplanation {
			res.explainMsg = msg
		}
		res.candidateProof, res.answer, res.proof = cProof, status, newReadProof(m, input, snap.buffers, snap.roots, snap.override, snap.diskGen)
	case "workspace/symbol":
		p, ok := parseParams(m.Params)
		if !ok {
			res.code, res.why = -32602, "invalid workspace symbol parameters"
		} else {
			ans, sp, complete, err := s.ws.workspaceSymbols(ctx, p.Query)
			res.answer, res.symbolProof = ans, sp
			if err != nil {
				res.code = -32803
				if errors.Is(err, index.ErrQueryChanged) {
					res.code = -32801
				}
				res.why = fmt.Sprint(err)
			}
			if s.traceEnabled {
				fmt.Fprintf(&trace, "argocd-workspace-symbols complete=%t\n", complete)
			}
		}
	case "textDocument/prepareRename", "textDocument/rename":
		input = s.ws.query(ctx, m, input, snap.localInput, snap.buffers, snap.roots, snap.override, snap.epoch)
		var localRename bool
		res.answer, res.code, res.why, localRename = s.ws.renameRequest(ctx, m, &input, snap.buffers, snap.editable)
		if res.code == 0 {
			res.proof = newReadProof(m, input, snap.buffers, snap.roots, snap.override, snap.diskGen)
			if localRename {
				res.proof.localize(queryURI(m))
			}
		}
	case "textDocument/codeAction", "codeAction/resolve":
		p, ok := parseParams(m.Params)
		if m.Method == "textDocument/codeAction" && ok && len(p.Context.Only) > 0 && !slices.ContainsFunc(p.Context.Only, func(k string) bool { return k != refCandKind }) {
			res.answer = []any{}
		} else {
			input = s.ws.query(ctx, m, input, snap.localInput, snap.buffers, snap.roots, snap.override, snap.epoch)
			if s.traceEnabled {
				for i := range input.scopes {
					input.scopes[i].options.Trace = &trace
				}
			}
			res.answer, res.code, res.why = fixRequest(ctx, m, input, snap.buffers, snap.epoch, snap.editable, snap.roots, snap.override, s.ws.renderEvents(snap.roots))
			if res.code == 0 {
				res.proof = newReadProof(m, input, snap.buffers, snap.roots, snap.override, snap.diskGen)
				isLocalFix := func(c string) bool { return c == "FIX_FIELD_NAME" || c == "FIX_ENUM_VALUE" }
				localFix := m.Method == "codeAction/resolve" && ok && isLocalFix(p.Data.FixCode)
				if actions, okA := res.answer.([]any); m.Method != "codeAction/resolve" && okA {
					localFix = !slices.ContainsFunc(actions, func(act any) bool {
						v, ok1 := act.(codeActionItem)
						return !ok1 || v.Data == nil || !isLocalFix(v.Data.FixCode)
					})
				}
				if localFix {
					res.proof.localize(queryURI(m))
				}
				fp, _ := workspace.PathFromURI(queryURI(m))
				gen := input.editGeneration
				if res.proof == nil && filepath.Base(fp) == ".argocd-ls.yaml" {
					res.editGeneration = &gen
				}
			}
			if actions, okA := res.answer.([]any); len(snap.extraActions) > 0 && res.code == 0 && okA {
				res.answer = append(actions, snap.extraActions...)
			} else if len(snap.extraActions) > 0 && res.code == -32801 {
				res.answer, res.code, res.why = snap.extraActions, 0, ""
			}
			if res.code == -32801 {
				input.refusal = analysis.Refuse("STALE_INPUT", res.why)
			}
		}
	default:
		fresh := s.ws.query(ctx, m, input, snap.localInput, snap.buffers, snap.roots, snap.override, snap.epoch)
		var localAnswer bool
		res.answer, res.code, res.why, localAnswer = readRequest(ctx, m, fresh, snap.epoch, snap.roots)
		if res.code == 0 {
			res.proof = newReadProof(m, fresh, snap.buffers, snap.roots, snap.override, snap.diskGen)
			_, opened := snap.buffers[queryURI(m)]
			if localAnswer && opened {
				res.proof.localize(queryURI(m))
			}
		}
		if s.traceEnabled && res.proof != nil {
			b, _ := json.Marshal(readProofTrace{
				Method:          m.Method,
				Epoch:           fresh.epoch,
				Root:            res.proof.root,
				DependencyFiles: len(res.proof.files),
				KnownFiles:      len(res.proof.knownFiles),
				DiskGeneration:  res.proof.diskGeneration,
			})
			fmt.Fprintln(&trace, "argocd-read-proof", string(b))
		}
	}
	if p, ok := parseParams(m.Params); m.Method == "textDocument/codeAction" && snap.canCandidates && ok && (len(p.Context.Only) == 0 || slices.ContainsFunc(p.Context.Only, func(k string) bool { return refCandKind == k || strings.HasPrefix(refCandKind, k+".") })) && res.code == 0 {
		if _, _, args, cProof, err := s.ws.referenceCandidates(ctx, m, snap.buffers, snap.roots, snap.override, snap.diskGen); err != nil {
			res.code, res.why, input.refusal = -32801, err.Error(), analysis.Refuse("STALE_INPUT", "Candidate inputs changed; request actions again.")
		} else if actions, ok := res.answer.([]any); ok {
			for _, arg := range args {
				actions = append(actions, referenceCandidateAction(arg))
			}
			res.answer, res.candidateProof = actions, cProof
		}
	}
	res.refusal, res.trace = input.refusal, trace.String()
	return res
}

func readRequest(ctx context.Context, m message, latest completed, epoch uint64, roots []string) (any, int, string, bool) {
	if latest.epoch != epoch || latest.err != nil {
		return nil, -32801, "analysis input changed; retry after current diagnostics", false
	}
	p, ok := parseParams(m.Params)
	if !ok {
		return nil, -32602, "invalid query params", false
	}
	uri := p.TextDocument.URI
	if file, err := workspace.PathFromURI(uri); err == nil {
		if failure := latest.failures[workspace.Owner(roots, file)]; failure != nil {
			return nil, -32801, "analysis input unavailable: " + fmt.Sprint(failure), false
		}
	}
	var answer any
	if m.Method != "textDocument/hover" {
		answer = []any{}
	}
	localAnswer := false
	for _, sc := range latest.scopes {
		found := slices.ContainsFunc(sc.documents, func(d analysis.Document) bool { return string(d.Snapshot.URI()) == uri }) || (m.Method == "textDocument/completion" && slices.ContainsFunc(sc.files, func(f workspace.File) bool { return string(f.Snapshot.URI()) == uri }))
		if i := slices.IndexFunc(sc.files, func(f workspace.File) bool { return string(f.Snapshot.URI()) == uri }); m.Method == "textDocument/definition" && latest.incremental == nil && i >= 0 {
			if rec := analysis.RecoverProjectUse(ctx, sc.files[i].Snapshot, sc.files[i].Target.Version, p.Position); rec != nil {
				sc.documents, found = append(slices.Clone(sc.documents), *rec), true
			}
		}
		if !found {
			continue
		}
		switch m.Method {
		case "textDocument/definition":
			opts := sc.options
			if opts.ResolveLocalFile == nil && latest.incremental == nil {
				for _, in := range latest.inputs {
					if in.Root == sc.root && len(in.Config.Repositories) > 0 {
						cat := &workspace.Catalog{Input: in}
						opts.ResolveLocalFile = cat.ResolveLocalFile
						break
					}
				}
			}
			answer = analysis.Definition(sc.documents, opts, uri, p.Position)
		case "textDocument/references":
			if !sc.options.Complete {
				return nil, -32801, "workspace discovery is incomplete; target uniqueness is unproved", false
			}
			answer = analysis.References(sc.documents, sc.options, uri, p.Position, p.Context.IncludeDeclaration)
		case "textDocument/documentSymbol":
			answer = analysis.Symbols(sc.documents, uri)
		case "textDocument/hover":
			for _, doc := range sc.documents {
				if string(doc.Snapshot.URI()) == uri {
					if h := analysis.SchemaHover(ctx, doc, p.Position); h != nil {
						answer = h
						break
					}
				}
			}
		case "textDocument/completion":
			if i := slices.IndexFunc(sc.files, func(f workspace.File) bool { return string(f.Snapshot.URI()) == uri }); i >= 0 {
				f := sc.files[i]
				var items []analysis.Completion
				if !latest.documentOnly {
					items = analysis.ReferenceCandidates(ctx, f.Snapshot, f.Target.Version, sc.documents, sc.options, p.Position)
				}
				if len(items) > 0 {
					answer = items
				} else {
					var scCache *analysis.SchemaCache
					if latest.incremental != nil {
						scCache = latest.incremental.schemas
					}
					if items = analysis.FieldCompletions(ctx, f.Snapshot, f.Target.Version, sc.documents, p.Position, scCache); len(items) > 0 {
						answer, localAnswer = items, true
					} else if latest.documentOnly {
						return nil, -32801, "workspace reference candidates are not ready; retry after workspace analysis", false
					}
				}
			}
		}
		break
	}
	if m.Method == "textDocument/completion" && !localAnswer && latest.candidatesTruncated {
		answer = completionList{IsIncomplete: true, Items: answer}
	}
	return answer, 0, "", localAnswer
}

func referenceCandidateAction(arg referenceCandidateArgument) codeActionItem {
	item, p := arg.Candidate, arg.Candidate.Location.URI
	if path, err := workspace.PathFromURI(p); err == nil {
		if rel, err := filepath.Rel(arg.Root, path); err == nil {
			p = filepath.ToSlash(rel)
		} else {
			p = path
		}
	}
	title := fmt.Sprintf("Candidate: %s %s/%s \u2014 %s:%d:%d", item.Kind, cmp.Or(item.Namespace, "unknown namespace"), item.Name, p, item.Location.Range.Start.Line+1, item.Location.Range.Start.Character+1)
	return codeActionItem{
		Title: title,
		Kind:  refCandKind,
		Command: &lspCommand{
			Title:     title,
			Command:   refCandCmd,
			Arguments: []referenceCandidateArgument{arg},
		},
	}
}

func referenceCandidateRequest(m message, buffers map[string]buffer) (message, *analysis.Refusal, bool) {
	out := m
	if m.Method != "workspace/executeCommand" && m.Method != "codeAction/resolve" {
		return out, nil, false
	}
	raw := m.Params
	if m.Method == "codeAction/resolve" {
		p, ok := parseParams(raw)
		if !ok {
			return out, nil, false
		}
		raw = p.Command
	}
	_, args, ok := parseCmd[referenceCandidateArgument](raw, refCandCmd)
	if !ok {
		return out, nil, false
	}
	stale := analysis.Refuse("STALE_INPUT", "Reference candidate action changed; request current candidates again.")
	if len(args) != 1 {
		return out, stale, true
	}
	arg := args[0]
	b, opened := buffers[arg.Source.URI]
	if !opened || b.unavailable != "" || b.version != arg.Source.Version || uint64(b.snapshot.Revision()) != arg.Source.Revision || sha256Text(b.snapshot.Text()) != arg.SourceHash {
		return out, stale, true
	}
	var payload refCandInternalParams
	payload.TextDocument.URI = arg.Source.URI
	payload.Position = arg.Source.Position
	payload.Argument = arg
	payload.Resolve = m.Method == "codeAction/resolve"
	encoded, err := json.Marshal(payload)
	if err != nil {
		return out, analysis.ExplainRefusal(err), true
	}
	out.Method, out.Params = refCandM, encoded
	return out, nil, true
}

func candidateSnapshot(ctx context.Context, path string, buffers map[string]buffer) (source.Snapshot, candidateFileIdentity, error) {
	var snap source.Snapshot
	var id candidateFileIdentity
	for uri, b := range buffers {
		if canonical, e := workspace.PathFromURI(uri); e == nil && canonical == path {
			if id.Opened || b.unavailable != "" {
				return snap, id, analysis.Refuse("INPUT_UNAVAILABLE", "A candidate has ambiguous or unavailable open input.")
			}
			snap, id.Opened, id.Version, id.Revision = b.snapshot, true, b.version, uint64(b.snapshot.Revision())
		}
	}
	if !id.Opened {
		text, err := workspace.ReadFile(ctx, path)
		if err != nil {
			return snap, id, err
		}
		snap, err = source.New(canonURI(path), 1, text)
		if err != nil {
			return snap, id, err
		}
	}
	id.SHA256 = sha256Text(snap.Text())
	return snap, id, nil
}

func (s *workspaceIndex) referenceCandidates(ctx context.Context, m message, buffers map[string]buffer, roots []string, override string, disk map[string]uint64) (*referenceCandidatesReport, string, []referenceCandidateArgument, *readProof, error) {
	const limit, label = 20, "Same-name resource candidates; binding unproven"
	params, ok := parseParams(m.Params)
	if !ok {
		return nil, "", nil, nil, fmt.Errorf("invalid reference candidate params")
	}
	if m.Method == "textDocument/codeAction" {
		params.Position = params.Range.Start
	}
	uri := params.TextDocument.URI
	b, opened := buffers[uri]
	path, e := workspace.PathFromURI(uri)
	root := workspace.Owner(roots, path)
	if e != nil || !opened || b.unavailable != "" || root == "" {
		return nil, "", nil, nil, nil
	}
	if _, _, err := candidateSnapshot(ctx, path, buffers); err != nil {
		return nil, "", nil, nil, err
	}
	cfg, err := renderConfiguration(root, buffers)
	if err != nil {
		return nil, "", nil, nil, err
	}
	catalog, err := workspace.Prepare(ctx, root, override, cfg, roots)
	if err != nil {
		return nil, "", nil, nil, err
	}
	if catalog.Input.Config.ControlPlaneNamespace != "" {
		return nil, "", nil, nil, nil
	}
	file, included, skipped, err := catalog.File(b.snapshot, path, false)
	if err != nil {
		return nil, "", nil, nil, err
	}
	if !included || skipped {
		return nil, "", nil, nil, nil
	}
	analyzer := newAnalyzer(s.schemas)
	checked, err := analyzer.Analyze(ctx, b.snapshot, file.Target.Version)
	if err != nil {
		return nil, "", nil, nil, err
	}
	name, selection, supported := analysis.ProjectCandidateSelection(checked.Documents, uri, params.Position)
	if checked.Incomplete || !supported {
		return nil, "", nil, nil, nil
	}
	var idxCat *workspace.Catalog
	var gen, event, recEvent uint64
	complete := false
	if err := s.withQueryRLock(ctx, func() error {
		if idxRoot := s.roots[file.Target.Root]; idxRoot != nil && idxRoot.catalog != nil {
			idxCat, gen, event, recEvent, complete = idxRoot.catalog, idxRoot.projectGeneration[file.Target.Scope], s.configEvents[file.Target.Root], idxRoot.reconcileEvent, s.scopeComplete(idxRoot, file.Target.Scope) && idxRoot.pending == 0
		}
		return nil
	}); err != nil {
		return nil, "", nil, nil, err
	}
	ref := analysis.Refuse("TARGET_UNKNOWN", "The control-plane namespace is unknown. These same-name declarations are candidates for inspection, not proved bindings.")
	makeReport := func(scopeComp, trunc bool, items []analysis.ProjectCandidate) (*referenceCandidatesReport, string) {
		comp := scopeComp && !trunc
		lines := make([]string, 0, 3+len(items))
		lines = append(lines, label, ref.Message, fmt.Sprintf("Candidate scope complete: %t; candidate list truncated: %t; enumeration complete: %t", scopeComp, trunc, comp))
		for _, it := range items {
			lines = append(lines, fmt.Sprintf("Candidate %s %s/%s \u2014 %s:%d:%d", it.Kind, it.Namespace, it.Name, it.Location.URI, it.Location.Range.Start.Line+1, it.Location.Range.Start.Character+1))
		}
		return &referenceCandidatesReport{
			Label:         label,
			Selection:     selection,
			ScopeComplete: scopeComp,
			Truncated:     trunc,
			Complete:      comp,
			Items:         items,
			ReasonCode:    ref.ReasonCode,
			Message:       ref.Message,
			NextStep:      ref.NextStep,
		}, strings.Join(lines, "\n")
	}
	if idxCat == nil {
		rep, msg := makeReport(false, false, []analysis.ProjectCandidate{})
		return rep, msg, nil, nil, nil
	}
	matches, err := s.facts.SymbolsWithPrefixContext(ctx, indexScope(file.Target.Root, file.Target.Scope), analysis.ProjectKey("", ""), name, 1000, workspaceSymbolWork/2)
	if err != nil && !errors.Is(err, index.ErrQueryBudget) {
		return nil, "", nil, nil, err
	}
	paths := map[string][32]byte{}
	var proof *readProof
	if err := s.withQueryRLock(ctx, func() error {
		idxRoot, err := s.checkCatalog(file.Target.Root, idxCat)
		if err != nil {
			return err
		}
		if idxRoot.projectGeneration[file.Target.Scope] != gen || s.configEvents[file.Target.Root] != event || s.reconcileEvents[file.Target.Root] != idxRoot.reconcileEvent || idxRoot.reconcileEvent != recEvent {
			return index.ErrQueryChanged
		}
		proof = &readProof{
			engine:            s,
			catalog:           idxCat,
			root:              file.Target.Root,
			scopeName:         file.Target.Scope,
			scope:             indexScope(file.Target.Root, file.Target.Scope),
			complete:          complete,
			allProjects:       true,
			projectGeneration: gen,
			reconcileEvent:    recEvent,
			override:          override,
			diskGeneration:    disk[file.Target.Root],
			buffers:           buffers,
			files:             map[string]bool{uri: true},
			knownFiles:        map[string]bool{uri: true},
		}
		for _, match := range matches.Items {
			if match.Symbol.Kind == "AppProject" && match.Symbol.Name == name && match.Symbol.Key == analysis.ProjectKey("", name) {
				if f := s.files[match.URI]; f == nil || f.root != file.Target.Root || f.target.Scope != file.Target.Scope || f.revision != match.Revision {
					complete = false
				} else {
					paths[f.path] = f.hash
				}
			}
		}
		return nil
	}); err != nil {
		return nil, "", nil, nil, err
	}
	idxTarget, idxInc, selErr := idxCat.Select(path, false)
	file.Target = stripTarget(file.Target)
	scopeComp, trunc, items := complete && selErr == nil && idxInc && stripTarget(idxTarget) == file.Target, matches.Truncated || !matches.Complete, []analysis.ProjectCandidate{}
	var arguments []referenceCandidateArgument
	arg := referenceCandidateArgument{
		Source:      explainArgument{uri, b.version, uint64(b.snapshot.Revision()), params.Position},
		SourceHash:  sha256Text(b.snapshot.Text()),
		Root:        root,
		RootEvent:   event,
		Override:    override,
		InputTarget: file.Target,
	}
	for i, srcPath := range slices.Sorted(maps.Keys(paths)) {
		if i > limit || len(items) >= limit {
			trunc = true
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, "", nil, nil, err
		}
		target, inc, e := catalog.Select(srcPath, false)
		snap, identity, se := candidateSnapshot(ctx, srcPath, buffers)
		if e != nil || !inc || target.Scope != file.Target.Scope || se != nil || workspace.IsHelmTemplate(catalog.Input.Root, srcPath, snap) {
			scopeComp = false
			continue
		}
		scopeComp = scopeComp && sha256.Sum256([]byte(snap.Text())) == paths[srcPath]
		analyzer.BeginFile()
		ch, e := analyzer.Analyze(ctx, snap, target.Version)
		if e != nil || ch.Incomplete {
			scopeComp = false
			continue
		}
		cURI := string(snap.URI())
		proof.files[cURI], proof.knownFiles[cURI] = true, true
		decls, ok := analysis.ProjectCandidateDeclarations(ch.Documents, name, limit+1)
		scopeComp = scopeComp && ok
		for _, item := range decls {
			if len(items) >= limit {
				trunc = true
				break
			}
			arg.Candidate, arg.Target = item, identity
			items, arguments = append(items, item), append(arguments, arg)
		}
	}
	rep, msg := makeReport(scopeComp, trunc, items)
	return rep, msg, arguments, proof, nil
}

func (s *workspaceIndex) resolveReferenceCandidate(ctx context.Context, m message, buffers map[string]buffer, roots []string, override string, disk map[string]uint64) (any, *analysis.Location, string, *readProof, *analysis.Refusal) {
	stale := analysis.Refuse("STALE_INPUT", "Reference candidate source, target or configuration changed; request current candidates again.")
	params, ok := parseParams(m.Params)
	if !ok {
		return nil, nil, "", nil, stale
	}
	_, _, args, proof, err := s.referenceCandidates(ctx, m, buffers, roots, override, disk)
	if err != nil {
		return nil, nil, "", proof, stale
	}
	for _, cur := range args {
		if reflect.DeepEqual(cur, params.Argument) {
			if params.Resolve {
				return referenceCandidateAction(cur), nil, "", proof, nil
			}
			l := cur.Candidate.Location
			msg := fmt.Sprintf("Candidate binding is unproven. Open %s at line %d, column %d to inspect this AppProject.", l.URI, l.Range.Start.Line+1, l.Range.Start.Character+1)
			return referenceCandidateResult{Location: l, Message: msg}, &l, msg, proof, nil
		}
	}
	return nil, nil, "", proof, stale
}
