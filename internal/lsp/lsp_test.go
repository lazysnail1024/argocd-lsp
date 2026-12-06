package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
)

const (
	testCfg         = "schemaVersion: 1\ntargetVersion: \"3.0.0\"\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
	testProjectYAML = "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata: {name: team, namespace: argocd}\nspec: {sourceRepos: ['*'], destinations: [{server: '*', namespace: '*'}]}\n"
	testAppYAML     = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: app}\nspec:\n  project: team\n  source: {repoURL: https://example.org/repo}\n  destination: {server: https://cluster, namespace: default}\n"
)

func reqT(t *testing.T, ok bool, f string, a ...any) {
	t.Helper()
	wt.DoIf(!ok, func() { t.Fatalf(f, a...) })
}
func setupRoot(t *testing.T, files map[string]string) (string, *workspaceIndex, context.Context) {
	t.Helper()
	root, state := wt.Must(filepath.EvalSymlinks(t.TempDir())), newWorkspaceIndex()
	t.Cleanup(state.close)
	writeTestFiles(t, root, files)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return root, state, ctx
}
func writeTestFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		reqT(t, os.WriteFile(filepath.Join(root, name), []byte(text), 0600) == nil, "write %s", name)
	}
}
func finishIndexBufs(t *testing.T, ctx context.Context, state *workspaceIndex, root string, buffers map[string]buffer, events workspaceEvents) (latest completed, reads, parses int) {
	t.Helper()
	for {
		latest = state.advance(ctx, 1, []string{root}, buffers, "", events)
		events, reads, parses = workspaceEvents{}, reads+latest.stats.DiskReads, parses+latest.stats.ParsedFiles
		reqT(t, ctx.Err() == nil && len(latest.failures) == 0, "index failed: %v %v", ctx.Err(), latest.failures)
		if !latest.more {
			reqT(t, latest.stats.Complete, "incomplete final state: %+v", latest.stats)
			return
		}
	}
}
func TestIncrementalFactsOwnershipAndReuse(t *testing.T) {
	root, state, ctx := setupRoot(t, map[string]string{".argocd-ls.yaml": testCfg, "project.yaml": testProjectYAML, "app.yaml": testAppYAML})
	finishIndexBufs(t, ctx, state, root, nil, workspaceEvents{})
	projectURI, appURI := canonURI(filepath.Join(root, "project.yaml")), canonURI(filepath.Join(root, "app.yaml"))
	scope, key := indexScope(root, "root"), analysis.ProjectKey("argocd", "team")
	before, _ := state.facts.Definitions(scope, key)
	reqT(t, len(before) == 1, "initial project definitions: %+v", before)
	wt.Each([]source.URI{projectURI, appURI}, func(uri source.URI) {
		reqT(t, reflect.DeepEqual(state.files[uri].summary.Facts, index.Facts{}), "private summary retained facts for %s", uri)
	})
	state.withdraw(string(projectURI))
	_, reads, parses := finishIndexBufs(t, ctx, state, root, nil, workspaceEvents{files: map[string]bool{string(projectURI): true}})
	after, _ := state.facts.Definitions(scope, key)
	reqT(t, reads == 1 && parses == 0 && len(after) == 1 && after[0].Revision > before[0].Revision && after[0].Symbol == before[0].Symbol, "unchanged file did not reuse fresh facts")
	writeTestFiles(t, root, map[string]string{"project.yaml": strings.Replace(testProjectYAML, "name: team", "name: gone", 1)})
	state.withdraw(string(projectURI))
	_, reads, parses = finishIndexBufs(t, ctx, state, root, nil, workspaceEvents{files: map[string]bool{string(projectURI): true}})
	unresolved := slices.ContainsFunc(state.files[appURI].diagnostics, func(d analysis.Diagnostic) bool { return d.Code == "CD_PROJECT_UNRESOLVED" })
	uses, _ := state.facts.References(scope, key)
	reqT(t, reads == 1 && parses == 1 && unresolved && len(uses) == 1 && uses[0].URI == appURI, "committed dependency lost")
}
func TestWatchCreationBetweenEnumerationAndSweep(t *testing.T) {
	const tmpl = "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata: {name: %s, namespace: argocd}\nspec: {}\n"
	root, state, ctx := setupRoot(t, map[string]string{".argocd-ls.yaml": testCfg, "removed.yaml": fmt.Sprintf(tmpl, "removed")})
	removed, created := filepath.Join(root, "removed.yaml"), filepath.Join(root, "created.yaml")
	finishIndexBufs(t, ctx, state, root, nil, workspaceEvents{})
	reqT(t, os.Remove(removed) == nil, "remove failed")
	indexed := state.roots[root]
	state.startScan(indexed)
	batch := wt.Must(indexed.scanner.Next(ctx, indexScanWork))
	reqT(t, batch.Done && batch.Complete, "fixture discovery failed: %+v", batch)
	wt.Each(batch.Files, func(p string) { state.enqueue(canonURI(p), true, shared.Background) })
	writeTestFiles(t, root, map[string]string{"created.yaml": fmt.Sprintf(tmpl, "created")})
	state.withdraw(workspace.FileURI(created))
	finishIndexBufs(t, ctx, state, root, nil, workspaceEvents{})
	scope := indexScope(root, "root")
	old, _ := state.facts.Definitions(scope, analysis.ProjectKey("argocd", "removed"))
	fresh, _ := state.facts.Definitions(scope, analysis.ProjectKey("argocd", "created"))
	reqT(t, len(old) == 0 && len(fresh) == 1 && state.files[canonURI(removed)] == nil && state.files[canonURI(created)] != nil, "discovery mismatch")
}
func TestConfigPinWaitsForRootReady(t *testing.T) {
	for _, spelling := range []string{"canonical", "localhost"} {
		t.Run(spelling, func(t *testing.T) {
			files := map[string]string{".argocd-ls.yaml": testCfg, "app.yaml": testAppYAML, "project.yaml": testProjectYAML}
			for i := range 64 {
				name := fmt.Sprintf("other-%02d", i)
				files[name+".yaml"] = strings.Replace(testProjectYAML, "name: team", "name: "+name, 1)
			}
			root, state, ctx := setupRoot(t, files)
			cfgURI, appURI := workspace.FileURI(filepath.Join(root, ".argocd-ls.yaml")), workspace.FileURI(filepath.Join(root, "app.yaml"))
			wt.Set(&cfgURI, spelling == "localhost", strings.Replace(cfgURI, "file://", "file://localhost", 1))
			opened, buffers := strings.Replace(testCfg, "3.0.0", "3.5.6", 1)+"scopes:\n  - name: dev\n    include: [\"**\"]\n", map[string]buffer{}
			for uri, text := range map[string]string{cfgURI: opened, appURI: testAppYAML} {
				snap := wt.Must(state.documents.Open(source.URI(uri), text))
				buffers[uri] = buffer{uri: uri, snapshot: snap, version: 1, revision: snap.Revision()}
			}
			params, _ := json.Marshal(M{"textDocument": M{"uri": cfgURI}, "range": analysis.Range{Start: analysis.Position{Line: 5, Character: 4}, End: analysis.Position{Line: 5, Character: 13}}})
			req := message{Method: "textDocument/codeAction", Params: params}
			pins := func(latest completed) []any {
				in := state.query(ctx, req, latest, completed{}, buffers, []string{root}, "", 1)
				ans, code, why, handled := pinRequest(ctx, req, in, buffers, 1, true, []string{root}, "")
				acts, ok := ans.([]any)
				reqT(t, code == 0 && handled && ok, "pin query failed: %d %s %t", code, why, handled)
				return acts
			}
			var latest completed
			promoted, early := false, false
			for {
				latest = state.advance(ctx, 1, []string{root}, buffers, "", workspaceEvents{})
				reqT(t, ctx.Err() == nil && len(latest.failures) == 0, "index failed: %v %v", ctx.Err(), latest.failures)
				if !promoted {
					state.mu.Lock()
					if idx := state.roots[root]; idx != nil && idx.discovered && idx.readPending == 0 {
						ok := idx.scanComplete && !idx.finalDomain && idx.pending > indexBatchFiles && state.queue.Waiting(source.URI(appURI))
						wt.DoIf(ok, func() { state.enqueue(source.URI(appURI), false, shared.Current); promoted = true })
						state.mu.Unlock()
						reqT(t, ok, "fixture did not queue multiple final-domain batches")
					} else {
						state.mu.Unlock()
					}
				}
				wt.Each(latest.publications, func(pub publication) {
					wt.DoIf(!early && pub.uri == appURI && pub.phase == "workspace" && latest.more, func() { early = true; reqT(t, len(pins(latest)) == 0, "pin offered before root Ready") })
				})
				if !latest.more {
					break
				}
			}
			reqT(t, promoted && early && latest.stats.Complete, "fixture did not cover publication before Ready")
			acts := pins(latest)
			reqT(t, len(acts) == 1, "complete root must offer pin: %#v", acts)
			d := acts[0].(codeActionItem).Data
			reqT(t, d != nil && d.URI == cfgURI && d.Target == "3.5.6" && d.NewText == "    targetVersion: \"3.5.6\"\n", "pin mismatch: %+v", d)
		})
	}
}
func TestDocumentLaneFileBudgetAndReuse(t *testing.T) {
	const cfg = "schemaVersion: 1\ntargetVersion: '3.5.6'\nreferencePolicy: open\n"
	root, state, _ := setupRoot(t, map[string]string{".argocd-ls.yaml": cfg})
	var fixtures struct{ Cases []struct{ ID, Text string } }
	reqT(t, json.Unmarshal(wt.Must(os.ReadFile(filepath.Join("..", "..", "tests", "alias-projection-cases.json"))), &fixtures) == nil, "unmarshal")
	large := fixtures.Cases[slices.IndexFunc(fixtures.Cases, func(f struct{ ID, Text string }) bool { return f.ID == "expanded-boundary--1" })].Text
	reqT(t, large != "", "missing 99,999-node fixture")
	buffers := map[string]buffer{}
	put := func(name, text string, ver int) string {
		uri := workspace.FileURI(filepath.Join(root, name))
		snap := wt.Must(source.New(source.URI(uri), source.Revision(ver), text))
		buffers[uri] = buffer{uri: uri, version: ver, revision: snap.Revision(), snapshot: snap}
		return uri
	}
	a, b := put("a.yaml", large, 1), put("b.yaml", large, 1)
	check := func(res completed, budgetURI string) {
		t.Helper()
		reqT(t, res.err == nil && len(res.failures) == 0, "document pass failed: %v %v", res.err, res.failures)
		graphs, checked, budgets := map[source.URI]bool{}, 0, 0
		for _, sc := range res.scopes {
			checked += len(sc.checked)
			wt.Each(sc.documents, func(d analysis.Document) { graphs[d.Snapshot.URI()] = true })
			for _, ch := range sc.checked {
				wt.Each(ch.Documents, func(d analysis.Document) { graphs[d.Snapshot.URI()] = true })
			}
		}
		for _, p := range res.publications {
			wt.Each(p.diagnostics, func(d analysis.Diagnostic) {
				wt.DoIf(d.Code == "INPUT_BUDGET_EXCEEDED", func() { budgets++; reqT(t, p.uri == budgetURI, "unrelated budget diagnosis: %s", p.uri) })
			})
		}
		reqT(t, len(graphs) == 1 && checked == 1 && budgets == wt.Pick(budgetURI == "", 0, 1), "graphs=%d checked=%d budgets=%d", len(graphs), checked, budgets)
	}
	ctx := context.Background()
	first := analyzeDocuments(ctx, 1, []string{root}, buffers, "", completed{}, "")
	check(first, "")
	reqT(t, first.stats.ParsedFiles == 2, "initial parsed %d", first.stats.ParsedFiles)
	params, _ := json.Marshal(M{"textDocument": M{"uri": b}})
	query := state.query(ctx, message{Method: "textDocument/hover", Params: params}, completed{}, first, buffers, []string{root}, "", 2)
	check(query, "")
	reqT(t, query.stats.ParsedFiles == 1 && len(query.scopes) == 1 && len(query.scopes[0].documents) == 1 && query.scopes[0].documents[0].Snapshot.URI() == source.URI(b), "selected fallback mismatch")
	put("a.yaml", large+"# changed\n", 2)
	next := analyzeDocuments(ctx, 3, []string{root}, buffers, "", first, "")
	check(next, "")
	reqT(t, next.stats.ParsedFiles == 1, "editing A parsed %d files", next.stats.ParsedFiles)
	unchanged := analyzeDocuments(ctx, 4, []string{root}, buffers, "", next, "")
	check(unchanged, "")
	reqT(t, unchanged.stats.ParsedFiles == 0, "unchanged parsed %d files", unchanged.stats.ParsedFiles)
	put("a.yaml", large+"---\n"+large, 3)
	refused := analyzeDocuments(ctx, 5, []string{root}, buffers, "", unchanged, "")
	check(refused, a)
	text := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: unknown}\nspec:\n  project: team\n  source: {repoURL: https://example.org/repo}\n  destination: {server: here}\n"
	for i := range 300 {
		text += fmt.Sprintf("  unknown%d: value\n", i)
	}
	put("a.yaml", text, 4)
	limited := analyzeDocuments(ctx, 6, []string{root}, buffers, "", refused, "")
	check(limited, "")
	reqT(t, len(limited.scopes[0].checked[source.URI(a)].Diagnostics) > 256, "full edit check truncated")
	for _, p := range limited.publications {
		reqT(t, len(p.diagnostics) <= 256, "unbounded publication: %d", len(p.diagnostics))
		wt.Each(p.diagnostics, func(d analysis.Diagnostic) { reqT(t, len(d.Message) <= 4099, "unbounded message: %d", len(d.Message)) })
	}
	put(".argocd-ls.yaml", strings.Replace(cfg, "3.5.6", "3.0.0", 1), 1)
	configured := state.query(ctx, message{Method: "textDocument/hover", Params: params}, completed{}, limited, buffers, []string{root}, "", 7)
	check(configured, "")
	reqT(t, configured.scopes[0].documents[0].Target == "3.0.0", "selected fallback ignored config")
	padding := "#" + strings.Repeat("x", 1<<20-1)
	for i := range 128 {
		put(fmt.Sprintf("padding-%d.yaml", i), padding, 1)
	}
	over := state.query(ctx, message{Method: "textDocument/hover", Params: params}, completed{}, configured, buffers, []string{root}, "", 8)
	f, ok := over.err.(*workspace.Error)
	reqT(t, ok && f.Code == "INPUT_BUDGET_EXCEEDED" && over.stats.ParsedFiles == 0, "selected fallback bypassed admission")
}
func symbolIndexFixture(t *testing.T, count int) *workspaceIndex {
	t.Helper()
	state, root := newWorkspaceIndex(), t.TempDir()
	t.Cleanup(state.close)
	state.rootOrder = []string{root}
	state.roots[root] = &indexedRoot{catalog: &workspace.Catalog{Input: workspace.Input{Root: root, Targets: []workspace.Target{{Scope: "root"}}}}, discovered: true, scanComplete: true}
	path := filepath.Join(root, "symbols.yaml")
	uri, facts := canonURI(path), index.Facts{}
	for n := range count {
		facts.Symbols = append(facts.Symbols, index.Symbol{ID: index.SymbolID(fmt.Sprint(n)), Key: "resource:fixture", Name: fmt.Sprintf("item-%06d", n), Span: source.Span{Start: n, End: n + 1}, Selection: source.Span{Start: n, End: n + 1}})
	}
	wt.Must(state.facts.Commit(wt.Must(state.facts.Begin(uri, indexScope(root, "root"), 1)), facts))
	state.files[uri] = &indexedFile{uri: uri, path: path, spelling: string(uri), root: root, target: workspace.Target{Scope: "root"}, revision: 1}
	return state
}
func TestWorkspaceSymbolNoMatchWork(t *testing.T) {
	const count = 4096
	state, col := symbolIndexFixture(t, count), symbolCollection{complete: true}
	err := state.collectSymbols(context.Background(), state.rootOrder[0], "root", "never-matches", &col)
	reqT(t, err == nil && len(col.retained) == 0 && col.complete && col.work == 2*(count+1), "zero-match query failed: %d %t %d %v", len(col.retained), col.complete, col.work, err)
}

type hookContext struct {
	context.Context
	at, calls       int
	signal, release chan struct{}
	once            sync.Once
}

func (c *hookContext) Err() error {
	c.calls++
	wt.DoIf(c.at == 0 || c.calls == c.at, func() { c.once.Do(func() { close(c.signal) }); wt.DoIf(c.at != 0, func() { <-c.release }) })
	return c.Context.Err()
}
func waitSig(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal(msg)
	}
}
func waitErr(t *testing.T, ch <-chan error, timeoutMsg string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal(timeoutMsg)
		return nil
	}
}
func TestWorkspaceSymbolCheckpointsReleaseOwner(t *testing.T) {
	state := symbolIndexFixture(t, 4096)
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, done := &hookContext{Context: base, at: 8, signal: make(chan struct{}), release: make(chan struct{})}, make(chan error, 1)
	var rel sync.Once
	defer rel.Do(func() { close(ctx.release) })
	go func() {
		items, proof, complete, err := state.workspaceSymbols(ctx, "never-matches")
		done <- wt.Pick(len(items) != 0 || proof != nil || complete, fmt.Errorf("exposed partial results: %d %v %t", len(items), proof, complete), err)
	}()
	waitSig(t, ctx.signal, "query did not reach checkpoint")
	accepted := make(chan struct{})
	go func() { state.mu.Lock(); state.mu.Unlock(); close(accepted) }()
	waitSig(t, accepted, "symbol traversal held owner lock")
	cancel()
	rel.Do(func() { close(ctx.release) })
	err := waitErr(t, done, "cancelled symbol query did not terminate")
	reqT(t, errors.Is(err, context.Canceled), "cancelled query: %v", err)
}
func TestWorkspaceSymbolOwnerWaitCancels(t *testing.T) {
	state := symbolIndexFixture(t, 1)
	state.mu.Lock()
	defer state.mu.Unlock()
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, done := &hookContext{Context: base, signal: make(chan struct{})}, make(chan error, 1)
	go func() { _, _, _, err := state.workspaceSymbols(ctx, "never-matches"); done <- err }()
	waitSig(t, ctx.signal, "did not check context before lock")
	cancel()
	err := waitErr(t, done, "waited for owner lock despite cancellation")
	reqT(t, errors.Is(err, context.Canceled), "owner lock wait ignored cancellation: %v", err)
}
func TestProjectRenameProofRejectsNewMembersAndRootRecreation(t *testing.T) {
	files := map[string]string{".argocd-ls.yaml": testCfg, "app.yaml": testAppYAML, "project.yaml": testProjectYAML}
	root, state, ctx := setupRoot(t, files)
	buffers, roots := map[string]buffer{}, []string{root}
	wt.Each([]string{"app.yaml", "project.yaml"}, func(name string) {
		uri := workspace.FileURI(filepath.Join(root, name))
		snap := wt.Must(state.documents.Open(source.URI(uri), files[name]))
		buffers[uri] = buffer{snapshot: snap, version: 1, revision: snap.Revision()}
	})
	latest, _, _ := finishIndexBufs(t, ctx, state, root, buffers, workspaceEvents{})
	params, _ := json.Marshal(M{"textDocument": M{"uri": workspace.FileURI(filepath.Join(root, "app.yaml"))}, "position": M{"line": 4, "character": 12}, "newName": "renamed"})
	req := message{Method: "textDocument/rename", Params: params}
	acquire := func() *readProof {
		t.Helper()
		in := state.query(ctx, req, latest, completed{}, buffers, roots, "", 1)
		ans, code, why, local := state.renameRequest(ctx, req, &in, buffers, true)
		reqT(t, code == 0 && !local && ans != nil, "rename failed: %d %s", code, why)
		proof := newReadProof(req, in, buffers, roots, "", nil)
		reqT(t, proof != nil && proof.allScope && proof.valid(buffers, roots, "", nil), "invalid complete-scope proof")
		return proof
	}
	proof := acquire()
	writeTestFiles(t, root, map[string]string{"created.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: ordinary}\n"})
	state.withdraw(workspace.FileURI(filepath.Join(root, "created.yaml")))
	reqT(t, !proof.valid(buffers, roots, "", nil), "new member must invalidate proof")
	latest, _, _ = finishIndexBufs(t, ctx, state, root, buffers, workspaceEvents{})
	reqT(t, !proof.valid(buffers, roots, "", nil), "new member commit must not revive proof")
	proof = acquire()
	state.invalidateRoot(filepath.Join(root, "unrelated"))
	reqT(t, proof.valid(buffers, roots, "", nil), "unrelated root invalidated scope")
	state.invalidateRoot(root)
	reqT(t, !proof.valid(buffers, roots, "", nil), "root recreation must revoke proof")
	latest, _, _ = finishIndexBufs(t, ctx, state, root, buffers, workspaceEvents{reset: map[string]bool{root: true}})
	reqT(t, !proof.valid(buffers, roots, "", nil), "rebuilt root must not revive old proof")
	acquire()
}
