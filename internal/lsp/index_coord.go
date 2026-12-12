package lsp

import (
	"cmp"
	"container/heap"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
)

func (proof *readProof) localize(uri string) {
	if proof != nil {
		proof.localOnly, proof.complete, proof.allProjects, proof.allScope = true, false, false, false
		proof.candidates, proof.uses, proof.hashes = nil, nil, nil
		proof.files, proof.knownFiles = map[string]bool{uri: true}, map[string]bool{uri: true}
	}
}

func newReadProof(m message, input completed, buffers map[string]buffer, roots []string, override string, disk map[string]uint64) *readProof {
	uri := queryURI(m)
	if uri == "" {
		return nil
	}
	var path string
	var err error
	if b, ok := buffers[uri]; ok && b.path != "" {
		path = b.path
	} else {
		path, err = workspace.PathFromURI(uri)
	}
	root := workspace.Owner(roots, path)
	if err != nil || root == "" {
		return nil
	}
	proof := &readProof{
		root:           root,
		override:       override,
		diskGeneration: disk[root],
		files:          map[string]bool{},
		filePaths:      map[string]string{},
		knownFiles:     map[string]bool{},
		buffers:        buffers,
	}
	if qp := input.queryProof; qp != nil {
		cp := *qp
		cp.root, cp.override, cp.diskGeneration, cp.files, cp.filePaths, cp.knownFiles, cp.buffers = root, override, disk[root], proof.files, proof.filePaths, proof.knownFiles, buffers
		proof = &cp
	}
	found := false
	for _, sc := range input.scopes {
		if sc.root != root {
			continue
		}
		selected := false
		for _, f := range sc.files {
			u := string(f.Snapshot.URI())
			proof.knownFiles[u] = true
			if f.Path != "" {
				proof.filePaths[u] = f.Path
			}
			if u == uri {
				selected = true
			}
		}
		if selected {
			found = true
			for _, f := range sc.files {
				u := string(f.Snapshot.URI())
				proof.files[u] = true
				if f.Path != "" {
					proof.filePaths[u] = f.Path
				}
			}
		}
	}
	if !found {
		return nil
	}
	return proof
}

func (proof *readProof) valid(current map[string]buffer, roots []string, override string, disk map[string]uint64) bool {
	if (proof.engine != nil && !proof.engine.proofValid(proof)) || proof.override != override || ((proof.engine == nil || proof.diskLocal) && proof.diskGeneration != disk[proof.root]) {
		return false
	}
	var resolver *workspace.PathResolver
	resolveURI := func(uri string, b buffer, hasBuf bool) (string, error) {
		if hasBuf && b.path != "" {
			return b.path, nil
		}
		if p, ok := proof.filePaths[uri]; ok && p != "" {
			return p, nil
		}
		if resolver == nil {
			resolver = workspace.NewPathResolver()
		}
		return resolver.PathFromURI(uri)
	}
	same := func(a, b buffer) bool {
		if a.revision != b.revision || a.version != b.version || a.unavailable != b.unavailable {
			return false
		}
		if a.hasHash && b.hasHash {
			return a.hash == b.hash
		}
		return a.snapshot.Text() == b.snapshot.Text()
	}
	for uri := range proof.files {
		b, hasBuf := current[uri]
		if !hasBuf {
			b, hasBuf = proof.buffers[uri]
		}
		p, err := resolveURI(uri, b, hasBuf)
		if err != nil || workspace.Owner(roots, p) != proof.root {
			return false
		}
	}
	for uri, b := range proof.buffers {
		p, e := resolveURI(uri, b, true)
		if e == nil && workspace.Owner(roots, p) == proof.root && (proof.files[uri] || filepath.Base(p) == ".argocd-ls.yaml") {
			now, open := current[uri]
			if !open || !same(b, now) {
				return false
			}
		}
	}
	for uri, b := range current {
		p, err := resolveURI(uri, b, true)
		if err != nil || workspace.Owner(roots, p) != proof.root {
			continue
		}
		old, wasOpen := proof.buffers[uri]
		if proof.files[uri] || filepath.Base(p) == ".argocd-ls.yaml" {
			if !wasOpen || !same(old, b) {
				return false
			}
		} else if !proof.localOnly && !proof.knownFiles[uri] && (!wasOpen || !same(old, b)) {
			if proof.catalog == nil {
				return false
			}
			t, inc, err := proof.catalog.Select(p, true)
			if err != nil || (inc && t.Scope == proof.scopeName) {
				return false
			}
		}
	}
	return true
}

func (s *workspaceIndex) completeQueryScope(ctx context.Context, input *completed, uri string) (*scopeResult, error) {
	proof := input.queryProof
	if proof == nil || proof.catalog == nil || len(input.scopes) != 1 {
		return nil, analysis.Refuse("INDEX_INCOMPLETE", "query requires a ready configured scope")
	}
	path, err := workspace.PathFromURI(uri)
	if err != nil {
		return nil, err
	}
	selected, canonical := input.scopes[0], canonURI(path)
	s.mu.RLock()
	defer s.mu.RUnlock()
	root := s.roots[selected.root]
	if root == nil || root.catalog != proof.catalog || !s.scopeComplete(root, selected.scope) {
		return nil, analysis.Refuse("INDEX_INCOMPLETE", "query requires a completely analyzed selected scope")
	}
	files := []*indexedFile{}
	for _, file := range s.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if file.root == selected.root && file.target.Scope == selected.scope {
			if !fileOK(file) {
				return nil, analysis.Refuse("INDEX_INCOMPLETE", "scope contains unavailable or incomplete input")
			}
			files = append(files, file)
		}
	}
	slices.SortFunc(files, func(a, b *indexedFile) int { return cmp.Compare(a.uri, b.uri) })
	scope := &scopeResult{root: selected.root, scope: selected.scope, options: selected.options, checked: selected.checked}
	scope.options.Complete, proof.hashes = true, map[source.URI][32]byte{}
	found := false
	for _, file := range files {
		proof.hashes[file.uri] = file.hash
		if file.uri == canonical {
			found = true
			for _, sf := range selected.files {
				if string(sf.Snapshot.URI()) == uri {
					if sha256.Sum256([]byte(sf.Snapshot.Text())) != file.hash {
						return nil, analysis.Refuse("STALE_INPUT", "selected input changed during scope acquisition")
					}
					scope.files = append(scope.files, sf)
				}
			}
			for _, doc := range selected.documents {
				if string(doc.Snapshot.URI()) == uri {
					scope.documents = append(scope.documents, doc)
				}
			}
		} else {
			snap, err := source.New(source.URI(file.spelling), file.revision, "")
			if err != nil {
				return nil, err
			}
			scope.documents = append(scope.documents, file.summary.Documents...)
			scope.files = append(scope.files, workspace.File{Snapshot: snap, Path: file.path, Target: file.target})
		}
	}
	if !found {
		return nil, analysis.Refuse("INDEX_INCOMPLETE", "selected file is not committed in its scope")
	}
	_, state := s.facts.Definitions(proof.scope, "")
	proof.allScope, proof.scopeGeneration, proof.complete = true, state.Generation, true
	return scope, nil
}

func newWorkspaceIndex() *workspaceIndex {
	return newWorkspaceIndexWithOptions(nil, os.Getenv("ARGOCD_LS_TRACE") == "1")
}

func newWorkspaceIndexWithOptions(sharedSchemas *analysis.SchemaCache, trace bool) *workspaceIndex {
	docs, _ := shared.NewDocuments(shared.DocumentLimits{Entries: indexFileLimit, FileBytes: workspace.MaxFileText, OpenBytes: workspace.MaxRetainedText})
	facts, _ := index.New(index.Limits{Files: indexFileLimit, Symbols: 500000, References: 1000000, Bytes: indexSummaryBytes})
	queue, _ := shared.NewWorkQueue(indexQueueLimit, indexFileLimit+1)
	if sharedSchemas == nil {
		sharedSchemas = analysis.NewSchemaCache(analysis.DefaultSchemaCacheEntries)
	}
	var queueStarted map[source.URI]time.Time
	if trace {
		queueStarted = map[source.URI]time.Time{}
	}
	idx := &workspaceIndex{
		queueStarted: queueStarted,
		documents:    docs,
		facts:        facts,
		queue:        queue,
		roots:        map[string]*indexedRoot{},
		files:        map[source.URI]*indexedFile{},
		open:         map[source.URI]buffer{},
		schemas:         sharedSchemas,
		configEvents:    map[string]uint64{},
		reconcileEvents: map[string]uint64{},
	}
	idx.analyzer.SetSchemaCache(sharedSchemas)
	return idx
}

func (s *workspaceIndex) withLock(fn func())  { s.mu.Lock(); defer s.mu.Unlock(); fn() }
func (s *workspaceIndex) withRLock(fn func()) { s.mu.RLock(); defer s.mu.RUnlock(); fn() }
func (s *workspaceIndex) withQueryRLock(ctx context.Context, fn func() error) error {
	if err := s.queryReadLock(ctx); err != nil {
		return err
	}
	defer s.mu.RUnlock()
	return fn()
}

func (s *workspaceIndex) checkCatalog(root string, cat *workspace.Catalog) (*indexedRoot, error) {
	r := s.roots[root]
	if r == nil || r.catalog != cat {
		return nil, index.ErrQueryChanged
	}
	return r, nil
}

func (s *workspaceIndex) invalidateRoot(root string) {
	s.withLock(func() { s.event++; s.configEvents[root] = s.event })
}

func (s *workspaceIndex) markReconcile(root string) {
	if root == "" {
		return
	}
	s.withLock(func() { s.event++; s.reconcileEvents[root] = s.event })
}

func (s *workspaceIndex) renderEvents(roots []string) map[string]uint64 {
	events := make(map[string]uint64, len(roots))
	s.withLock(func() {
		for _, r := range roots {
			events[r] = s.configEvents[r]
		}
	})
	return events
}

func (s *workspaceIndex) close() {
	s.withLock(func() {
		s.closed = true
		if !s.running {
			for _, r := range s.roots {
				if r.scanner != nil {
					_ = r.scanner.Close()
				}
			}
		}
	})
}

func (s *workspaceIndex) withdraw(spelling string) {
	path, err := workspace.PathFromURI(spelling)
	if err != nil {
		return
	}
	uri := canonURI(path)
	s.withLock(func() {
		if root := workspace.Owner(s.rootOrder, path); filepath.Base(path) == ".argocd-ls.yaml" && root != "" {
			s.event++
			s.configEvents[root] = s.event
		}
		file := s.files[uri]
		if file == nil {
			if isYAMLPath(path) {
				s.enqueue(uri, true, shared.Related)
			}
			return
		}
		cp := *file
		s.event++
		cp.event, cp.invalidated = s.event, true
		if root := s.roots[cp.root]; root != nil {
			cp.seen = root.membership.Observe()
			if !file.invalidated {
				root.scopeInvalid[cp.target.Scope]++
			}
		}
		if cp.revision != 0 {
			_, _ = s.facts.Begin(uri, indexScope(cp.root, cp.target.Scope), cp.revision)
		}
		s.documents.Invalidate(source.URI(cp.spelling))
		s.files[uri] = &cp
	})
}

func (s *workspaceIndex) enqueue(uri source.URI, read bool, priority shared.Priority) {
	file, path := s.files[uri], ""
	if file != nil {
		path = file.path
	} else {
		var err error
		path, err = workspace.PathFromURI(string(uri))
		if err != nil {
			return
		}
	}
	root := s.roots[workspace.Owner(s.rootOrder, path)]
	if root == nil || root.catalog == nil {
		return
	}
	if file == nil {
		if len(s.files) >= indexFileLimit {
			root.err = errFileLimit
			return
		}
		file = &indexedFile{uri: uri, path: path, spelling: string(uri), root: root.catalog.Input.Root}
		file.target, _, _ = root.catalog.Select(path, true)
		file.bytes = retainedFileBytes(file)
		if s.summaryBytes+file.bytes > indexSummaryBytes {
			root.err = errMetadataBudget
			return
		}
		s.summaryBytes += file.bytes
		s.files[uri] = file
	}
	waiting := s.queue.Waiting(uri)
	if err := s.queue.Put(shared.Job{URI: uri, Priority: priority}); err != nil {
		root.err = err
		return
	}
	if s.queueStarted != nil && !waiting {
		s.queueStarted[uri] = time.Now()
	}
	cp := *file
	if file.revision == 0 {
		read = true
	}
	addRead := 0
	if read && !file.workRead {
		addRead = 1
	}
	if read {
		cp.seen = root.membership.Observe()
	}
	if !waiting {
		root.pending++
	}
	root.readPending += addRead
	root.scopeReads[cp.target.Scope] += addRead
	cp.workRead = cp.workRead || read
	s.files[uri] = &cp
}

func (s *workspaceIndex) enqueueAffected(uri source.URI, change index.Change) {
	for _, aff := range change.Affected {
		if aff != uri {
			s.enqueue(aff, false, shared.Related)
		}
	}
}

func (s *workspaceIndex) remove(uri source.URI) publication {
	old := s.files[uri]
	if old == nil {
		return publication{}
	}
	change, _ := s.facts.Remove(uri)
	s.summaryBytes -= old.bytes
	delete(s.files, uri)
	if root := s.roots[old.root]; root != nil {
		delete(root.deferredDomain, uri)
		w := wt.B2i(s.queue.Waiting(uri))
		wr := w * wt.B2i(old.workRead)
		root.pending -= w
		root.readPending -= wr
		root.scopeReads[old.target.Scope] -= wr
		root.issues[old.target.Scope] -= wt.B2i(old.err != nil || old.incomplete)
		root.scopeInvalid[old.target.Scope] -= wt.B2i(old.invalidated)
		root.projectGeneration[old.target.Scope] += uint64(wt.B2i(hasProject(old.summary)))
	}
	s.queue.Remove(uri)
	delete(s.queueStarted, uri)
	s.enqueueAffected(uri, change)
	return publication{uri: old.spelling, diagnostics: []analysis.Diagnostic{}}
}

func (s *workspaceIndex) startScan(root *indexedRoot) {
	if root.catalog != nil {
		root.scanPass, root.discovered, root.scanComplete, root.finalDomain, root.passActive = root.membership.Start(), false, false, true, true
		root.scanner, root.err = shared.NewScanner([]string{root.catalog.Input.Root}, shared.ScanOptions{Extensions: []string{".yaml", ".yml"}, ExcludeDirs: root.catalog.ScanExclusions(), MaxDirectories: indexFileLimit})
	}
}

func (s *workspaceIndex) clearRootFilesLocked(root string, toMap map[source.URI]publication, toSlice *[]publication) {
	for uri, file := range s.files {
		if file.root == root {
			p := s.remove(uri)
			if toMap != nil {
				toMap[uri] = p
			} else {
				*toSlice = append(*toSlice, p)
			}
		}
	}
}

func (s *workspaceIndex) apply(ctx context.Context, roots []string, buffers map[string]buffer, override string, events workspaceEvents) ([]publication, map[source.URI]publication) {
	publications, resetClears := []publication{}, map[source.URI]publication{}
	var prevRoots []string
	var oldOverride string
	s.withLock(func() {
		prevRoots, oldOverride, s.rootOrder, s.override = slices.Clone(s.rootOrder), s.override, slices.Clone(roots), override
		for root, prev := range s.roots {
			if !slices.Contains(roots, root) {
				if prev.scanner != nil {
					_ = prev.scanner.Close()
				}
				s.clearRootFilesLocked(root, nil, &publications)
				delete(s.roots, root)
				delete(s.configEvents, root)
				delete(s.reconcileEvents, root)
			}
		}
	})
	ownershipChanged := func(root string) bool {
		return slices.ContainsFunc(append(slices.Clone(prevRoots), roots...), func(c string) bool {
			return slices.Contains(prevRoots, c) != slices.Contains(roots, c) && (wt.PathWithin(root, c) || wt.PathWithin(c, root))
		})
	}
	for _, path := range roots {
		var prev *indexedRoot
		var configEvent, reconcileEvent uint64
		var reset, forced bool
		s.withRLock(func() {
			prev, configEvent, reconcileEvent = s.roots[path], s.configEvents[path], s.reconcileEvents[path]
			reset, forced = prev == nil || ownershipChanged(path) || oldOverride != override, events.reset[path]
		})
		if !reset && !forced && !events.reconcile[path] {
			continue
		}
		cfgPath := configFile(path)
		configSpelling := workspace.FileURI(cfgPath)
		var config *string
		var err error
		for uri, b := range buffers {
			if p, _ := workspace.PathFromURI(uri); p == cfgPath {
				configSpelling = uri
				if b.unavailable != "" {
					err = &workspace.Error{Code: "INPUT_BUDGET_EXCEEDED", Message: b.unavailable}
				} else {
					t := b.snapshot.Text()
					config = &t
				}
			}
		}
		var catalog *workspace.Catalog
		if err == nil {
			catalog, err = workspace.Prepare(ctx, path, override, config, roots)
		}
		configNotified := events.files[workspace.FileURI(cfgPath)] || slices.ContainsFunc(slices.Collect(maps.Keys(events.files)), func(sp string) bool { p, _ := workspace.PathFromURI(sp); return p == cfgPath })
		if !reset && (!forced || configNotified) && err == nil && prev.catalog != nil && reflect.DeepEqual(prev.catalog.Input.Config, catalog.Input.Config) && reflect.DeepEqual(prev.catalog.Input.Targets, catalog.Input.Targets) {
			s.withLock(func() { prev.configEvent = configEvent })
			continue
		}
		s.withLock(func() {
			if prev != nil && prev.scanner != nil {
				_ = prev.scanner.Close()
			}
			var clearTarget map[source.URI]publication
			if err == nil {
				clearTarget = resetClears
			}
			s.clearRootFilesLocked(path, clearTarget, &publications)
			root := &indexedRoot{
				catalog:           catalog,
				err:               err,
				issues:            map[string]int{},
				scopeReads:        map[string]int{},
				scopeInvalid:      map[string]int{},
				projectGeneration: map[string]uint64{},
				deferredDomain:    map[source.URI]bool{},
				configEvent:       configEvent,
				reconcileTarget:   reconcileEvent,
			}
			s.roots[path] = root
			if err == nil {
				s.startScan(root)
			} else {
				publications = append(publications, publication{uri: configSpelling, diagnostics: []analysis.Diagnostic{inputDiagnostic(configSpelling, err)}})
			}
		})
	}
	s.withLock(func() {
		open, resolver, openChanged := map[source.URI]buffer{}, workspace.NewPathResolver(), false
		for uri, b := range buffers {
			if path, err := resolver.PathFromURI(uri); err == nil && workspace.Owner(roots, path) != "" {
				canonical := canonURI(path)
				b.uri = uri
				open[canonical] = b
				if old, existed := s.open[canonical]; !existed || s.files[canonical] == nil || old.revision != b.revision || old.version != b.version || old.unavailable != b.unavailable || old.snapshot.URI() != b.snapshot.URI() {
					openChanged = true
					s.enqueue(canonical, true, shared.Current)
					if root := s.roots[workspace.Owner(roots, path)]; root != nil && root.scanner != nil {
						_ = root.scanner.Prioritize(filepath.Dir(path))
					}
				}
			}
		}
		for uri := range s.open {
			if _, exists := open[uri]; !exists {
				openChanged = true
				s.enqueue(uri, true, shared.Related)
			}
		}
		s.open = open
		if openChanged {
			s.emitPhaseLocked("applySyncOpen", "")
		}
		for spelling := range events.files {
			path, err := workspace.PathFromURI(spelling)
			root := s.roots[workspace.Owner(roots, path)]
			if err != nil || root == nil || root.catalog == nil {
				continue
			}
			uri := canonURI(path)
			if s.files[uri] != nil || isYAMLPath(path) {
				s.enqueue(uri, true, shared.Related)
			}
			isChart := filepath.Base(path) == "Chart.yaml"
			if !isChart && !slices.ContainsFunc(root.catalog.Input.Config.Repositories, func(repo workspace.Repository) bool {
				base := filepath.Join(root.catalog.Input.Root, repo.Path)
				return wt.PathWithin(base, path) || wt.PathWithin(path, base)
			}) {
				continue
			}
			for cand, file := range s.files {
				if file.root != root.catalog.Input.Root {
					continue
				}
				if isChart && wt.PathWithin(filepath.Dir(path), file.path) {
					s.enqueue(cand, true, shared.Related)
					continue
				}
				for _, repo := range root.catalog.Input.Config.Repositories {
					if base := filepath.Join(root.catalog.Input.Root, repo.Path); wt.PathWithin(base, path) || wt.PathWithin(path, base) {
						for _, ref := range file.summary.Repositories {
							target := filepath.Join(base, ref.Path)
							if ref.RepoURL == repo.RepoURL && ref.TargetRevision == repo.TargetRevision && (wt.PathWithin(path, target) || wt.PathWithin(target, path)) {
								s.enqueue(cand, false, shared.Related)
							}
						}
					}
				}
			}
		}
		for path := range events.reconcile {
			if root := s.roots[path]; root != nil && root.catalog != nil {
				root.reconcileTarget = s.reconcileEvents[path]
				if root.scanner == nil {
					s.startScan(root)
				} else {
					root.rescan = true
				}
			}
		}
	})
	return publications, resetClears
}

func inputDiagnostic(uri string, err error) analysis.Diagnostic {
	if err == nil {
		return analysis.Diagnostic{}
	}
	code := "ANALYSIS_INCOMPLETE"
	if e, ok := err.(*workspace.Error); ok {
		code = e.Code
	}
	if errors.Is(err, shared.ErrLimit) || errors.Is(err, index.ErrLimit) {
		code = "INPUT_BUDGET_EXCEEDED"
	}
	return diag(uri, code, 1, err.Error())
}

func retainedFileBytes(f *indexedFile) int {
	n := 256 + len(f.uri) + len(f.path) + len(f.spelling) + len(f.root) + len(f.target.Scope) + f.summary.Bytes
	for _, list := range [][]analysis.Diagnostic{f.schema, f.diagnostics} {
		for _, v := range list {
			n += 96 + len(v.URI) + len(v.Code) + len(v.Source) + len(v.TargetID) + len(v.Message)
		}
	}
	return n
}

func boundedDiagnostics(values []analysis.Diagnostic) ([]analysis.Diagnostic, bool) {
	limited := len(values) > 256
	if limited {
		values = values[:256]
	}
	out := slices.Clone(values)
	for i := range out {
		if len(out[i].Message) > 4096 {
			out[i].Message, limited = out[i].Message[:4096]+"\u2026", true
		}
		out[i].URI = strings.Clone(out[i].URI)
		out[i].Code = strings.Clone(out[i].Code)
		out[i].Source = strings.Clone(out[i].Source)
		out[i].TargetID = strings.Clone(out[i].TargetID)
		out[i].Message = strings.Clone(out[i].Message)
	}
	return out, limited
}

func (s *workspaceIndex) scopeComplete(root *indexedRoot, scope string) bool {
	return s.scopeCompleteExcluding(root, scope, false, "")
}

func (s *workspaceIndex) scopeCompleteExcluding(root *indexedRoot, scope string, heldRead bool, readScope string) bool {
	if root == nil || root.catalog == nil || root.err != nil || !root.discovered || !root.scanComplete || strings.HasPrefix(scope, "isolated:") || s.configEvents[root.catalog.Input.Root] != root.configEvent || s.reconcileEvents[root.catalog.Input.Root] != root.reconcileEvent || root.issues[scope] != 0 || root.issues[""] != 0 || root.scopeInvalid[scope] != 0 || root.scopeInvalid[""] != 0 {
		return false
	}
	sr, srEmpty := root.scopeReads[scope], root.scopeReads[""]
	if heldRead {
		if readScope == scope {
			sr--
		}
		if readScope == "" {
			srEmpty--
		}
	}
	return sr <= 0 && srEmpty <= 0
}

func hasProject(summary analysis.Summary) bool {
	return slices.ContainsFunc(summary.Documents, func(d analysis.Document) bool { return d.Kind == "AppProject" })
}

func collectFactKeys(facts index.Facts, references bool) map[index.Key]bool {
	keys := map[index.Key]bool{}
	for _, ref := range facts.References {
		keys[ref.Target] = true
	}
	for _, dep := range facts.Dependencies {
		keys[dep] = true
	}
	if references {
		for _, sym := range facts.Symbols {
			keys[sym.Key] = true
		}
	}
	return keys
}

func (s *workspaceIndex) related(file *indexedFile, facts index.Facts, references bool, candidates *index.SymbolQueryResult) ([]analysis.Document, bool) {
	docs, seen := slices.Clone(file.summary.Documents), map[source.URI]bool{file.uri: true}
	add := func(uri source.URI) {
		f := s.files[uri]
		if !seen[uri] && fileOK(f) {
			docs = append(docs, f.summary.Documents...)
		}
		seen[uri] = true
	}
	scope := indexScope(file.root, file.target.Scope)
	for key := range collectFactKeys(facts, references) {
		defs, _ := s.facts.Definitions(scope, key)
		for _, def := range defs {
			add(def.URI)
		}
		if references {
			users, _ := s.facts.Dependents(scope, key)
			for _, u := range users {
				add(u)
			}
		}
	}
	if candidates == nil {
		return docs, true
	}
	complete := candidates.Complete && !candidates.Truncated
	for _, cand := range candidates.Items {
		if cur := s.files[cand.URI]; !fileOK(cur) || cur.revision != cand.Revision || cur.root != file.root || cur.target.Scope != file.target.Scope {
			complete = false
		} else {
			add(cand.URI)
		}
	}
	return docs, complete
}

func (s *workspaceIndex) domain(ctx context.Context, file *indexedFile, heldRead bool, readScope string) ([]analysis.Diagnostic, int) {
	if len(file.summary.Documents) == 0 {
		return file.schema, 0
	}
	var catalog *workspace.Catalog
	var docs []analysis.Document
	complete := false
	s.withRLock(func() {
		if root := s.roots[file.root]; root != nil && root.catalog != nil {
			entry, _, _ := s.facts.GetFile(file.uri)
			catalog, complete = root.catalog, s.scopeCompleteExcluding(root, file.target.Scope, heldRead, readScope)
			docs, _ = s.related(file, entry.Facts, false, nil)
		}
	})
	if catalog == nil {
		return file.schema, 0
	}
	paths, err := catalog.LocalPaths(ctx, file.summary.Repositories)
	if err != nil {
		return append(slices.Clone(file.schema), inputDiagnostic(file.spelling, err)), len(docs)
	}
	diags := slices.Clone(file.schema)
	for _, d := range analysis.Domain(docs, analysis.DomainOptions{
		Context:               ctx,
		Complete:              complete,
		ControlPlaneNamespace: catalog.Input.Config.ControlPlaneNamespace,
		ReferencePolicy:       catalog.Input.Config.ReferencePolicy,
		LocalPaths:            paths,
	}) {
		if d.URI == file.spelling {
			diags = append(diags, d)
		}
	}
	return diags, len(docs)
}

func (s *workspaceIndex) emitPhase(step string, uri source.URI) {
	if s.tracePhase != nil {
		s.tracePhase(step, uri)
	}
}

func (s *workspaceIndex) emitPhaseLocked(step string, uri source.URI) {
	if s.tracePhaseLocked != nil {
		s.tracePhaseLocked(step, uri)
	}
}

func (s *workspaceIndex) process(ctx context.Context, uri source.URI, read bool, readScope string, releaseReadLocked func(), analyzer *analysis.Analyzer, result *completed) {
	var old *indexedFile
	var root *indexedRoot
	var b buffer
	var opened bool
	var rootPath, path string
	s.withRLock(func() {
		old = s.files[uri]
		b, opened = s.open[uri]
		if old != nil && old.path != "" {
			path = old.path
			rootPath = workspace.Owner(s.rootOrder, path)
			root = s.roots[rootPath]
		}
	})
	if path == "" {
		path, _ = workspace.PathFromURI(string(uri))
		s.withRLock(func() {
			old, rootPath = s.files[uri], workspace.Owner(s.rootOrder, path)
			b, opened = s.open[uri]
			root = s.roots[rootPath]
		})
	}
	if old == nil || root == nil || root.catalog == nil {
		s.emitPhase("workerReadMeta", uri)
		return
	}
	expectedEvent, catalog, file := old.event, root.catalog, old
	spelling := string(uri)
	if opened {
		spelling = cmp.Or(string(b.snapshot.URI()), b.uri, string(uri))
	}
	s.emitPhase("workerReadMeta", uri)
	if read || old.revision == 0 {
		target, included, err := catalog.Select(path, opened)
		removeFile := func() {
			var p publication
			s.withLock(func() {
				if cur := s.files[uri]; cur != nil && cur.event == expectedEvent {
					p = s.remove(uri)
				}
			})
			if p.uri != "" {
				result.publications = append(result.publications, p)
				result.unchIn = false
			}
		}
		if err == nil && !included {
			removeFile()
			return
		}
		var snapshot source.Snapshot
		didDiskRead := false
		if opened {
			if b.unavailable != "" {
				err = fmt.Errorf("%s", b.unavailable)
				s.emitPhase("workerDiskBegin", uri)
			} else if cur, stillOpen := s.documents.Snapshot(b.snapshot.URI()); !stillOpen || cur.Revision() != b.snapshot.Revision() {
				s.emitPhase("workerDiskBegin", uri)
				return
			} else {
				snapshot = b.snapshot
				s.emitPhase("workerDiskBegin", uri)
			}
		} else if err == nil {
			if ticket, beginErr := s.documents.BeginRead(source.URI(spelling)); beginErr != nil {
				err = beginErr
				s.emitPhase("workerDiskBegin", uri)
			} else {
				s.emitPhase("workerDiskBegin", uri)
				didDiskRead = true
				if text, readErr := workspace.ReadFile(ctx, path); readErr != nil {
					result.stats.DiskReads++
					s.documents.DiscardRead(ticket)
					err = readErr
				} else {
					result.stats.DiskReads++
					snapshot, err = s.documents.PublishRead(ticket, text)
				}
			}
		}
		if !opened && os.IsNotExist(err) {
			removeFile()
			if didDiskRead {
				s.emitPhase("workerDiskRead", uri)
			}
			return
		}
		if errors.Is(err, shared.ErrStale) || errors.Is(err, shared.ErrOverlay) {
			if didDiskRead {
				s.emitPhase("workerDiskRead", uri)
			}
			return
		}
		if didDiskRead {
			s.emitPhase("workerDiskRead", uri)
		}
		file = &indexedFile{uri: uri, path: path, spelling: spelling, root: rootPath, target: target, err: err, event: expectedEvent}
		if snapshot.URI() != "" {
			if opened && b.hasHash {
				file.hash, file.revision = b.hash, snapshot.Revision()
			} else {
				file.hash, file.revision = sha256.Sum256([]byte(snapshot.Text())), snapshot.Revision()
			}
		}
		same := err == nil && old.err == nil && old.hash == file.hash && old.target == target && old.spelling == spelling
		if same {
			cp := *old
			file, cp.revision, cp.invalidated = &cp, snapshot.Revision(), false
		} else if err == nil {
			checked := analysis.Result{}
			if workspace.IsHelmTemplate(rootPath, path, snapshot) {
				checked.Incomplete = true
				if analysis.HelmSourceOwned(ctx, snapshot) {
					checked.Diagnostics = append(checked.Diagnostics, diag(spelling, "HELM_UNRENDERED", 3, helmUnrenderedMsg))
				}
			} else {
				analyzer.BeginFile()
				checked, err = analyzer.Analyze(ctx, snapshot, target.Version)
				analyzer.BeginFile()
				result.stats.ParsedFiles++
			}
			if err == nil {
				limited := false
				file.summary = analysis.Summarize(checked.Documents, catalog.Input.Config.ControlPlaneNamespace)
				file.schema, limited = boundedDiagnostics(checked.Diagnostics)
				file.incomplete = checked.Incomplete || limited
			}
		}
		aborted := false
		s.withLock(func() {
			cur := s.files[uri]
			if cur == nil || cur.event != expectedEvent {
				aborted = true
				return
			}
			if err == nil && s.summaryBytes-cur.bytes+retainedFileBytes(file) > indexSummaryBytes {
				err = errSummaryBudget
			}
			change := index.Change{}
			if err == nil {
				if ticket, bErr := s.facts.Begin(uri, indexScope(rootPath, target.Scope), file.revision); bErr != nil {
					err = bErr
				} else if same {
					change, err = s.facts.Reuse(ticket)
					wt.Add(ctx, "indexFactReuses", 1)
				} else {
					change, err = s.facts.Commit(ticket, file.summary.Facts)
				}
			}
			if err != nil {
				file.err, file.incomplete, file.summary, file.schema = err, true, analysis.Summary{}, []analysis.Diagnostic{inputDiagnostic(spelling, err)}
				change, _ = s.facts.Remove(uri)
			}
			root.issues[cur.target.Scope] -= wt.B2i(cur.err != nil || cur.incomplete)
			root.issues[file.target.Scope] += wt.B2i(file.err != nil || file.incomplete)
			root.scopeInvalid[cur.target.Scope] -= wt.B2i(cur.invalidated)
			file.invalidated, file.seen, file.workRead, file.summary.Facts = false, root.membership.Observe(), cur.workRead, index.Facts{}
			file.bytes = retainedFileBytes(file)
			s.summaryBytes, s.files[uri] = s.summaryBytes+file.bytes-cur.bytes, file
			root.projectGeneration[file.target.Scope] += uint64(wt.B2i(!same && (hasProject(cur.summary) || hasProject(file.summary))))
			root.finalDomain = root.finalDomain || cur.incomplete != file.incomplete || (cur.err != nil) != (file.err != nil)
			s.enqueueAffected(uri, change)
		})
		s.emitPhase("workerCommitFacts", uri)
		if aborted {
			return
		}
		if !same {
			result.unchIn = false
		}
	}
	diags, count := s.domain(ctx, file, read, readScope)
	result.stats.DomainDocuments += count
	diags, limited := boundedDiagnostics(diags)
	s.emitPhase("workerDomainRead", uri)
	phase, ok := "workspace", false
	s.withLock(func() {
		cur := s.files[uri]
		if cur == nil || cur.event != expectedEvent || cur.invalidated {
			releaseReadLocked()
			return
		}
		cp := *cur
		cp.diagnostics = diags
		ok, cp.bytes = true, retainedFileBytes(&cp)
		if limited || s.summaryBytes-cur.bytes+cp.bytes > indexSummaryBytes {
			hadProject := hasProject(cur.summary)
			overflowErr := fmt.Errorf("workspace diagnostics exceed retained budget")
			overflowDiag := inputDiagnostic(spelling, overflowErr)
			cp.summary, cp.err, cp.incomplete = analysis.Summary{}, overflowErr, true
			cp.schema = []analysis.Diagnostic{overflowDiag}
			cp.diagnostics = []analysis.Diagnostic{overflowDiag}
			root.issues[cur.target.Scope] += wt.B2i(!cur.incomplete && cur.err == nil)
			root.projectGeneration[cur.target.Scope] += uint64(wt.B2i(hadProject))
			root.finalDomain = root.finalDomain || !cur.incomplete || cur.err == nil || hadProject
			cp.bytes, diags = retainedFileBytes(&cp), cp.diagnostics
			s.summaryBytes, s.files[uri] = s.summaryBytes+cp.bytes-cur.bytes, &cp
			change, _ := s.facts.Remove(uri)
			s.enqueueAffected(uri, change)
		} else {
			s.summaryBytes, s.files[uri] = s.summaryBytes+cp.bytes-cur.bytes, &cp
		}
		releaseReadLocked()
		if !root.discovered || root.scopeReads[cur.target.Scope] > 0 || root.scopeReads[""] > 0 {
			phase = "document"
			if root.discovered {
				root.deferredDomain[uri] = true
			}
		}
	})
	s.emitPhase("workerCommitDiag", uri)
	if ok {
		var ver *int
		if opened {
			v := b.version
			ver = &v
		}
		result.publications = append(result.publications, publication{phase, spelling, ver, diags})
	}
}

type poppedWork struct {
	job       shared.WorkTicket
	root      *indexedRoot
	read      bool
	readScope string
}

func (s *workspaceIndex) popBatchLocked(ctx context.Context, maxN int) []poppedWork {
	if maxN <= 0 {
		return nil
	}
	var batch []poppedWork
	for len(batch) < maxN {
		job, ok := s.queue.Pop()
		if !ok {
			break
		}
		if start, has := s.queueStarted[job.URI]; has {
			wt.Queue(ctx, time.Since(start))
			delete(s.queueStarted, job.URI)
		}
		var root *indexedRoot
		var read bool
		var readScope string
		if file := s.files[job.URI]; file != nil {
			cp := *file
			root, read, readScope, cp.workRead, s.files[job.URI] = s.roots[file.root], file.workRead, file.target.Scope, false, &cp
		}
		batch = append(batch, poppedWork{job: job, root: root, read: read, readScope: readScope})
		s.emitPhaseLocked("workerPop", job.URI)
	}
	return batch
}

func (s *workspaceIndex) runPopped(ctx context.Context, w poppedWork, analyzer *analysis.Analyzer, out *completed) {
	defer func() { s.emitPhase("workerComplete", w.job.URI) }()
	defer s.queue.Complete(w.job)
	defer func() {
		if w.root != nil {
			s.withLock(func() { w.root.pending-- })
		}
	}()
	fileCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	released := false
	releaseReadLocked := func() {
		if w.read && !released {
			released = true
			if w.root != nil {
				w.root.readPending--
				w.root.scopeReads[w.readScope]--
				if w.root.discovered && w.root.readPending == 0 && !w.root.rescan {
					w.root.reconcileEvent = w.root.reconcileTarget
				}
			}
		}
	}
	defer func() {
		if w.read && !released {
			s.withLock(releaseReadLocked)
		}
	}()
	s.process(fileCtx, w.job.URI, w.read, w.readScope, releaseReadLocked, analyzer, out)
}

func (s *workspaceIndex) processNext(ctx context.Context, result *completed) bool {
	var batch []poppedWork
	s.withLock(func() { batch = s.popBatchLocked(ctx, 1) })
	if len(batch) == 0 {
		return false
	}
	s.runPopped(ctx, batch[0], &s.analyzer, result)
	return true
}

func (s *workspaceIndex) advance(ctx context.Context, epoch uint64, roots []string, buffers map[string]buffer, override string, events workspaceEvents) completed {
	started := time.Now()
	s.withLock(func() { s.running = true })
	defer s.withLock(func() {
		s.running = false
		if s.closed {
			for _, r := range s.roots {
				if r.scanner != nil {
					_ = r.scanner.Close()
				}
			}
		}
	})
	result := completed{epoch: epoch, incremental: s, unchIn: true, failures: map[string]error{}, stats: runStats{Scope: "incremental", Phase: "indexing"}}
	var resetClears map[source.URI]publication
	result.publications, resetClears = s.apply(ctx, roots, buffers, override, events)
	s.withLock(func() {
		for path, root := range s.roots {
			if root.passActive {
				result.stats.FullScan = true
				result.stats.AcquisitionRoots = append(result.stats.AcquisitionRoots, path)
			}
		}
	})
	for _, path := range roots {
		var root *indexedRoot
		canScan := false
		s.withRLock(func() { root = s.roots[path]; canScan = root != nil && root.scanner != nil && s.queue.Backlog() == 0 })
		if !canScan || s.queue.Len() >= indexQueueLimit-indexScanWork {
			continue
		}
		batch, err := root.scanner.Next(ctx, indexScanWork)
		s.withLock(func() {
			result.stats.DiscoveryWork += batch.Visited
			for _, fp := range batch.Files {
				uri := canonURI(fp)
				if _, inc, selErr := root.catalog.Select(fp, false); workspace.Owner(roots, fp) != root.catalog.Input.Root || (selErr == nil && !inc) {
					continue
				}
				if s.files[uri] == nil && len(s.files) >= indexFileLimit {
					if root.scanner != nil {
						_ = root.scanner.Close()
					}
					root.err, root.scanner, root.discovered, root.scanComplete = errFileLimit, nil, true, false
					break
				}
				old := s.files[uri]
				if old == nil || !root.membership.Seen(old.seen) {
					s.enqueue(uri, true, shared.Background)
				}
			}
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				root.err = err
			}
			if batch.Done && root.scanner != nil {
				root.discovered, root.scanComplete = true, batch.Complete
				if !batch.Complete && root.err == nil {
					root.err = errDiscoveryIncomplete
				}
				_ = root.scanner.Close()
				root.scanner = nil
				if root.membership.Finish(root.scanPass, batch.Complete) {
					for uri, file := range s.files {
						if _, opened := s.open[uri]; file.root == path && root.scanPass.Missing(file.seen) && !opened {
							result.publications = append(result.publications, s.remove(uri))
						}
					}
				}
				if root.readPending == 0 && !root.rescan {
					root.reconcileEvent = root.reconcileTarget
				}
			}
		})
	}
	maxWave := min(runtime.GOMAXPROCS(0), 8)
	if s.traceMaxWave > 0 {
		maxWave = min(maxWave, s.traceMaxWave)
	}
	for processed := 0; processed < indexBatchFiles && ctx.Err() == nil && (processed == 0 || time.Since(started) < 40*time.Millisecond); {
		want := min(maxWave, indexBatchFiles-processed)
		var batch []poppedWork
		s.withLock(func() {
			batch = s.popBatchLocked(ctx, want)
			if len(batch) == 0 && len(s.files) <= indexBatchFiles-(processed+1) && s.enqueueReadyDomainLocked() {
				batch = s.popBatchLocked(ctx, want)
			}
		})
		if len(batch) == 0 {
			break
		}
		if len(batch) == 1 {
			s.runPopped(ctx, batch[0], &s.analyzer, &result)
			processed++
			continue
		}
		subResults := make([]completed, len(batch))
		var wg sync.WaitGroup
		wg.Add(len(batch))
		for idx, w := range batch {
			subResults[idx].unchIn = true
			go func(idx int, w poppedWork) {
				defer wg.Done()
				wa := newAnalyzer(s.schemas)
				s.runPopped(ctx, w, wa, &subResults[idx])
			}(idx, w)
		}
		wg.Wait()
		for i := range subResults {
			sr := &subResults[i]
			result.publications = append(result.publications, sr.publications...)
			result.unchIn = result.unchIn && sr.unchIn
			result.stats.DiskReads += sr.stats.DiskReads
			result.stats.ParsedFiles += sr.stats.ParsedFiles
			result.stats.DomainDocuments += sr.stats.DomainDocuments
		}
		processed += len(batch)
	}
	s.withLock(func() {
		for uri, clearPub := range resetClears {
			if s.files[uri] == nil {
				result.publications = append(result.publications, clearPub)
			}
		}
		s.enqueueReadyDomainLocked()
		for path, root := range s.roots {
			if root.catalog != nil {
				result.inputs = append(result.inputs, root.catalog.Input)
				if root.discovered && root.pending == 0 && root.rescan {
					root.rescan = false
					s.startScan(root)
				}
			}
			if root.err != nil {
				result.failures[path] = root.err
				uri := workspace.FileURI(configFile(path))
				if s.open[source.URI(uri)].uri != "" {
					uri = s.open[source.URI(uri)].uri
				}
				result.publications = append(result.publications, publication{uri: uri, diagnostics: []analysis.Diagnostic{inputDiagnostic(uri, root.err)}})
			}
			if root.discovered && root.readPending == 0 && !root.rescan {
				root.reconcileEvent = root.reconcileTarget
			}
			if root.discovered && root.pending == 0 && !root.rescan {
				root.passActive = false
			}
			result.more = result.more || root.scanner != nil || root.pending > 0
		}
		state := "Ready"
		if result.more {
			state = "Indexing"
		}
		result.stats.QueueDepth, result.stats.SummaryBytes, result.stats.KnownFiles, result.stats.State = s.queue.Len(), s.summaryBytes, len(s.files), state
		for _, root := range s.roots {
			if !root.discovered && root.catalog != nil {
				result.stats.State = "Discovering"
			}
			if root.err != nil || slices.ContainsFunc(slices.Collect(maps.Values(root.issues)), func(n int) bool { return n > 0 }) {
				result.stats.State = "Limited"
			}
		}
	})
	result.stats.Complete, result.stats.ElapsedMilliseconds = !result.more && result.stats.State == "Ready", time.Since(started).Milliseconds()
	return result
}

func (s *workspaceIndex) lookupPath(path string) (file *indexedFile, cat *workspace.Catalog, complete bool) {
	s.withRLock(func() {
		file = s.files[canonURI(path)]
		root := s.roots[workspace.Owner(s.rootOrder, path)]
		if root != nil && (root.catalog == nil || root.configEvent == s.configEvents[root.catalog.Input.Root]) {
			cat, complete = root.catalog, file != nil && s.scopeComplete(root, file.target.Scope)
		}
	})
	return
}

func (s *workspaceIndex) lookup(uri string) (file *indexedFile, cat *workspace.Catalog, complete bool) {
	if path, err := workspace.PathFromURI(uri); err == nil {
		return s.lookupPath(path)
	}
	return
}

func (s *workspaceIndex) retryPublications(values []publication, buffers map[string]buffer) (clears []publication) {
	opened := map[source.URI]bool{}
	for sp := range buffers {
		if path, err := workspace.PathFromURI(sp); err == nil {
			opened[canonURI(path)] = true
		}
	}
	s.withLock(func() {
		for _, v := range values {
			if path, err := workspace.PathFromURI(v.uri); err == nil {
				if uri := canonURI(path); s.files[uri] != nil {
					s.enqueue(uri, false, shared.Related)
				} else if !opened[uri] && len(v.diagnostics) == 0 {
					clears = append(clears, publication{uri: v.uri, diagnostics: []analysis.Diagnostic{}})
				}
			}
		}
	})
	return
}

func (s *workspaceIndex) enqueueReadyDomainLocked() bool {
	enqueued := false
	triggered := false
	for path, root := range s.roots {
		if root.catalog == nil {
			continue
		}
		if root.discovered && root.readPending == 0 && root.finalDomain {
			triggered = true
			root.finalDomain = false
			for uri, file := range s.files {
				_, opened := s.open[uri]
				if file.root == path && (len(file.summary.Documents) > 0 || len(file.schema) > 0 || file.incomplete || opened) {
					s.enqueue(uri, false, shared.Background)
					enqueued = true
				}
			}
		}
		for uri := range root.deferredDomain {
			file := s.files[uri]
			ready := file != nil && root.scopeReads[file.target.Scope] == 0 && root.scopeReads[""] == 0
			if file == nil || ready {
				triggered = true
				delete(root.deferredDomain, uri)
			}
			if ready {
				s.enqueue(uri, false, shared.Related)
				enqueued = true
			}
		}
	}
	if triggered {
		s.emitPhaseLocked("enqueueReadyDomain", "")
	}
	return enqueued
}

const maxChartScanFiles = 10000

type chartAppProjectScan struct {
	docs         []analysis.Document
	openFiles    []workspace.File
	replacedURIs map[source.URI]bool
	touchedDisk  bool
}

func excludedChartDir(name string) bool {
	return name == ".git" || name == "node_modules" || name == "vendor" || name == ".argo-ls"
}

func (s *workspaceIndex) scanChartAppProjects(ctx context.Context, catalog *workspace.Catalog, target workspace.Target, selfPath, templatesDir string, buffers map[string]buffer, checkIndex bool) (chartAppProjectScan, error) {
	var res chartAppProjectScan
	openByPath := map[string]buffer{}
	for u, b := range buffers {
		bp := b.path
		if bp == "" {
			var err error
			bp, err = workspace.PathFromURI(u)
			if err != nil {
				continue
			}
		}
		if bp != selfPath && isYAMLPath(bp) && wt.PathWithin(templatesDir, bp) {
			if st, err := os.Lstat(bp); err == nil && st.Mode()&os.ModeSymlink != 0 {
				continue
			}
			openByPath[bp] = b
		}
	}
	var allPaths []string
	seenPath := map[string]bool{}
	visited := 0
	walkErr := filepath.WalkDir(templatesDir, func(p string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if p != templatesDir && excludedChartDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		visited++
		if visited > maxChartScanFiles {
			return fs.SkipAll
		}
		if p == selfPath || !isYAMLPath(p) {
			return nil
		}
		seenPath[p] = true
		allPaths = append(allPaths, p)
		return nil
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return res, ctxErr
	}
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		return res, nil
	}
	for bp := range openByPath {
		if !seenPath[bp] {
			seenPath[bp] = true
			allPaths = append(allPaths, bp)
		}
	}
	if len(allPaths) == 0 {
		return res, nil
	}
	slices.Sort(allPaths)
	var indexedClean map[string]bool
	if checkIndex {
		indexedClean = map[string]bool{}
		if err := s.withQueryRLock(ctx, func() error {
			if _, err := s.checkCatalog(catalog.Input.Root, catalog); err != nil {
				return err
			}
			for _, p := range allPaths {
				if _, isOpen := openByPath[p]; isOpen {
					continue
				}
				if f := s.files[canonURI(p)]; fileOK(f) && f.root == catalog.Input.Root && f.target.Scope == target.Scope {
					indexedClean[p] = true
				}
			}
			return nil
		}); err != nil {
			return res, err
		}
	}
	for _, p := range allPaths {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if indexedClean[p] {
			continue
		}
		b, isOpen := openByPath[p]
		candTarget, included, selErr := catalog.Select(p, isOpen)
		if selErr != nil || !included || candTarget.Scope != target.Scope {
			continue
		}
		var text string
		var candSnap source.Snapshot
		if isOpen {
			if res.replacedURIs == nil {
				res.replacedURIs = map[source.URI]bool{}
			}
			res.replacedURIs[canonURI(p)] = true
			if b.unavailable != "" {
				continue
			}
			candSnap = b.snapshot
			text = candSnap.Text()
			res.openFiles = append(res.openFiles, workspace.File{Snapshot: candSnap, Path: p, Target: candTarget})
		} else {
			res.touchedDisk = true
			var readErr error
			text, readErr = workspace.ReadFile(ctx, p)
			if err := ctx.Err(); err != nil {
				return res, err
			}
			if readErr != nil {
				continue
			}
		}
		wt.Add(ctx, "chartProjectScanFiles", 1)
		if !strings.Contains(text, "AppProject") {
			continue
		}
		if !isOpen {
			var snapErr error
			candSnap, snapErr = source.New(canonURI(p), 1, text)
			if snapErr != nil {
				continue
			}
		}
		docs := analysis.HelmSourceDocuments(ctx, candSnap, candTarget.Version)
		if err := ctx.Err(); err != nil {
			return res, err
		}
		for _, d := range docs {
			if d.Kind == "AppProject" {
				res.docs = append(res.docs, d)
				wt.Add(ctx, "chartProjectScanHits", 1)
			}
		}
	}
	return res, nil
}

func (s *workspaceIndex) query(ctx context.Context, m message, latest, local completed, buffers map[string]buffer, roots []string, override string, epoch uint64) completed {
	result := completed{epoch: epoch, editGeneration: latest.editGeneration, incremental: s}
	uri := queryURI(m)
	if uri == "" {
		result.err = fmt.Errorf("invalid query params")
		return result
	}
	localInput := func(docPath string) completed {
		res := analyze(ctx, epoch, roots, buffers, override, local, true, uri, s.schemas)
		res.editGeneration = latest.editGeneration
		if m.Method == "textDocument/definition" && res.err == nil && docPath != "" {
			if params, ok := parseParams(m.Params); ok {
				for _, in := range res.inputs {
					for _, snap := range in.Skipped {
						if string(snap.URI()) != uri {
							continue
						}
						cat := &workspace.Catalog{Input: in}
						tgt, inc, selErr := cat.Select(docPath, true)
						if selErr != nil || !inc {
							continue
						}
						docs := analysis.HelmSourceDocuments(ctx, snap, tgt.Version)
						scFiles := []workspace.File{{Snapshot: snap, Target: tgt, Output: true, Path: docPath}}
						if _, onProject := analysis.ProjectDefinitionTarget(docs, uri, params.Position); onProject {
							if _, tplDir, inChart := workspace.FindChartTemplates(in.Root, docPath); inChart {
								scan, scanErr := s.scanChartAppProjects(ctx, cat, tgt, docPath, tplDir, buffers, false)
								if scanErr != nil {
									res.err = scanErr
									return res
								}
								docs = append(docs, scan.docs...)
								scFiles = append(scFiles, scan.openFiles...)
							}
						}
						var resolveLocal func(context.Context, string, string, string, string) (string, bool)
						if len(in.Config.Repositories) > 0 {
							resolveLocal = cat.ResolveLocalFile
						}
						res.scopes = append(res.scopes, scopeResult{
							root:      in.Root,
							scope:     tgt.Scope,
							files:     scFiles,
							documents: docs,
							options: analysis.DomainOptions{
								Context:               ctx,
								ResolveLocalFile:      resolveLocal,
								ControlPlaneNamespace: in.Config.ControlPlaneNamespace,
								ReferencePolicy:       in.Config.ReferencePolicy,
							},
						})
						return res
					}
				}
			}
		}
		return res
	}
	var path string
	if b, ok := buffers[uri]; ok && b.path != "" {
		path = b.path
	} else {
		var err error
		path, err = workspace.PathFromURI(uri)
		if err != nil {
			result.err = err
			return result
		}
	}
	if workspace.Owner(roots, path) == "" {
		return completed{epoch: epoch}
	}
	old, catalog, complete := s.lookupPath(path)
	if catalog == nil || (override != "" && slices.ContainsFunc(catalog.Input.Targets, func(t workspace.Target) bool { return t.Version != override })) {
		return localInput(path)
	}
	cfgPathTarget := configFile(catalog.Input.Root)
	for sp, b := range buffers {
		cfgPath := b.path
		if cfgPath == "" {
			cfgPath, _ = workspace.PathFromURI(sp)
		}
		if cfgPath == cfgPathTarget && (b.unavailable != "" || len(catalog.Input.Targets) == 0 || catalog.Input.Targets[0].ConfigHash != sha256Text(b.snapshot.Text())) {
			return localInput(path)
		}
	}
	if filepath.Base(path) == ".argocd-ls.yaml" {
		if err := s.withQueryRLock(ctx, func() error {
			for rootPath, root := range s.roots {
				if root.catalog != nil {
					in := root.catalog.Input
					in.Complete = root.pending == 0
					for _, t := range root.catalog.Input.Targets {
						c := s.scopeComplete(root, t.Scope) && root.pending == 0
						in.Complete = in.Complete && c
						result.scopes = append(result.scopes, scopeResult{root: rootPath, scope: t.Scope, options: analysis.DomainOptions{Complete: c}})
					}
					result.inputs = append(result.inputs, in)
				}
			}
			for _, f := range s.files {
				result.publications = append(result.publications, publication{uri: f.spelling, diagnostics: f.diagnostics})
			}
			return nil
		}); err != nil {
			result.err = err
		}
		return result
	}
	_, openBuf, opened := findBufferPath(buffers, path)
	if opened && openBuf.unavailable != "" {
		result.err = fmt.Errorf("%s", openBuf.unavailable)
		return result
	}
	snapshot := openBuf.snapshot
	var snapHash [32]byte
	if opened {
		snapHash = bufferHash(openBuf)
	} else {
		text, err := workspace.ReadFile(ctx, path)
		if err != nil {
			result.err = err
			return result
		}
		rev := source.Revision(1)
		if old != nil {
			rev = old.revision
		}
		snapHash = sha256.Sum256([]byte(text))
		snapshot, err = source.New(source.URI(uri), rev, text)
		if err != nil {
			result.err = err
			return result
		}
		complete = complete && old != nil && old.hash == snapHash
	}
	file, included, skipped, err := catalog.File(snapshot, path, opened)
	if err != nil {
		result.err = err
		return result
	}
	if !included {
		return result
	}
	checked, reused := analysis.Result{}, false
	if skipped {
		if m.Method != "textDocument/definition" && m.Method != "textDocument/documentSymbol" {
			return result
		}
		checked.Documents, checked.Incomplete, reused = analysis.HelmSourceDocuments(ctx, snapshot, file.Target.Version), true, true
	} else {
		checked, reused = findCachedCheck(ctx, local, snapshot, file.Target)
	}
	if !reused {
		analyzer := newAnalyzer(s.schemas)
		for _, sc := range local.scopes {
			analyzer.ReuseSchemas(sc.documents)
		}
		checked, err = analyzer.Analyze(ctx, snapshot, file.Target.Version)
		if err != nil {
			result.err = err
			return result
		}
	}
	isDef := m.Method == "textDocument/definition"
	defParams, hasDefParams := rpcParams{}, false
	if isDef {
		defParams, hasDefParams = parseParams(m.Params)
	}
	recovered := false
	if isDef && checked.Incomplete && !skipped && hasDefParams {
		if rec := analysis.RecoverProjectUse(ctx, snapshot, file.Target.Version, defParams.Position); rec != nil {
			checked.Documents = append(slices.Clone(checked.Documents), *rec)
			recovered = true
		}
	}
	var chartScan chartAppProjectScan
	templatesDir := ""
	if isDef && hasDefParams {
		if _, onProject := analysis.ProjectDefinitionTarget(checked.Documents, string(snapshot.URI()), defParams.Position); onProject {
			if _, tplDir, inChart := workspace.FindChartTemplates(catalog.Input.Root, path); inChart {
				templatesDir = tplDir
				chartScan, err = s.scanChartAppProjects(ctx, catalog, file.Target, path, tplDir, buffers, true)
				if err != nil {
					result.err = err
					return result
				}
			}
		}
	}
	if m.Method == "textDocument/hover" || m.Method == "textDocument/documentSymbol" {
		var recEvent uint64
		if err := s.withQueryRLock(ctx, func() error {
			r, err := s.checkCatalog(catalog.Input.Root, catalog)
			if err != nil {
				return err
			}
			recEvent = r.reconcileEvent
			return nil
		}); err != nil {
			result.err = err
			return result
		}
		proof := &readProof{engine: s, catalog: catalog, scope: indexScope(catalog.Input.Root, file.Target.Scope), scopeName: file.Target.Scope, localOnly: true, diskLocal: !opened, reconcileEvent: recEvent, hashes: map[source.URI][32]byte{}}
		if !opened {
			proof.hashes[canonURI(path)] = snapHash
		}
		result.queryProof = proof
		result.inputs = []workspace.Input{catalog.Input}
		result.scopes = []scopeResult{{
			checked:   map[source.URI]analysis.Result{snapshot.URI(): checked},
			root:      catalog.Input.Root,
			scope:     file.Target.Scope,
			files:     []workspace.File{file},
			documents: checked.Documents,
			options: analysis.DomainOptions{
				Context:               ctx,
				ControlPlaneNamespace: catalog.Input.Config.ControlPlaneNamespace,
				ReferencePolicy:       catalog.Input.Config.ReferencePolicy,
			},
		}}
		return result
	}
	var summary analysis.Summary
	var facts index.Facts
	reusedSummary := false
	if old != nil && old.err == nil && !old.invalidated && old.hash == snapHash && old.target == file.Target && !skipped && !recovered {
		if err := s.withQueryRLock(ctx, func() error {
			if cur := s.files[old.uri]; cur == old {
				if entry, ok, _ := s.facts.GetFile(old.uri); ok && entry.Revision == old.revision {
					facts = entry.Facts
					summary = old.summary
					reusedSummary = true
				}
			}
			return nil
		}); err != nil {
			result.err = err
			return result
		}
	}
	if !reusedSummary {
		summary = analysis.Summarize(checked.Documents, catalog.Input.Config.ControlPlaneNamespace)
		facts = summary.Facts
	}
	selected := &indexedFile{uri: canonURI(path), path: path, spelling: string(snapshot.URI()), root: catalog.Input.Root, target: file.Target, hash: snapHash, summary: summary}
	allProjects := slices.Contains([]string{"textDocument/completion", "textDocument/codeAction", "codeAction/resolve"}, m.Method)
	references := slices.Contains([]string{analysisStatusM, "textDocument/references", "textDocument/codeAction", "codeAction/resolve"}, m.Method)
	var candidates *index.SymbolQueryResult
	var candGen uint64
	if allProjects {
		if err := s.withQueryRLock(ctx, func() error {
			r, err := s.checkCatalog(selected.root, catalog)
			if err != nil {
				return err
			}
			candGen = r.projectGeneration[selected.target.Scope]
			return nil
		}); err != nil {
			result.err = err
			return result
		}
		matches, err := s.facts.SymbolsWithPrefixContext(ctx, indexScope(selected.root, selected.target.Scope), analysis.ProjectKey(catalog.Input.Config.ControlPlaneNamespace, ""), "", 1000, workspaceSymbolWork/2)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				result.err = ctxErr
				return result
			}
			matches, allProjects = index.SymbolQueryResult{}, false
		}
		candidates = &matches
	}
	var documents []analysis.Document
	var proof *readProof
	var docPaths map[source.URI]string
	if templatesDir != "" {
		docPaths = map[source.URI]string{}
	}
	files := []workspace.File{file}
	if err := s.withQueryRLock(ctx, func() error {
		root, err := s.checkCatalog(selected.root, catalog)
		if err != nil {
			return err
		}
		if allProjects && root.projectGeneration[selected.target.Scope] != candGen {
			candidates, allProjects = &index.SymbolQueryResult{}, false
		}
		var candsComplete bool
		documents, candsComplete = s.related(selected, facts, references, candidates)
		result.candidatesTruncated, complete = !candsComplete, complete && candsComplete
		proof = &readProof{
			engine:            s,
			catalog:           catalog,
			scope:             indexScope(selected.root, selected.target.Scope),
			scopeName:         selected.target.Scope,
			complete:          complete,
			diskLocal:         chartScan.touchedDisk,
			reconcileEvent:    root.reconcileEvent,
			hashes:            map[source.URI][32]byte{},
			candidates:        map[index.Key][]index.Definition{},
			uses:              map[index.Key][]index.Use{},
			allProjects:       allProjects,
			projectGeneration: root.projectGeneration[selected.target.Scope],
		}
		if !opened {
			proof.hashes[selected.uri] = selected.hash
		}
		for key := range collectFactKeys(facts, references) {
			proof.candidates[key], _ = s.facts.Definitions(proof.scope, key)
			if references {
				proof.uses[key], _ = s.facts.References(proof.scope, key)
			}
		}
		seen := map[source.URI]bool{selected.uri: true}
		var resolver *workspace.PathResolver
		for _, doc := range documents {
			dURI := doc.Snapshot.URI()
			if seen[dURI] {
				continue
			}
			if rel := s.files[dURI]; rel != nil {
				seen[dURI] = true
				if chartScan.replacedURIs[dURI] {
					continue
				}
				if docPaths != nil {
					docPaths[dURI] = rel.path
				}
				proof.hashes[dURI], files = rel.hash, append(files, workspace.File{Snapshot: doc.Snapshot, Path: rel.path, Target: rel.target})
				continue
			}
			if resolver == nil {
				resolver = workspace.NewPathResolver()
			}
			p, _ := resolver.PathFromURI(string(dURI))
			if canonical := canonURI(p); !seen[canonical] {
				seen[canonical] = true
				if chartScan.replacedURIs[canonical] {
					continue
				}
				if rel := s.files[canonical]; rel != nil {
					if docPaths != nil {
						docPaths[dURI] = rel.path
					}
					proof.hashes[canonical], files = rel.hash, append(files, workspace.File{Snapshot: doc.Snapshot, Path: rel.path, Target: rel.target})
				}
			}
		}
		return nil
	}); err != nil {
		result.err = err
		return result
	}
	if len(chartScan.openFiles) > 0 {
		files = append(files, chartScan.openFiles...)
	}
	kept := slices.Clone(checked.Documents)
	if len(chartScan.docs) > 0 {
		kept = append(kept, chartScan.docs...)
	}
	var wsFactsDocs []analysis.Document
	for _, doc := range documents {
		dURI := doc.Snapshot.URI()
		if dURI == snapshot.URI() {
			continue
		}
		if len(chartScan.replacedURIs) > 0 {
			if chartScan.replacedURIs[dURI] {
				continue
			}
			if p, e := workspace.PathFromURI(string(dURI)); e == nil && chartScan.replacedURIs[canonURI(p)] {
				continue
			}
		}
		if templatesDir != "" {
			if p := docPaths[dURI]; p != "" && wt.PathWithin(templatesDir, p) {
				kept = append(kept, doc)
				continue
			}
			wsFactsDocs = append(wsFactsDocs, doc)
			continue
		}
		kept = append(kept, doc)
	}
	if len(wsFactsDocs) > 0 {
		kept = append(kept, wsFactsDocs...)
	}
	var paths map[string]map[string]bool
	var resolveLocalFile func(context.Context, string, string, string, string) (string, bool)
	if isDef {
		if len(catalog.Input.Config.Repositories) > 0 {
			resolveLocalFile = func(rctx context.Context, repoURL, targetRevision, sourcePath, relPath string) (string, bool) {
				proof.diskLocal = true
				return catalog.ResolveLocalFile(rctx, repoURL, targetRevision, sourcePath, relPath)
			}
		}
	} else {
		if len(summary.Repositories) > 0 && len(catalog.Input.Config.Repositories) > 0 {
			proof.diskLocal = true
		}
		paths, err = catalog.LocalPaths(ctx, summary.Repositories)
	}
	complete = complete && err == nil && !checked.Incomplete
	proof.complete, result.queryProof, result.inputs = complete, proof, []workspace.Input{catalog.Input}
	result.scopes = []scopeResult{{
		checked:   map[source.URI]analysis.Result{snapshot.URI(): checked},
		root:      selected.root,
		scope:     selected.target.Scope,
		files:     files,
		documents: kept,
		options: analysis.DomainOptions{
			Context:               ctx,
			Complete:              complete,
			LocalPaths:            paths,
			ResolveLocalFile:      resolveLocalFile,
			ControlPlaneNamespace: catalog.Input.Config.ControlPlaneNamespace,
			ReferencePolicy:       catalog.Input.Config.ReferencePolicy,
		},
	}}
	return result
}

func (s *workspaceIndex) proofValid(proof *readProof) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	root := s.roots[proof.root]
	if root == nil || root.catalog != proof.catalog || s.configEvents[proof.root] != root.configEvent || s.reconcileEvents[proof.root] != root.reconcileEvent || proof.reconcileEvent != root.reconcileEvent || (proof.complete && !s.scopeComplete(root, proof.scopeName)) || (proof.allProjects && root.projectGeneration[proof.scopeName] != proof.projectGeneration) {
		return false
	}
	if proof.allScope {
		_, st := s.facts.Definitions(proof.scope, "")
		if st.Generation != proof.scopeGeneration || !s.scopeComplete(root, proof.scopeName) {
			return false
		}
	}
	for uri, hash := range proof.hashes {
		f := s.files[uri]
		if f == nil || f.hash != hash || f.err != nil || f.invalidated {
			return false
		}
	}
	for key, cands := range proof.candidates {
		cur, _ := s.facts.Definitions(proof.scope, key)
		if !reflect.DeepEqual(cur, cands) {
			return false
		}
	}
	for key, uses := range proof.uses {
		cur, _ := s.facts.References(proof.scope, key)
		if !reflect.DeepEqual(cur, uses) {
			return false
		}
	}
	return true
}

func symbolCmp(a, b workspaceSymbol) int {
	return cmp.Or(cmp.Compare(a.Location.URI, b.Location.URI), cmp.Compare(a.Location.Range.Start.Line, b.Location.Range.Start.Line), cmp.Compare(a.Location.Range.Start.Character, b.Location.Range.Start.Character), cmp.Compare(a.Name, b.Name), cmp.Compare(a.ContainerName, b.ContainerName))
}

func (h symbolHeap) Len() int           { return len(h) }
func (h symbolHeap) Less(i, j int) bool { return symbolCmp(h[j].symbol, h[i].symbol) < 0 }
func (h symbolHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *symbolHeap) Push(v any)        { *h = append(*h, v.(symbolEntry)) }
func (h *symbolHeap) Pop() any          { old := *h; v := old[len(old)-1]; *h = old[:len(old)-1]; return v }

func (s *workspaceIndex) queryReadLock(ctx context.Context) error {
	if err := ctx.Err(); err != nil || s.mu.TryRLock() {
		return err
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			if err := ctx.Err(); err != nil || s.mu.TryRLock() {
				return err
			}
		}
	}
}

func (s *workspaceIndex) collectSymbols(ctx context.Context, rootPath, scope, query string, collected *symbolCollection) error {
	const limit = 20000
	for _, prefix := range []index.Key{"resource:", analysis.ProjectKey("", "")} {
		remaining := workspaceSymbolWork - collected.work
		if remaining <= 0 {
			return index.ErrQueryBudget
		}
		matches, err := s.facts.SymbolsWithPrefixContext(ctx, indexScope(rootPath, scope), prefix, query, limit, remaining)
		collected.work += matches.Work
		if err != nil {
			return err
		}
		collected.complete = collected.complete && !matches.Truncated
		const chunkSize = 16
		var chunkFiles [chunkSize]*indexedFile
		for start := 0; start < len(matches.Items); start += chunkSize {
			if err := ctx.Err(); err != nil {
				return err
			}
			end := min(start+chunkSize, len(matches.Items))
			if err := s.withQueryRLock(ctx, func() error {
				for j := start; j < end; j++ {
					chunkFiles[j-start] = s.files[matches.Items[j].URI]
				}
				return nil
			}); err != nil {
				return err
			}
			for j := start; j < end; j++ {
				match := matches.Items[j]
				file := chunkFiles[j-start]
				ordinal, ok := strings.CutPrefix(string(match.Symbol.ID), "document:")
				ordinal, _, _ = strings.Cut(ordinal, ":")
				n, convErr := strconv.Atoi(ordinal)
				if !fileOK(file) || file.root != rootPath || file.target.Scope != scope || file.revision != match.Revision || !ok || convErr != nil || n < 0 || n >= len(file.summary.Documents) {
					collected.complete = false
					continue
				}
				doc := file.summary.Documents[n]
				sym, ok := analysis.DocumentSymbol(doc, string(doc.Snapshot.URI()))
				if !ok || sym.Name != match.Symbol.Name {
					collected.complete = false
					continue
				}
				entry := symbolEntry{
					symbol:   workspaceSymbol{sym.Name, sym.Kind, analysis.Location{URI: string(doc.Snapshot.URI()), Range: sym.SelectionRange}, doc.Kind},
					uri:      match.URI,
					revision: match.Revision,
				}
				if len(collected.retained) < limit {
					heap.Push(&collected.retained, entry)
				} else {
					collected.complete = false
					if symbolCmp(entry.symbol, collected.retained[0].symbol) < 0 {
						collected.retained[0] = entry
						heap.Fix(&collected.retained, 0)
					}
				}
			}
		}
	}
	return nil
}

func (s *workspaceIndex) workspaceSymbols(ctx context.Context, query string) ([]workspaceSymbol, *symbolReadProof, bool, error) {
	proof := &symbolReadProof{
		catalogs:        map[string]*workspace.Catalog{},
		events:          map[string]uint64{},
		reconcileEvents: map[string]uint64{},
		files:           map[source.URI]source.Revision{},
	}
	collected := symbolCollection{complete: true}
	var roots []string
	if err := s.withQueryRLock(ctx, func() error {
		roots = s.rootOrder
		return nil
	}); err != nil {
		return nil, nil, false, err
	}
	for _, rootPath := range roots {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		var catalog *workspace.Catalog
		if err := s.withQueryRLock(ctx, func() error {
			root := s.roots[rootPath]
			if root != nil && root.catalog != nil && root.err == nil {
				catalog = root.catalog
				proof.catalogs[rootPath] = root.catalog
				proof.events[rootPath] = root.configEvent
				proof.reconcileEvents[rootPath] = root.reconcileEvent
			}
			return nil
		}); err != nil {
			return nil, nil, false, err
		}
		if catalog == nil {
			collected.complete = false
			continue
		}
		for _, target := range catalog.Input.Targets {
			if err := s.withQueryRLock(ctx, func() error {
				cur := s.roots[rootPath]
				collected.complete = collected.complete && cur != nil && cur.catalog == catalog && s.scopeComplete(cur, target.Scope)
				return nil
			}); err != nil {
				return nil, nil, false, err
			}
			if err := s.collectSymbols(ctx, rootPath, target.Scope, query, &collected); err != nil {
				return nil, nil, false, err
			}
		}
	}
	result := make([]workspaceSymbol, len(collected.retained))
	for i, entry := range collected.retained {
		if rev, exists := proof.files[entry.uri]; exists && rev != entry.revision {
			return nil, nil, false, index.ErrQueryChanged
		}
		proof.files[entry.uri] = entry.revision
		result[i] = entry.symbol
	}
	slices.SortFunc(result, symbolCmp)
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	return result, proof, collected.complete, nil
}

func (s *workspaceIndex) symbolsValid(proof *symbolReadProof) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for path, catalog := range proof.catalogs {
		root := s.roots[path]
		if root == nil || root.catalog != catalog || s.configEvents[path] != proof.events[path] || s.reconcileEvents[path] != root.reconcileEvent || proof.reconcileEvents[path] != root.reconcileEvent {
			return false
		}
	}
	for uri, rev := range proof.files {
		f := s.files[uri]
		if !fileOK(f) || f.revision != rev {
			return false
		}
	}
	return true
}
