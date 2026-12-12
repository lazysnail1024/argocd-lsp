package lsp

import (
	"cmp"
	"context"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func recoverDocumentPublications(result, documents completed, roots []string, buffers map[string]buffer) []publication {
	if documents.err != nil {
		return result.publications
	}
	checked, pubs := map[string]source.Revision{}, slices.Clone(result.publications)
	for _, sc := range documents.scopes {
		for _, f := range sc.files {
			checked[string(f.Snapshot.URI())] = f.Snapshot.Revision()
		}
	}
	for i, failed := range pubs {
		if !slices.ContainsFunc(failed.diagnostics, func(d analysis.Diagnostic) bool {
			return d.Code == "ANALYSIS_INCOMPLETE" || d.Code == "INPUT_BUDGET_EXCEEDED"
		}) {
			continue
		}
		for _, local := range documents.publications {
			cur, open := buffers[local.uri]
			if path, err := workspace.PathFromURI(local.uri); local.uri == failed.uri && open && cur.unavailable == "" && checked[local.uri] == cur.snapshot.Revision() && err == nil && workspace.Owner(roots, path) != "" {
				merged := slices.Clone(local.diagnostics)
				for _, d := range failed.diagnostics {
					if !slices.ContainsFunc(merged, func(ex analysis.Diagnostic) bool { return reflect.DeepEqual(ex, d) }) {
						merged = append(merged, d)
					}
				}
				pubs[i].diagnostics = merged
			}
		}
	}
	return pubs
}

func analyzeDocuments(ctx context.Context, epoch uint64, roots []string, buffers map[string]buffer, override string, previous completed, documentURI string) completed {
	return analyze(ctx, epoch, roots, buffers, override, previous, true, documentURI, nil)
}

func analyze(ctx context.Context, epoch uint64, roots []string, buffers map[string]buffer, override string, previous completed, documentOnly bool, documentURI string, schemas *analysis.SchemaCache) (result completed) {
	started := time.Now()
	defer func() { result.stats.ElapsedMilliseconds = time.Since(started).Milliseconds() }()
	scopeLabel := "diagnostic-pass"
	if documentOnly {
		scopeLabel = "document-pass"
	}
	result = completed{
		epoch:        epoch,
		failures:     map[string]error{},
		documentOnly: documentOnly,
		stats:        runStats{FullScan: !documentOnly, Scope: scopeLabel},
	}
	if err := ctx.Err(); err != nil {
		result.err = err
		return result
	}
	oldPubs, seen, analyzer, cachedDoc := map[string]publication{}, map[string]bool{}, retainedAnalyzer(previous, nil, schemas), source.URI("")
	if previous.err == nil {
		for _, p := range previous.publications {
			oldPubs[p.uri] = p
		}
	}
	remaining := workspace.MaxRetainedText
	openFiles := map[string]source.Snapshot{}
	resolver := workspace.NewPathResolver()
	selectedFile := ""
	resolvedPaths := make(map[string]string, len(buffers))
	selectedRoots := map[string]bool{}
	if documentURI != "" {
		selectedFile, _ = resolver.PathFromURI(documentURI)
	}
	for uri, b := range buffers {
		remaining -= len(b.snapshot.Text())
		if remaining < 0 {
			result.err = &workspace.Error{Code: "INPUT_BUDGET_EXCEEDED", Message: "open buffer text exceeds 128 MiB"}
			result.failureURI = uri
			return result
		}
		if file, err := resolver.PathFromURI(uri); err == nil {
			resolvedPaths[uri] = file
			root := workspace.Owner(roots, file)
			if documentOnly && (documentURI == "" || file == selectedFile) && root != "" {
				selectedRoots[root] = true
			}
		}
	}
	roots = slices.Clone(roots)
	if documentOnly {
		roots = slices.DeleteFunc(roots, func(r string) bool { return !selectedRoots[r] })
	}
	selectedConfig := ""
	if documentURI != "" {
		selectedConfig = configFile(workspace.Owner(roots, selectedFile))
	}
	for uri, b := range buffers {
		if file, ok := resolvedPaths[uri]; documentURI == "" || file == selectedFile || file == selectedConfig {
			if b.unavailable != "" {
				if owner := workspace.Owner(roots, file); owner != "" {
					result.failures[owner] = &workspace.Error{Code: "INPUT_BUDGET_EXCEEDED", Message: b.unavailable}
					result.publications = append(result.publications, publication{"", uri, optVer(buffers, uri), []analysis.Diagnostic{diag(uri, "INPUT_BUDGET_EXCEEDED", 1, b.unavailable)}})
				}
			} else if ok {
				openFiles[file] = b.snapshot
			}
		}
	}
	sortRootsDesc(roots)
rootLoop:
	for _, root := range roots {
		if result.failures[root] != nil {
			continue
		}
		cp := [3]int{len(result.inputs), len(result.scopes), len(result.publications)}
		configURI := workspace.FileURI(configFile(root))
		var config *string
		result.stats.Root, result.stats.Phase = root, "acquisition"
		if cfgPath, _ := workspace.PathFromURI(configURI); openFiles[cfgPath].URI() != "" {
			snap := openFiles[cfgPath]
			t := snap.Text()
			configURI, config = string(snap.URI()), &t
		}
		if !documentOnly {
			result.stats.AcquisitionRoots = append(result.stats.AcquisitionRoots, root)
		}
		beforeRem := remaining
		var input workspace.Input
		var err error
		if documentOnly {
			input, err = workspace.LoadOpenBuffers(ctx, root, override, config, openFiles, roots, &remaining)
		} else {
			input, err = workspace.LoadBuffers(ctx, root, override, config, openFiles, roots, &remaining)
		}
		result.stats.DiskReads, input.AcquisitionReads = result.stats.DiskReads+input.AcquisitionReads, 0
		if err != nil {
			remaining = beforeRem
			if ctxErr := ctx.Err(); ctxErr != nil {
				result.err, result.failureURI = ctxErr, configURI
				return result
			}
			result.failRoot(cp, root, configURI, buffers, err)
			continue
		}
		result.stats.RepositoryDecodes, input.RepositoryDecodes = result.stats.RepositoryDecodes+input.RepositoryDecodes, 0
		result.inputs = append(result.inputs, input)
		for _, snap := range input.Skipped {
			uri := string(snap.URI())
			if buffers[uri].snapshot.URI() != "" && analysis.HelmSourceOwned(ctx, snap) {
				result.publications = append(result.publications, publication{"", uri, optVer(buffers, uri), []analysis.Diagnostic{diag(uri, "HELM_UNRENDERED", 3, helmUnrenderedMsg)}})
			}
		}
		scopeFiles, priorScopes := map[string][]workspace.File{}, map[string]*scopeResult{}
		for _, t := range input.Targets {
			scopeFiles[t.Scope] = nil
		}
		for _, f := range input.Files {
			if uri := string(f.Snapshot.URI()); !seen[uri] {
				seen[uri] = true
				scopeFiles[f.Target.Scope] = append(scopeFiles[f.Target.Scope], f)
			}
		}
		if previous.err == nil {
			for _, oldIn := range previous.inputs {
				if oldIn.Root == input.Root && oldIn.Complete == input.Complete && reflect.DeepEqual(oldIn.Config, input.Config) && reflect.DeepEqual(oldIn.LocalPaths, input.LocalPaths) {
					for i := range previous.scopes {
						if previous.scopes[i].root == root {
							priorScopes[previous.scopes[i].scope] = &previous.scopes[i]
						}
					}
					break
				}
			}
		}
		for _, scope := range slices.Sorted(maps.Keys(scopeFiles)) {
			curFiles := scopeFiles[scope]
			if documentOnly && len(curFiles) == 0 {
				continue
			}
			result.stats.Phase = "schema"
			slices.SortFunc(curFiles, func(a, b workspace.File) int { return cmp.Compare(a.Snapshot.URI(), b.Snapshot.URI()) })
			if ctxErr := ctx.Err(); ctxErr != nil {
				result.err, result.failureURI = ctxErr, configURI
				return result
			}
			docs, checks, priorScope, priorFiles, incomplete, firstPub := []analysis.Document{}, map[source.URI]analysis.Result{}, priorScopes[scope], map[source.URI]workspace.File{}, false, len(result.publications)
			if priorScope != nil {
				for _, f := range priorScope.files {
					priorFiles[f.Snapshot.URI()] = f
				}
			}
			for _, f := range curFiles {
				uri := string(f.Snapshot.URI())
				if ctxErr := ctx.Err(); ctxErr != nil {
					result.err, result.failureURI = ctxErr, uri
					return result
				}
				if documentOnly {
					analyzer.BeginFile()
				}
				checked, reused := analysis.Result{}, false
				if oldF, ok := priorFiles[f.Snapshot.URI()]; priorScope != nil && ok && oldF.Snapshot.URI() == f.Snapshot.URI() && oldF.Path == f.Path && oldF.Target == f.Target && oldF.Output == f.Output && oldF.Snapshot.Revision() == f.Snapshot.Revision() && oldF.Snapshot.Text() == f.Snapshot.Text() {
					if old, ok := priorScope.checked[f.Snapshot.URI()]; ok && analyzer.ReuseProjections(old.Documents) {
						wt.Add(ctx, "factsRestored", int64(len(old.Documents)))
						wt.Add(ctx, "resultCacheHits", 1)
						checked, reused = old, true
					} else if pub, ok := oldPubs[uri]; documentOnly && documentURI == "" && previous.documentOnly && ok {
						checked, reused = analysis.Result{Diagnostics: pub.diagnostics, Incomplete: true}, true
					}
				}
				if !reused {
					checked, err = analyzer.Analyze(ctx, f.Snapshot, f.Target.Version)
					result.stats.ParsedFiles++
				}
				if err != nil {
					if ctxErr := ctx.Err(); ctxErr != nil {
						result.err, result.failureURI = ctxErr, uri
						return result
					}
					result.failRoot(cp, root, uri, buffers, err)
					remaining = beforeRem
					for _, rf := range input.Files {
						delete(seen, string(rf.Snapshot.URI()))
					}
					analyzer = retainedAnalyzer(previous, result.scopes, schemas)
					continue rootLoop
				}
				diags := checked.Diagnostics
				if documentOnly {
					limited := false
					diags, limited = boundedDiagnostics(checked.Diagnostics)
					incomplete = incomplete || limited
					if cachedDoc == "" && len(checked.Documents) > 0 {
						cachedDoc = f.Snapshot.URI()
					}
					if cachedDoc != f.Snapshot.URI() {
						checked.Documents = nil
					} else {
						checks[f.Snapshot.URI()] = checked
					}
				} else {
					checks[f.Snapshot.URI()] = checked
				}
				incomplete, docs = incomplete || checked.Incomplete, append(docs, checked.Documents...)
				result.publications = append(result.publications, publication{"", uri, optVer(buffers, uri), diags})
			}
			opts := analysis.DomainOptions{
				LocalPaths:            input.LocalPaths,
				ControlPlaneNamespace: input.Config.ControlPlaneNamespace,
				ReferencePolicy:       input.Config.ReferencePolicy,
				Complete:              input.Complete && !incomplete && !strings.HasPrefix(scope, "isolated:"),
			}
			result.scopes = append(result.scopes, scopeResult{checks, input.Root, scope, curFiles, docs, opts})
			if !documentOnly {
				result.stats.Phase, result.stats.DomainDocuments, opts.Context = "domain", result.stats.DomainDocuments+len(docs), ctx
				for _, d := range analysis.Domain(docs, opts) {
					if i := slices.IndexFunc(result.publications[firstPub:], func(p publication) bool { return p.uri == d.URI }); i >= 0 {
						result.publications[firstPub+i].diagnostics = append(result.publications[firstPub+i].diagnostics, d)
					}
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					result.err, result.failureURI = ctxErr, configURI
					return result
				}
			}
		}
	}
	pubURIs := map[string]bool{}
	for _, p := range result.publications {
		pubURIs[p.uri] = true
	}
	for uri := range buffers {
		path, ok := resolvedPaths[uri]
		owner := workspace.Owner(roots, path)
		if ok && !pubURIs[uri] && (documentURI == "" || path == selectedFile || path == selectedConfig) && owner != "" && result.failures[owner] == nil {
			result.publications = append(result.publications, publication{"", uri, optVer(buffers, uri), []analysis.Diagnostic{}})
		}
	}
	result.err = ctx.Err()
	return result
}

func (result *completed) failRoot(cp [3]int, root, uri string, buffers map[string]buffer, err error) {
	clear(result.inputs[cp[0]:])
	clear(result.scopes[cp[1]:])
	clear(result.publications[cp[2]:])
	result.inputs = result.inputs[:cp[0]]
	result.scopes = result.scopes[:cp[1]]
	result.publications = append(result.publications[:cp[2]], publication{"", uri, optVer(buffers, uri), []analysis.Diagnostic{inputDiagnostic(uri, err)}})
	result.failures[root] = err
}

func retainedAnalyzer(previous completed, retained []scopeResult, schemas *analysis.SchemaCache) *analysis.Analyzer {
	a := newAnalyzer(schemas)
	if previous.err == nil {
		for _, sc := range previous.scopes {
			a.ReuseSchemas(sc.documents)
		}
	}
	for _, sc := range retained {
		a.ReuseSchemas(sc.documents)
		a.ReuseProjections(sc.documents)
	}
	return a
}

func findCachedCheck(ctx context.Context, previous completed, snap source.Snapshot, target workspace.Target) (analysis.Result, bool) {
	target = stripTarget(target)
	for _, sc := range previous.scopes {
		for _, prev := range sc.files {
			if prev.Snapshot.URI() == snap.URI() && stripTarget(prev.Target) == target && prev.Snapshot.Text() == snap.Text() && prev.Snapshot.Revision() == snap.Revision() {
				if val, ok := sc.checked[snap.URI()]; ok {
					wt.Add(ctx, "factsRestored", int64(len(val.Documents)))
					wt.Add(ctx, "resultCacheHits", 1)
					return val, true
				}
			}
		}
	}
	return analysis.Result{}, false
}
