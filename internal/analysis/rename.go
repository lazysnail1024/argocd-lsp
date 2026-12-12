package analysis

import (
	"cmp"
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

func SourceRefRenamePosition(doc Document, pos Position) bool {
	off, err := offsetOf(doc.Snapshot, pos)
	if doc.Kind != "Application" || err != nil {
		return false
	}
	hit := false
	eachSourceRef(doc, func(p []string, _ string, _ bool) {
		sp := doc.location(p).Span()
		if sp.End > sp.Start && inSpan(off, sp) {
			hit = true
		}
	})
	return hit
}

func sourceOccurrences(ctx context.Context, doc Document) ([]sourceOccurrence, error) {
	if doc.Kind != "Application" || !sourceRefsActive(doc.Target, len(objectSlice(specObj(doc)["sources"]))) {
		return nil, Refuse("NOT_RENAME_TARGET", "rename is available for Application source ref names")
	}
	out := []sourceOccurrence{}
	var occErr error
	eachSourceRef(doc, func(p []string, value string, def bool) {
		if occErr != nil {
			return
		}
		if err := ctx.Err(); err != nil {
			occErr = err
			return
		}
		name := value
		if !def {
			if !strings.HasPrefix(value, "$") {
				return
			}
			name, _, _ = strings.Cut(value[1:], "/")
		}
		if strings.ContainsAny(name, "${}") {
			occErr = Refuse("DYNAMIC_REFERENCE", "dynamic source names prevent a complete rename")
			return
		}
		if name != "" {
			node := doc.location(p)
			raw, sp, _ := unquoteSpan(node.Raw(), node.Span())
			sp.Start += wt.B2i(!def)
			sp.End = sp.Start + len(name)
			out = append(out, sourceOccurrence{p, value, name, def, doc.exact(p) && !node.Damaged() && raw == value && !strings.ContainsAny(raw, "\r\n\\"), sp})
		}
	})
	if occErr != nil {
		return nil, occErr
	}
	return out, nil
}

func sourceRenameSelection(ctx context.Context, doc Document, pos Position) (Range, string, []sourceOccurrence, error) {
	items, err := sourceOccurrences(ctx, doc)
	if err != nil {
		return Range{}, "", nil, err
	}
	off, err := offsetOf(doc.Snapshot, pos)
	if err != nil {
		return Range{}, "", nil, err
	}
	si := slices.IndexFunc(items, func(it sourceOccurrence) bool { return it.precise && inSpan(off, it.span) })
	if si < 0 {
		return Range{}, "", nil, Refuse("NOT_RENAME_TARGET", "position is not an independently editable source ref name")
	}
	sel, defs := &items[si], 0
	for _, it := range items {
		if it.name == sel.name {
			if !it.precise {
				return Range{}, "", nil, Refuse("SOURCE_NOT_EDITABLE", "a source reference has a shared or derived location")
			}
			if it.definition {
				defs++
			}
		}
	}
	if defs != 1 {
		return Range{}, "", nil, Refuse("AMBIGUOUS_BINDING", "source ref definition is missing or ambiguous")
	}
	r, ok := spanRange(doc.Snapshot, sel.span)
	if !ok {
		return Range{}, "", nil, fmt.Errorf("invalid rename span")
	}
	return r, sel.name, items, nil
}

func PrepareSourceRefRename(ctx context.Context, doc Document, pos Position) (*RenamePrepareResult, error) {
	r, name, _, err := sourceRenameSelection(ctx, doc, pos)
	if err != nil {
		return nil, err
	}
	return &RenamePrepareResult{Range: r, Placeholder: name}, nil
}

func RenameSourceRef(ctx context.Context, doc Document, pos Position, newName string) (edit.Plan, error) {
	_, placeholder, items, err := sourceRenameSelection(ctx, doc, pos)
	if err != nil {
		return edit.Plan{}, err
	}
	if !sourceRefName.MatchString(newName) {
		return edit.Plan{}, Refuse("INVALID_NAME", "source ref names contain only letters, digits, underscores and hyphens")
	}
	plan := edit.Plan{BaseRevision: doc.Snapshot.Revision()}
	if newName == placeholder {
		return plan, nil
	}
	for _, it := range items {
		if it.name == newName {
			return edit.Plan{}, Refuse("AMBIGUOUS_BINDING", "new source ref name is already declared or referenced")
		}
		if it.name == placeholder {
			node := doc.location(it.path)
			val := newName
			if !it.definition {
				val = "$" + newName + it.value[min(len(placeholder)+1, len(it.value)):]
			}
			encoded, err := json.Marshal(val)
			if err != nil {
				return edit.Plan{}, err
			}
			plan.Replacements = append(plan.Replacements, edit.Replacement{Span: node.Span(), ExpectedText: node.Raw(), NewText: string(encoded)})
		}
	}
	if err := verifySafePlans(ctx, []Document{doc}, DomainOptions{}, []DocumentPlan{{doc, plan}}, "", false, false); err != nil {
		return edit.Plan{}, Refuse("SEMANTIC_CHANGE", "rename introduces a schema or local semantic error")
	}
	return plan, nil
}

func projectSite(doc Document, p []string, name string, decl bool) projectRenameSite {
	site := projectRenameSite{document: doc, path: p, name: name, declaration: decl}
	if c, ok := doc.compactLocation(p); ok {
		site.span, site.exact = c.span, c.exactScalar
		return site
	}
	node := doc.location(p)
	decoded, ok := decodeKey(node.Raw())
	site.span, site.exact = node.Span(), doc.exact(p) && node.Kind() == yamlview.Scalar && !node.Damaged() && !strings.ContainsAny(node.Raw(), "\r\n") && ok && decoded == name && literal(valueAt(doc.Value, p)) == name
	return site
}

func unknownProjectPath(doc Document) bool {
	return doc.UnknownPaths[""] || doc.UnknownPaths["spec"] || doc.UnknownPaths["spec/project"]
}

func projectRenameSites(ctx context.Context, documents []Document, options DomainOptions) ([]projectRenameSite, error) {
	if !options.Complete {
		return nil, Refuse("INDEX_INCOMPLETE", "Project rename requires a completely analyzed scope")
	}
	if options.ControlPlaneNamespace == "" {
		return nil, Refuse("TARGET_UNKNOWN", "Project rename requires an explicit controlPlaneNamespace")
	}
	if options.ReferencePolicy != "closed" {
		return nil, Refuse("REFERENCE_SCOPE_OPEN", "Project rename requires an intentionally closed reference scope")
	}
	projName := func(v any) (string, error) {
		s, ok := v.(string)
		if !ok || s == "" || strings.ContainsAny(s, "${}") {
			return "", Refuse("DYNAMIC_REFERENCE", "an unknown or dynamic Project binding prevents a complete rename")
		}
		return s, nil
	}
	sites := []projectRenameSite{}
	for _, doc := range documents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if doc.Kind == "AppProject" {
			meta := object(doc.Value["metadata"])
			ns := literal(meta["namespace"])
			if strings.ContainsAny(ns, "${}") {
				return nil, Refuse("TARGET_UNKNOWN", "an unknown Project namespace prevents a complete rename")
			}
			if ns == options.ControlPlaneNamespace {
				name, err := projName(meta["name"])
				if err != nil {
					return nil, err
				}
				sites = append(sites, projectSite(doc, pathMetadataName, name, true))
			}
			continue
		}
		variants := []Document{doc}
		if doc.Kind == "ApplicationSet" {
			var ds []Diagnostic
			variants, ds = appSetVariants(doc)
			if slices.ContainsFunc(ds, func(d Diagnostic) bool { return d.Severity == 1 }) {
				return nil, Refuse("INPUT_UNAVAILABLE", "ApplicationSet projection errors prevent a complete Project rename")
			}
		}
		for _, v := range variants {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if v.Kind != "Application" {
				continue
			}
			spec, ok := v.Value["spec"].(M)
			unknown := unknownProjectPath(v)
			if !ok {
				if doc.Kind == "ApplicationSet" {
					return nil, Refuse("DYNAMIC_REFERENCE", "an unknown ApplicationSet template prevents a complete Project rename")
				}
				if _, present := v.Value["spec"]; present {
					return nil, Refuse("INPUT_UNAVAILABLE", "an unknown Application spec prevents a complete Project rename")
				}
				if unknown {
					return nil, Refuse("DYNAMIC_REFERENCE", "an unknown Project field prevents a complete rename")
				}
				continue
			}
			val, present := spec["project"]
			if !present && !unknown {
				continue
			}
			if unknown {
				return nil, Refuse("DYNAMIC_REFERENCE", "an unknown Project field prevents a complete rename")
			}
			name, err := projName(val)
			if err != nil {
				return nil, err
			}
			if doc.Kind != "ApplicationSet" {
				sites = append(sites, projectSite(doc, pathSpecProject, name, false))
			} else if doc.compact != nil {
				loc, _ := v.compactLocation(pathSpecProject)
				sites = append(sites, projectRenameSite{document: doc, name: name, span: loc.span, exact: loc.exactScalar})
			} else {
				p := []string{"spec", "template", "spec", "project"}
				if ov, ok := v.OverrideOrigins["spec/project"]; ok {
					matches := [][]string{}
					eachGenTemplate(specObj(doc), false, func(i int, k string, tpl M) {
						prefix := []string{"spec", "generators", strconv.Itoa(i), k, "template"}
						if len(tpl) > 0 && locate(doc.Root, prefix).Span() == ov.Span() {
							matches = append(matches, appendPath(prefix, "spec", "project"))
						}
					})
					if len(matches) != 1 {
						sites = append(sites, projectRenameSite{document: doc, name: name})
						continue
					}
					p = matches[0]
				}
				sites = append(sites, projectSite(doc, p, name, false))
			}
		}
	}
	return sites, nil
}

func projectRenameSelection(ctx context.Context, documents []Document, options DomainOptions, uri string, pos Position, requireFull bool) (*ProjectRenameTarget, []projectRenameSite, error) {
	sites, err := projectRenameSites(ctx, documents, options)
	if err != nil {
		return nil, nil, err
	}
	var sel *projectRenameSite
	for i := range sites {
		s := &sites[i]
		if docURI(s.document) == uri && s.document.compact == nil && s.exact {
			off, err := offsetOf(s.document.Snapshot, pos)
			if err != nil {
				return nil, nil, err
			}
			if inSpan(off, s.span) {
				if sel != nil && sel.name != s.name {
					return nil, nil, Refuse("AMBIGUOUS_BINDING", "Project selection is ambiguous")
				}
				sel = s
			}
		}
	}
	if sel == nil {
		return nil, nil, Refuse("NOT_RENAME_TARGET", "position is not an independently editable Project binding")
	}
	if sel.name == "default" {
		return nil, nil, Refuse("BUILTIN_BINDING", "the built-in default Project has implicit bindings and cannot be renamed")
	}
	decls, uris := 0, map[string]bool{}
	for _, s := range sites {
		if s.name == sel.name {
			if s.declaration {
				decls++
			}
			if s.document.compact != nil && requireFull {
				return nil, nil, Refuse("STALE_INPUT", "every affected Project document must be reacquired before rename")
			}
			if (s.document.compact == nil || s.document.Kind != "ApplicationSet") && !s.exact {
				return nil, nil, Refuse("SOURCE_NOT_EDITABLE", "a Project binding has a shared, derived or unmapped source")
			}
			uris[docURI(s.document)] = true
		}
	}
	if decls == 0 {
		return nil, nil, Refuse("BINDING_NOT_FOUND", "Project declaration is missing in the control-plane namespace")
	}
	if decls != 1 {
		return nil, nil, Refuse("AMBIGUOUS_BINDING", "Project declaration is missing or ambiguous in the control-plane namespace")
	}
	raw, _ := sel.document.Snapshot.Slice(sel.span)
	unq, sp, quoted := unquoteSpan(raw, sel.span)
	targetSpan := sel.span
	if quoted && unq == sel.name {
		targetSpan = sp
	}
	r, ok := spanRange(sel.document.Snapshot, targetSpan)
	if !ok {
		return nil, nil, fmt.Errorf("invalid project rename span")
	}
	return &ProjectRenameTarget{r, sel.name, slices.Sorted(maps.Keys(uris))}, sites, nil
}

func PrepareProjectRename(ctx context.Context, documents []Document, options DomainOptions, uri string, pos Position) (*ProjectRenameTarget, error) {
	t, _, err := projectRenameSelection(ctx, documents, options, uri, pos, false)
	return t, err
}

func RenameProject(ctx context.Context, documents []Document, options DomainOptions, uri string, pos Position, newName string) ([]DocumentPlan, error) {
	target, sites, err := projectRenameSelection(ctx, documents, options, uri, pos, true)
	if err != nil {
		return nil, err
	}
	if newName == "default" {
		return nil, Refuse("BUILTIN_BINDING", "the built-in default Project name has implicit bindings")
	}
	if len(newName) > 253 || !projectResourceName.MatchString(newName) {
		return nil, Refuse("INVALID_NAME", "Project name must be a DNS subdomain of at most 253 characters")
	}
	if newName == target.Placeholder {
		return []DocumentPlan{}, nil
	}
	if slices.ContainsFunc(sites, func(s projectRenameSite) bool { return s.name == newName }) {
		return nil, Refuse("AMBIGUOUS_BINDING", "new Project name is already declared or used by another binding")
	}
	encoded, _ := json.Marshal(newName)
	byURI, seen := map[source.URI]*DocumentPlan{}, map[string]bool{}
	for _, s := range sites {
		snap := s.document.Snapshot
		key := fmt.Sprintf("%s\x00%d:%d", snap.URI(), s.span.Start, s.span.End)
		if s.name == target.Placeholder && !seen[key] {
			seen[key] = true
			if byURI[snap.URI()] == nil {
				byURI[snap.URI()] = &DocumentPlan{s.document, edit.Plan{BaseRevision: snap.Revision()}}
			}
			plan := byURI[snap.URI()]
			if plan.Document.Target != s.document.Target || plan.Document.Snapshot.Revision() != snap.Revision() || plan.Document.Snapshot.Text() != snap.Text() {
				return nil, Refuse("STALE_INPUT", "affected document has inconsistent snapshot or target identity")
			}
			expectedText, err := snap.Slice(s.span)
			if err != nil {
				return nil, err
			}
			plan.Plan.Replacements = append(plan.Plan.Replacements, edit.Replacement{Span: s.span, ExpectedText: expectedText, NewText: string(encoded)})
		}
	}
	plans := make([]DocumentPlan, len(target.URIs))
	for i, u := range target.URIs {
		plan := byURI[source.URI(u)]
		if plan == nil {
			return nil, Refuse("SOURCE_NOT_EDITABLE", "affected Project document has no proved replacement")
		}
		slices.SortFunc(plan.Plan.Replacements, func(a, b edit.Replacement) int { return cmp.Compare(a.Span.Start, b.Span.Start) })
		plans[i] = *plan
	}
	if err := verifySafePlans(ctx, documents, options, plans, "", true, false); err != nil {
		return nil, err
	}
	return plans, nil
}
