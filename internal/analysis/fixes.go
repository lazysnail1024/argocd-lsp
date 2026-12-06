package analysis

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

type fixTraceRecord struct {
	Scope               string `json:"scope"`
	SafePlans           int    `json:"safePlans"`
	DocumentAnalyses    int    `json:"documentAnalyses"`
	ScopeDomainAnalyses int    `json:"scopeDomainAnalyses"`
}

func FixCandidatesInRange(ctx context.Context, doc Document, scope []Document, options DomainOptions, span source.Span) []Fix {
	return fixesInRange(ctx, doc, scope, options, span, nil)
}

func ResolveFix(ctx context.Context, doc Document, scope []Document, options DomainOptions, span source.Span, code, text string) []Fix {
	return fixesInRange(ctx, doc, scope, options, span, &Fix{Code: code, Plan: edit.Plan{Replacements: []edit.Replacement{{NewText: text}}}})
}

func fixesInRange(ctx context.Context, doc Document, scope []Document, options DomainOptions, span source.Span, selected *Fix) []Fix {
	options.Context = ctx
	out := []Fix{}
	if ctx.Err() != nil || doc.Root.Span().Start > span.End || doc.Root.Span().End < span.Start {
		return out
	}
	var localScope []Document
	for _, c := range scope {
		if c.Snapshot.URI() == doc.Snapshot.URI() {
			localScope = append(localScope, c)
		}
	}
	localOpts := options
	localOpts.Complete = false
	add := func(code, title string, p []string, value any) {
		node := doc.location(p)
		b, err := json.Marshal(value)
		if !doc.exact(p) || ctx.Err() != nil || node.Span().Start > span.End || node.Span().End < span.Start || strings.ContainsAny(node.Raw(), "\r\n") || strings.Contains(node.Raw(), "{{") || err != nil || (selected != nil && (selected.Code != code || selected.Plan.Replacements[0].NewText != string(b))) {
			return
		}
		plan, isRef := edit.Plan{BaseRevision: doc.Snapshot.Revision(), Replacements: []edit.Replacement{{Span: node.Span(), ExpectedText: node.Raw(), NewText: string(b)}}}, code == "FIX_REFERENCE_CANDIDATE"
		if selected == nil && isRef {
			out = append(out, Fix{code, title, plan})
			return
		}
		verifyScope, verifyOpts, verifyCode := localScope, localOpts, "SCHEMA_CONSTRAINT"
		if isRef {
			verifyScope, verifyOpts, verifyCode = scope, options, "CD_PROJECT_UNRESOLVED"
		}
		if verifySafePlans(ctx, verifyScope, verifyOpts, []DocumentPlan{{doc, plan}}, verifyCode, false, true) == nil {
			out = append(out, Fix{code, title, plan})
		}
	}
	if fields, err := UnknownFields(ctx, doc); err == nil {
		for _, f := range fields {
			for _, c := range f.Candidates {
				plan := edit.Plan{BaseRevision: doc.Snapshot.Revision(), Replacements: []edit.Replacement{{Span: f.Key.Span(), ExpectedText: f.Key.Raw(), NewText: c}}}
				if ctx.Err() == nil && f.Key.Span().Start <= span.End && f.Key.Span().End >= span.Start && (selected == nil || (selected.Code == "FIX_FIELD_NAME" && selected.Plan.Replacements[0].NewText == c)) && verifySafePlans(ctx, localScope, localOpts, []DocumentPlan{{doc, plan}}, "SCHEMA_UNKNOWN_FIELD", false, true) == nil {
					out = append(out, Fix{"FIX_FIELD_NAME", "Rename field to " + c, plan})
				}
			}
		}
	}
	if options.Complete && doc.Kind == "Application" && options.ControlPlaneNamespace != "" {
		project, unresolved, names := literal(specObj(doc)["project"]), true, map[string]int{}
		for _, c := range scope {
			if c.Kind == "AppProject" && metaStr(c, "namespace") == options.ControlPlaneNamespace {
				n := metaStr(c, "name")
				names[n], unresolved = names[n]+1, unresolved && n != project
			}
		}
		if project != "" && unresolved {
			for _, n := range slices.Sorted(maps.Keys(names)) {
				if n != "" && names[n] == 1 {
					add("FIX_REFERENCE_CANDIDATE", "Use Project "+n, pathSpecProject, n)
				}
			}
		}
	}
	var walk func(any, []string) error
	walk = func(value any, p []string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if node := doc.location(p); node.Span().Start > span.End || node.Span().End < span.Start {
			return nil
		} else if doc.exact(p) && node.Kind() == yamlview.Scalar {
			selDoc, err := automaticQueryDocument(ctx, doc, p)
			if err != nil {
				return err
			}
			cands, err := sqValues(ctx, selDoc.CompiledSchema, p, doc.Value)
			if err != nil {
				return err
			}
			cur, _ := json.Marshal(value)
			alreadyValid := slices.ContainsFunc(cands, func(c any) bool {
				raw, _ := json.Marshal(c)
				return string(raw) == string(cur)
			})
			if !alreadyValid {
				for _, c := range cands {
					add("FIX_ENUM_VALUE", fmt.Sprintf("Use %v", c), p, c)
				}
			}
		}
		for k, x := range object(value) {
			if err := walk(x, appendPath(p, k)); err != nil {
				return err
			}
		}
		for i, x := range objectSlice(value) {
			if err := walk(x, appendPath(p, strconv.Itoa(i))); err != nil {
				return err
			}
		}
		return nil
	}
	if walk(doc.Value, nil) != nil {
		return nil
	}
	return out
}

func verifySafePlans(ctx context.Context, documents []Document, options DomainOptions, plans []DocumentPlan, targetCode string, requireBeforeComplete, traceFix bool) error {
	options.Context = wt.Carry(options.Context, ctx)
	docsStarted, domainsStarted := 0, 0
	defer func() {
		if traceFix && options.Trace != nil {
			b, _ := json.Marshal(fixTraceRecord{
				Scope:               "selected-fix-invocations",
				SafePlans:           1,
				DocumentAnalyses:    docsStarted,
				ScopeDomainAnalyses: domainsStarted,
			})
			fmt.Fprintln(options.Trace, "argocd-fix", string(b))
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	next := map[source.URI]source.Snapshot{}
	for _, p := range plans {
		snap, err := edit.Apply(p.Document.Snapshot, p.Document.Snapshot.Revision()+1, p.Plan)
		if err != nil {
			return err
		}
		next[snap.URI()] = snap
	}
	a1, a2 := new(Analyzer), new(Analyzer)
	a1.ReuseSchemas(documents)
	a2.ReuseSchemas(documents)
	beforeDiags, afterDiags, beforeDocs, afterDocs := []Diagnostic{}, []Diagnostic{}, []Document{}, []Document{}
	for _, doc := range documents {
		if _, changed := next[doc.Snapshot.URI()]; !changed {
			beforeDocs = append(beforeDocs, doc)
			afterDocs = append(afterDocs, doc)
		}
	}
	for _, p := range plans {
		docsStarted += 2
		before, err := a1.Analyze(ctx, p.Document.Snapshot, p.Document.Target)
		if err != nil {
			return err
		}
		if requireBeforeComplete && before.Incomplete {
			return Refuse("INDEX_INCOMPLETE", "Project rename input analysis is incomplete")
		}
		after, err := a2.Analyze(ctx, next[p.Document.Snapshot.URI()], p.Document.Target)
		if err != nil {
			return err
		}
		if after.Incomplete {
			return Refuse("INDEX_INCOMPLETE", "result analysis is incomplete")
		}
		beforeDiags = append(beforeDiags, before.Diagnostics...)
		afterDiags = append(afterDiags, after.Diagnostics...)
		beforeDocs = append(beforeDocs, before.Documents...)
		afterDocs = append(afterDocs, after.Documents...)
	}
	domainsStarted += 2
	domainBeforeDocs := beforeDocs
	if requireBeforeComplete {
		domainBeforeDocs = documents
	}
	beforeDiags = append(beforeDiags, Domain(domainBeforeDocs, options)...)
	afterDiags = append(afterDiags, Domain(afterDocs, options)...)
	targetURI, targetStart := "", (*Position)(nil)
	if len(plans) == 1 && targetCode != "" {
		pos, _ := plans[0].Document.Snapshot.Position(plans[0].Plan.Replacements[0].Span.Start)
		targetURI, targetStart = docURI(plans[0].Document), &Position{pos.Line, pos.UTF16Column}
	}
	counts := map[string]int{}
	for _, d := range beforeDiags {
		if d.Severity == 1 {
			counts[d.URI+"\n"+d.Code+"\n"+d.Message]++
		}
	}
	for _, d := range afterDiags {
		if targetStart != nil && d.URI == targetURI && d.Code == targetCode && d.Range.Start == *targetStart {
			return Refuse("SEMANTIC_CHANGE", "rename introduces a schema or scope error")
		}
		k := d.URI + "\n" + d.Code + "\n" + d.Message
		if d.Severity == 1 {
			counts[k]--
			if counts[k] < 0 {
				return Refuse("SEMANTIC_CHANGE", "rename introduces a schema or scope error")
			}
		}
	}
	return ctx.Err()
}
