package bench_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	"github.com/lazysnail1024/argocd-lsp/internal/cli"
	"github.com/lazysnail1024/argocd-lsp/internal/lsp"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

const (
	benchCfgAuto = "schemaVersion: 1\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
	benchCfg356  = "schemaVersion: 1\ntargetVersion: \"3.5.6\"\ncontrolPlaneNamespace: argocd\nreferencePolicy: closed\n"
	benchProj    = "apiVersion: argoproj.io/v1alpha1\nkind: AppProject\nmetadata:\n  name: team\n  namespace: argocd\nspec:\n  sourceRepos: [\"*\"]\n  destinations: [{server: \"*\", namespace: \"*\"}]\n"
	benchApp     = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\n  namespace: argocd\nspec:\n  project: team\n  source:\n    repoURL: https://example.org/repo\n    targetRevision: main\n    path: deploy/prod\n  destination:\n    server: https://kubernetes.default.svc\n    namespace: default\n  syncPolicy:\n    automated:\n      prune: true\n      selfHeal: true\n"
	benchForeign = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ordinary\n  namespace: default\ndata:\n  key1: val1\n  key2: val2\n"
)

func largeAppYAML(items int) string {
	var b strings.Builder
	b.WriteString(benchApp)
	b.WriteString("  info:\n")
	for i := range items {
		fmt.Fprintf(&b, "    - name: item-%d\n      value: value-%d\n", i, i)
	}
	return b.String()
}

func multiDocYAML(docs int) string {
	parts := make([]string, docs)
	for i := range docs {
		parts[i] = strings.Replace(benchApp, "name: app", fmt.Sprintf("name: app-%d", i), 1)
	}
	return strings.Join(parts, "---\n")
}

func appSetYAML(generators, keys int) string {
	var b strings.Builder
	b.WriteString("apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata:\n  name: bounded\nspec:\n  generators:\n")
	for range generators {
		b.WriteString("    - list: {elements: []}\n")
	}
	b.WriteString("  template:\n    metadata:\n      name: example\n    spec:\n      project: team\n      destination:\n        server: https://kubernetes.default.svc\n        namespace: default\n      source:\n        repoURL: https://example.org/repo\n        path: .\n        helm:\n          valuesObject:\n")
	for i := range keys {
		fmt.Fprintf(&b, "            k%05d: value\n", i)
	}
	return b.String()
}

func BenchmarkSchemaLoadAndCompile(b *testing.B) {
	cases := []struct{ ver, kind string }{
		{"auto", "Application"},
		{"auto", "ApplicationSet"},
		{"auto", "AppProject"},
		{"3.5.6", "Application"},
		{"3.5.6", "ApplicationSet"},
		{"3.5.6", "AppProject"},
	}
	for _, tc := range cases {
		b.Run(tc.ver+"/"+tc.kind, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				data, err := assets.SchemaData(tc.ver, "argoproj.io/v1alpha1", tc.kind)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := assets.CompileSchema(data); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkSchemaDataOnly(b *testing.B) {
	for _, tc := range []struct{ ver, kind string }{{"auto", "Application"}, {"3.5.6", "Application"}} {
		b.Run(tc.ver+"/"+tc.kind, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if _, err := assets.SchemaData(tc.ver, "argoproj.io/v1alpha1", tc.kind); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkSchemaCompileOnly(b *testing.B) {
	cases := []struct{ ver, kind string }{
		{"auto", "Application"},
		{"auto", "ApplicationSet"},
		{"auto", "AppProject"},
		{"3.5.6", "Application"},
		{"3.5.6", "ApplicationSet"},
		{"3.5.6", "AppProject"},
	}
	for _, tc := range cases {
		data, err := assets.SchemaData(tc.ver, "argoproj.io/v1alpha1", tc.kind)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(tc.ver+"/"+tc.kind, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if _, err := assets.CompileSchema(data); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkStatelessSchemaQuery(b *testing.B) {
	ctx := context.Background()
	cache := analysis.NewSchemaCache(64)
	a := &analysis.Analyzer{}
	a.SetSchemaCache(cache)
	smallSnap, _ := source.New("file:///small.yaml", 1, benchApp)
	smallAuto, err := a.Analyze(ctx, smallSnap, "auto")
	if err != nil {
		b.Fatal(err)
	}
	doc := smallAuto.Documents[0]
	pathRepoURL := []string{"spec", "source", "repoURL"}
	pathSource := []string{"spec", "source"}
	b.Run("Lookup/auto", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			res, err := schemaquery.Lookup(ctx, doc.CompiledSchema, pathRepoURL, doc.Value, schemaquery.Limits{})
			if err != nil || len(res.Nodes) == 0 {
				b.Fatalf("Lookup failed: err=%v len=%d", err, len(res.Nodes))
			}
		}
	})
	b.Run("Type/auto", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			typ, err := schemaquery.Type(ctx, doc.CompiledSchema, pathRepoURL, doc.Value, schemaquery.Limits{})
			if err != nil || typ != "string" {
				b.Fatalf("Type failed: err=%v typ=%q", err, typ)
			}
		}
	})
	b.Run("AllowsKey/auto", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			ok, err := schemaquery.AllowsKey(ctx, doc.CompiledSchema, pathSource, doc.Value, schemaquery.Limits{})
			if err != nil || !ok {
				b.Fatalf("AllowsKey failed: err=%v ok=%v", err, ok)
			}
		}
	})
	// Stateless UnknownFields (Document without prepared meta cache).
	largeSnap, _ := source.New("file:///large.yaml", 1, largeAppYAML(500))
	a.BeginFile()
	largeAuto, err := a.Analyze(ctx, largeSnap, "auto")
	if err != nil {
		b.Fatal(err)
	}
	statelessDoc := analysis.Document{
		Snapshot:       largeAuto.Documents[0].Snapshot,
		Root:           largeAuto.Documents[0].Root,
		Value:          largeAuto.Documents[0].Value,
		Origin:         largeAuto.Documents[0].Origin,
		Kind:           largeAuto.Documents[0].Kind,
		Target:         largeAuto.Documents[0].Target,
		SchemaData:     largeAuto.Documents[0].SchemaData,
		CompiledSchema: largeAuto.Documents[0].CompiledSchema,
	}
	b.Run("UnknownFieldsStateless/LargeApp500/auto", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if _, err := analysis.UnknownFields(ctx, statelessDoc); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkAnalyzeWarm(b *testing.B) {
	ctx := context.Background()
	cache := analysis.NewSchemaCache(64)
	// Warm schemas.
	warmA := &analysis.Analyzer{}
	warmA.SetSchemaCache(cache)
	for _, ver := range []string{"auto", "3.5.6"} {
		for _, text := range []string{benchApp, benchProj, appSetYAML(1, 1)} {
			snap, _ := source.New("file:///warm.yaml", 1, text)
			if _, err := warmA.Analyze(ctx, snap, ver); err != nil {
				b.Fatal(err)
			}
		}
	}

	cases := []struct {
		name, ver, text string
	}{
		{"SmallApp/3.5.6", "3.5.6", benchApp},
		{"SmallApp/auto", "auto", benchApp},
		{"InvalidApp/auto", "auto", strings.Replace(benchApp, "project: team", "project: 42", 1)},
		{"LargeApp500/3.5.6", "3.5.6", largeAppYAML(500)},
		{"LargeApp500/auto", "auto", largeAppYAML(500)},
		{"MultiDoc100/3.5.6", "3.5.6", multiDocYAML(100)},
		{"MultiDoc100/auto", "auto", multiDocYAML(100)},
		{"AppSet16x500/3.5.6", "3.5.6", appSetYAML(16, 500)},
		{"Foreign/3.5.6", "3.5.6", benchForeign},
	}
	for _, tc := range cases {
		snap, err := source.New("file:///bench.yaml", 1, tc.text)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			a := &analysis.Analyzer{}
			a.SetSchemaCache(cache)
			for range b.N {
				a.BeginFile()
				if _, err := a.Analyze(ctx, snap, tc.ver); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkAnalyzeParsedBreakdown(b *testing.B) {
	ctx := context.Background()
	cache := analysis.NewSchemaCache(64)
	snap, _ := source.New("file:///large.yaml", 1, largeAppYAML(500))
	parsed, err := analysis.ParseFile(ctx, snap)
	if err != nil {
		b.Fatal(err)
	}
	a := &analysis.Analyzer{}
	a.SetSchemaCache(cache)
	resAuto, err := a.AnalyzeParsed(ctx, parsed, "auto")
	if err != nil {
		b.Fatal(err)
	}
	a.BeginFile()
	res356, err := a.AnalyzeParsed(ctx, parsed, "3.5.6")
	if err != nil {
		b.Fatal(err)
	}

	b.Run("ParseFile/LargeApp500", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if _, err := analysis.ParseFile(ctx, snap); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("AnalyzeParsed/LargeApp500/auto", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			a.BeginFile()
			if _, err := a.AnalyzeParsed(ctx, parsed, "auto"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("AnalyzeParsed/LargeApp500/3.5.6", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			a.BeginFile()
			if _, err := a.AnalyzeParsed(ctx, parsed, "3.5.6"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("UnknownFields/LargeApp500/auto", func(b *testing.B) {
		b.ReportAllocs()
		doc := resAuto.Documents[0]
		for range b.N {
			if _, err := analysis.UnknownFields(ctx, doc); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("UnknownFields/LargeApp500/3.5.6", func(b *testing.B) {
		b.ReportAllocs()
		doc := res356.Documents[0]
		for range b.N {
			if _, err := analysis.UnknownFields(ctx, doc); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkInteractiveQueries(b *testing.B) {
	ctx := context.Background()
	cache := analysis.NewSchemaCache(64)
	a := &analysis.Analyzer{}
	a.SetSchemaCache(cache)

	smallSnap, _ := source.New("file:///small.yaml", 1, benchApp)
	medText := largeAppYAML(100)
	medSnap, _ := source.New("file:///med.yaml", 1, medText)
	largeText := largeAppYAML(500)
	largeSnap, _ := source.New("file:///large.yaml", 1, largeText)

	smallAuto, _ := a.Analyze(ctx, smallSnap, "auto")
	a.BeginFile()
	small356, _ := a.Analyze(ctx, smallSnap, "3.5.6")
	a.BeginFile()
	medAuto, _ := a.Analyze(ctx, medSnap, "auto")
	a.BeginFile()
	large356, _ := a.Analyze(ctx, largeSnap, "3.5.6")

	hoverPos := analysis.Position{Line: 8, Character: 8} // repoURL
	medHoverPos := analysis.Position{Line: 180, Character: 10}
	deepHoverPos := analysis.Position{Line: 900, Character: 10}
	// Field completion inside spec.source
	compText := strings.Replace(benchApp, "    path: deploy/prod\n", "    path: deploy/prod\n    h\n", 1)
	compSnap, _ := source.New("file:///comp.yaml", 1, compText)
	compPos := analysis.Position{Line: 11, Character: 5}

	b.Run("Hover/Small/auto", func(b *testing.B) {
		b.ReportAllocs()
		doc := smallAuto.Documents[0]
		for range b.N {
			if analysis.SchemaHover(ctx, doc, hoverPos) == nil {
				b.Fatal("nil hover")
			}
		}
	})
	b.Run("Hover/Small/3.5.6", func(b *testing.B) {
		b.ReportAllocs()
		doc := small356.Documents[0]
		for range b.N {
			if analysis.SchemaHover(ctx, doc, hoverPos) == nil {
				b.Fatal("nil hover")
			}
		}
	})
	b.Run("Hover/Med100/auto", func(b *testing.B) {
		b.ReportAllocs()
		doc := medAuto.Documents[0]
		for range b.N {
			if analysis.SchemaHover(ctx, doc, medHoverPos) == nil {
				b.Fatal("nil hover")
			}
		}
	})
	b.Run("Hover/Large500/3.5.6", func(b *testing.B) {
		b.ReportAllocs()
		doc := large356.Documents[0]
		for range b.N {
			if analysis.SchemaHover(ctx, doc, deepHoverPos) == nil {
				b.Fatal("nil hover")
			}
		}
	})
	b.Run("FieldCompletions/auto", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if len(analysis.FieldCompletions(ctx, compSnap, "auto", nil, compPos, cache)) == 0 {
				b.Fatal("empty completions")
			}
		}
	})
	b.Run("FieldCompletions/3.5.6", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if len(analysis.FieldCompletions(ctx, compSnap, "3.5.6", nil, compPos, cache)) == 0 {
				b.Fatal("empty completions")
			}
		}
	})
}

func BenchmarkDomainAndSummarize(b *testing.B) {
	ctx := context.Background()
	cache := analysis.NewSchemaCache(64)
	a := &analysis.Analyzer{}
	a.SetSchemaCache(cache)

	var docs []analysis.Document
	for i := range 30 {
		snap, _ := source.New(source.URI(fmt.Sprintf("file:///proj-%d.yaml", i)), 1, strings.Replace(benchProj, "name: team", fmt.Sprintf("name: team-%d", i), 1))
		a.BeginFile()
		res, _ := a.Analyze(ctx, snap, "3.5.6")
		docs = append(docs, res.Documents...)
	}
	for i := range 100 {
		txt := strings.Replace(strings.Replace(benchApp, "name: app", fmt.Sprintf("name: app-%d", i), 1), "project: team", fmt.Sprintf("project: team-%d", i%30), 1)
		snap, _ := source.New(source.URI(fmt.Sprintf("file:///app-%d.yaml", i)), 1, txt)
		a.BeginFile()
		res, _ := a.Analyze(ctx, snap, "3.5.6")
		docs = append(docs, res.Documents...)
	}
	asSnap, _ := source.New("file:///appset.yaml", 1, appSetYAML(16, 500))
	a.BeginFile()
	asRes, _ := a.Analyze(ctx, asSnap, "3.5.6")
	asDoc := asRes.Documents[0]
	docsWithAppSet := append(append([]analysis.Document(nil), docs...), asDoc)

	opts := analysis.DomainOptions{Context: ctx, ControlPlaneNamespace: "argocd", ReferencePolicy: "closed", Complete: true}
	b.Run("Domain/100Apps30Projs1AppSet", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_ = analysis.Domain(docsWithAppSet, opts)
		}
	})
	b.Run("Summarize/AppSet16x500", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_ = analysis.Summarize([]analysis.Document{asDoc}, "argocd")
		}
	})
	b.Run("Summarize/100Apps", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_ = analysis.Summarize(docs, "argocd")
		}
	})
}

func BenchmarkCompatibilityExplain(b *testing.B) {
	ctx := context.Background()
	cache := analysis.NewSchemaCache(64)
	compat := &analysis.CompatibilityAnalyzer{}
	compat.SetSchemaCache(cache)

	snap, _ := source.New("file:///compat.yaml", 1, benchApp)
	res, err := compat.Analyze(ctx, snap)
	if err != nil {
		b.Fatal(err)
	}
	// Warm compat explain once.
	if _, _, _, err := compat.Explain(ctx, res, "auto", "/ws", "root", analysis.M{}, false, nil); err != nil {
		b.Fatal(err)
	}
	b.Run("Application/warm", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if _, _, _, err := compat.Explain(ctx, res, "auto", "/ws", "root", analysis.M{}, false, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkCLICheckWorkspace(b *testing.B) {
	ws := b.TempDir()
	ws, _ = filepath.EvalSymlinks(ws)
	if err := os.WriteFile(filepath.Join(ws, ".argocd-ls.yaml"), []byte(benchCfgAuto), 0o600); err != nil {
		b.Fatal(err)
	}
	for i := range 20 {
		p := filepath.Join(ws, fmt.Sprintf("projects/proj-%02d.yaml", i))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(strings.Replace(benchProj, "name: team", fmt.Sprintf("name: team-%d", i), 1)), 0o600)
	}
	for i := range 100 {
		p := filepath.Join(ws, fmt.Sprintf("apps/app-%03d.yaml", i))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		txt := strings.Replace(strings.Replace(benchApp, "name: app", fmt.Sprintf("name: app-%d", i), 1), "project: team", fmt.Sprintf("project: team-%d", i%20), 1)
		_ = os.WriteFile(p, []byte(txt), 0o600)
	}
	for i := range 80 {
		p := filepath.Join(ws, fmt.Sprintf("foreign/cm-%03d.yaml", i))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(benchForeign), 0o600)
	}

	b.Run("Cold200Files/auto", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			var out, errOut bytes.Buffer
			code := cli.RunWithOptions([]string{"check", "--root", ws, "--format", "json"}, &out, &errOut, cli.Options{})
			if code != 0 {
				b.Fatalf("code=%d err=%s out=%s", code, errOut.String(), out.String())
			}
		}
	})
	cache := analysis.NewSchemaCache(64)
	var warmOut, warmErr bytes.Buffer
	_ = cli.RunWithOptions([]string{"check", "--root", ws, "--format", "json"}, &warmOut, &warmErr, cli.Options{SchemaCache: cache})
	b.Run("Warm200Files/auto", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			var out, errOut bytes.Buffer
			code := cli.RunWithOptions([]string{"check", "--root", ws, "--format", "json"}, &out, &errOut, cli.Options{SchemaCache: cache})
			if code != 0 {
				b.Fatalf("code=%d err=%s", code, errOut.String())
			}
		}
	})
	b.Run("WorkspaceLoad200Files", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if _, err := workspace.Load(context.Background(), ws, "", "", ""); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func writeLSPMsg(w io.Writer, msg map[string]any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "Content-Length: %d\r\n\r\n%s", len(body), body)
	return err
}

func readLSPMsg(r *bufio.Reader) (map[string]any, error) {
	length := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return nil, err
			}
			length = n
		}
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	var m map[string]any
	return m, json.Unmarshal(body, &m)
}

func BenchmarkLSPQueries(b *testing.B) {
	ws := b.TempDir()
	ws, _ = filepath.EvalSymlinks(ws)
	_ = os.WriteFile(filepath.Join(ws, ".argocd-ls.yaml"), []byte(benchCfg356), 0o600)
	_ = os.WriteFile(filepath.Join(ws, "proj.yaml"), []byte(benchProj), 0o600)
	appPath := filepath.Join(ws, "app.yaml")
	_ = os.WriteFile(appPath, []byte(benchApp), 0o600)
	for i := range 50 {
		p := filepath.Join(ws, fmt.Sprintf("apps/app-%03d.yaml", i))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(strings.Replace(benchApp, "name: app", fmt.Sprintf("name: app-%d", i), 1)), 0o600)
	}

	srvIn, cliOut := io.Pipe()
	cliIn, srvOut := io.Pipe()
	var stderr bytes.Buffer
	cache := analysis.NewSchemaCache(64)
	done := make(chan int, 1)
	go func() {
		done <- lsp.RunWithOptions(srvIn, srvOut, &stderr, lsp.Options{SchemaCache: cache})
		_ = srvOut.Close()
	}()
	br := bufio.NewReader(cliIn)
	waitID := func(want int) map[string]any {
		for {
			m, err := readLSPMsg(br)
			if err != nil {
				b.Fatal(err)
			}
			if id, ok := m["id"].(float64); ok && int(id) == want {
				return m
			}
		}
	}
	_ = writeLSPMsg(cliOut, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"rootUri": workspace.FileURI(ws), "workspaceFolders": []any{map[string]any{"uri": workspace.FileURI(ws), "name": "ws"}}, "capabilities": map[string]any{}},
	})
	waitID(1)
	_ = writeLSPMsg(cliOut, map[string]any{"jsonrpc": "2.0", "method": "initialized", "params": map[string]any{}})
	appURI := workspace.FileURI(appPath)
	_ = writeLSPMsg(cliOut, map[string]any{
		"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{"textDocument": map[string]any{"uri": appURI, "languageId": "yaml", "version": 1, "text": benchApp}},
	})
	// Wait until workspace diagnostics arrive for app.yaml.
	for {
		m, err := readLSPMsg(br)
		if err != nil {
			b.Fatal(err)
		}
		if m["method"] == "textDocument/publishDiagnostics" {
			p, _ := m["params"].(map[string]any)
			if p["uri"] == appURI && p["x-argocd-analysis-scope"] == "workspace" {
				break
			}
		}
	}

	seq := 10
	b.Run("WarmHover", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			seq++
			_ = writeLSPMsg(cliOut, map[string]any{
				"jsonrpc": "2.0", "id": seq, "method": "textDocument/hover",
				"params": map[string]any{"textDocument": map[string]any{"uri": appURI}, "position": map[string]any{"line": 8, "character": 8}},
			})
			resp := waitID(seq)
			if resp["error"] != nil || resp["result"] == nil {
				b.Fatalf("hover failed: %v", resp)
			}
		}
	})
	b.Run("WorkspaceSymbol", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			seq++
			_ = writeLSPMsg(cliOut, map[string]any{
				"jsonrpc": "2.0", "id": seq, "method": "workspace/symbol",
				"params": map[string]any{"query": "app"},
			})
			resp := waitID(seq)
			if resp["error"] != nil {
				b.Fatalf("symbol failed: %v", resp)
			}
		}
	})
	b.Run("Definition", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			seq++
			_ = writeLSPMsg(cliOut, map[string]any{
				"jsonrpc": "2.0", "id": seq, "method": "textDocument/definition",
				"params": map[string]any{"textDocument": map[string]any{"uri": appURI}, "position": map[string]any{"line": 6, "character": 12}},
			})
			resp := waitID(seq)
			if resp["error"] != nil {
				b.Fatalf("def failed: %v", resp)
			}
		}
	})

	seq++
	_ = writeLSPMsg(cliOut, map[string]any{"jsonrpc": "2.0", "id": seq, "method": "shutdown", "params": map[string]any{}})
	waitID(seq)
	_ = writeLSPMsg(cliOut, map[string]any{"jsonrpc": "2.0", "method": "exit"})
	_ = cliOut.Close()
	<-done
}
