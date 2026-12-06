package analysis

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"text/template/parse"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
	"sigs.k8s.io/yaml"
)

func eachSourceRef(doc Document, fn func(p []string, val string, def bool)) {
	for i, v := range objectSlice(specObj(doc)["sources"]) {
		src, prefix := object(v), []string{"spec", "sources", strconv.Itoa(i)}
		fn(appendPath(prefix, "ref"), literal(src["ref"]), true)
		for _, u := range helmValuePaths(object(src["helm"])) {
			fn(appendPath(prefix, append([]string{"helm"}, u.path...)...), literal(u.value), false)
		}
	}
}

func DocumentSymbol(doc Document, uri string) (Symbol, bool) {
	if docURI(doc) != uri {
		return Symbol{}, false
	}
	name := metaStr(doc, "name")
	if name == "" || !doc.exact(pathMetadataName) {
		return Symbol{}, false
	}
	return Symbol{name, 19, doc.rangeAt(nil), doc.rangeAt(pathMetadataName)}, true
}

func Symbols(documents []Document, uri string) []Symbol {
	out := []Symbol{}
	for _, doc := range documents {
		if sym, ok := DocumentSymbol(doc, uri); ok {
			out = append(out, sym)
		}
	}
	return out
}

func unknownPathsBelow(unknown map[string]bool, parts []string) map[string]bool {
	if len(unknown) == 0 {
		return nil
	}
	prefix := strings.Join(parts, "/")
	var out map[string]bool
	for u, isUnknown := range unknown {
		if !isUnknown {
			continue
		}
		if u == "" || u == prefix || (len(prefix) > len(u) && prefix[len(u)] == '/' && strings.HasPrefix(prefix, u)) {
			if out == nil {
				out = map[string]bool{}
			}
			out[""] = true
		} else if rest, ok := strings.CutPrefix(u, prefix+"/"); ok {
			if out == nil {
				out = map[string]bool{}
			}
			out[rest] = true
		}
	}
	return out
}

func pathUnknown(doc Document, parts []string) bool {
	if len(doc.UnknownPaths) == 0 {
		return false
	}
	if doc.UnknownPaths[""] {
		return true
	}
	full := strings.Join(parts, "/")
	if doc.UnknownPaths[full] {
		return true
	}
	for u, unknown := range doc.UnknownPaths {
		if unknown && len(full) > len(u) && full[len(u)] == '/' && strings.HasPrefix(full, u) {
			return true
		}
	}
	return false
}

func definitionQueryDocuments(documents []Document) []Document {
	docs := queryDocuments(documents)
	for _, doc := range documents {
		if doc.Kind == "ApplicationSet" {
			eachGenTemplate(specObj(doc), false, func(i int, k string, val M) {
				parts := []string{"spec", "generators", strconv.Itoa(i), k, "template"}
				if val != nil {
					docs = append(docs, Document{
						Snapshot:     doc.Snapshot,
						Root:         locate(doc.Root, parts),
						Value:        val,
						Origin:       doc.originBelow(parts),
						UnknownPaths: unknownPathsBelow(doc.UnknownPaths, parts),
						Kind:         "Application",
						Target:       doc.Target,
					})
				}
			})
		}
	}
	return docs
}

func dedupLocations(locs []Location) []Location {
	if len(locs) <= 1 {
		return locs
	}
	seen := make(map[Location]bool, len(locs))
	out := make([]Location, 0, len(locs))
	for _, loc := range locs {
		if !seen[loc] {
			seen[loc] = true
			out = append(out, loc)
		}
	}
	return out
}

func hasUnknownSourceRef(doc Document) bool {
	for p, unknown := range doc.UnknownPaths {
		if !unknown {
			continue
		}
		if p == "" || p == "spec" || p == "spec/sources" || (strings.HasPrefix(p, "spec/sources/") && (strings.HasSuffix(p, "/ref") || strings.Count(p, "/") == 2)) {
			return true
		}
	}
	return false
}

func isStaticRelPath(p string) bool {
	if p == "" || strings.Contains(p, "{{") || strings.Contains(p, "://") || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00\r\n") {
		return false
	}
	if len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) {
		return false
	}
	return true
}

func staticSourceCoords(doc Document, src M, srcParts []string, requirePath bool) (repoURL, targetRevision, sourcePath string, ok bool) {
	if src == nil || pathUnknown(doc, srcParts) {
		return "", "", "", false
	}
	if pathUnknown(doc, appendPath(srcParts, "repoURL")) || pathUnknown(doc, appendPath(srcParts, "targetRevision")) {
		return "", "", "", false
	}
	repoURL = literal(src["repoURL"])
	if repoURL == "" || strings.Contains(repoURL, "{{") {
		return "", "", "", false
	}
	if rawRev, present := src["targetRevision"]; present && rawRev != nil {
		rev, isStr := rawRev.(string)
		if !isStr {
			return "", "", "", false
		}
		targetRevision = rev
	}
	if strings.Contains(targetRevision, "{{") {
		return "", "", "", false
	}
	if requirePath {
		if pathUnknown(doc, appendPath(srcParts, "path")) {
			return "", "", "", false
		}
		sourcePath = literal(src["path"])
		if !isStaticRelPath(sourcePath) {
			return "", "", "", false
		}
	}
	return repoURL, targetRevision, sourcePath, true
}

func valueFileDefinition(doc Document, options DomainOptions, p Position) ([]Location, bool) {
	if doc.Kind != "Application" {
		return nil, false
	}
	off, err := offsetOf(doc.Snapshot, p)
	if err != nil {
		return nil, false
	}
	spec := specObj(doc)
	sources := objectSlice(spec["sources"])
	ctx := cmp.Or(options.Context, context.Background())
	if len(sources) > 0 {
		refsActive := sourceRefsActive(doc.Target, len(sources))
		for i, rawSrc := range sources {
			src := object(rawSrc)
			srcParts := []string{"spec", "sources", itoaFast(i)}
			if refsActive {
				refParts := appendPath(srcParts, "ref")
				if literal(src["ref"]) != "" && doc.exact(refParts) && contains(doc, doc.location(refParts), p) {
					if name, defs, _, ok := sourceReferences(doc, p); ok {
						return defs[name], true
					}
					return []Location{}, true
				}
			}
			helm := object(src["helm"])
			if helm == nil {
				continue
			}
			for _, u := range helmValuePaths(helm) {
				fieldParts := appendPath(srcParts, append([]string{"helm"}, u.path...)...)
				if !doc.exact(fieldParts) {
					continue
				}
				node := doc.location(fieldParts)
				if !contains(doc, node, p) {
					continue
				}
				val := literal(u.value)
				if val == "" || strings.Contains(val, "{{") || pathUnknown(doc, fieldParts) {
					return []Location{}, true
				}
				if strings.HasPrefix(val, "$") {
					if !refsActive {
						return []Location{}, true
					}
					name, defs, _, ok := sourceReferences(doc, p)
					if !ok {
						return []Location{}, true
					}
					refName, subpath, hasSlash := strings.Cut(val[1:], "/")
					raw, sp, _ := unquoteSpan(node.Raw(), node.Span())
					onSubpath := hasSlash && subpath != "" && strings.HasPrefix(raw, "$"+refName+"/") && off > sp.Start+1+len(refName)
					if onSubpath && isStaticRelPath(subpath) && options.ResolveLocalFile != nil && len(defs[name]) == 1 && !hasUnknownSourceRef(doc) {
						refIdx, refCount := -1, 0
						for j, candRaw := range sources {
							if literal(object(candRaw)["ref"]) == refName {
								refIdx = j
								refCount++
							}
						}
						if refCount == 1 && refIdx >= 0 {
							refSrc := object(sources[refIdx])
							refSrcParts := []string{"spec", "sources", itoaFast(refIdx)}
							if literal(refSrc["chart"]) == "" && !pathUnknown(doc, appendPath(refSrcParts, "chart")) {
								if repoURL, rev, _, okCoords := staticSourceCoords(doc, refSrc, refSrcParts, false); okCoords {
									if targetURI, found := options.ResolveLocalFile(ctx, repoURL, rev, "", subpath); found {
										return []Location{{URI: targetURI}}, true
									}
								}
							}
						}
					}
					return defs[name], true
				}
				if options.ResolveLocalFile == nil || !isStaticRelPath(val) {
					return []Location{}, true
				}
				if repoURL, rev, srcPath, okCoords := staticSourceCoords(doc, src, srcParts, true); okCoords {
					if targetURI, found := options.ResolveLocalFile(ctx, repoURL, rev, srcPath, val); found {
						return []Location{{URI: targetURI}}, true
					}
				}
				return []Location{}, true
			}
		}
		return nil, false
	}
	src := object(spec["source"])
	if src == nil || options.ResolveLocalFile == nil {
		return nil, false
	}
	helm := object(src["helm"])
	if helm == nil {
		return nil, false
	}
	for _, u := range helmValuePaths(helm) {
		fieldParts := appendPath(pathSpecSource, append([]string{"helm"}, u.path...)...)
		if !doc.exact(fieldParts) {
			continue
		}
		node := doc.location(fieldParts)
		if !contains(doc, node, p) {
			continue
		}
		val := literal(u.value)
		if val == "" || strings.HasPrefix(val, "$") || !isStaticRelPath(val) || pathUnknown(doc, fieldParts) {
			return []Location{}, true
		}
		if repoURL, rev, srcPath, okCoords := staticSourceCoords(doc, src, pathSpecSource, true); okCoords {
			if targetURI, found := options.ResolveLocalFile(ctx, repoURL, rev, srcPath, val); found {
				return []Location{{URI: targetURI}}, true
			}
		}
		return []Location{}, true
	}
	return nil, false
}

// ProjectDefinitionTarget reports the static spec.project name when p selects
// an exact Application or ApplicationSet template spec.project value in uri.
func ProjectDefinitionTarget(documents []Document, uri string, p Position) (string, bool) {
	checkApp := func(doc Document) (string, bool) {
		project := literal(specObj(doc)["project"])
		if project == "" || strings.Contains(project, "{{") || pathUnknown(doc, pathSpecProject) {
			return "", false
		}
		if doc.exact(pathSpecProject) && contains(doc, doc.location(pathSpecProject), p) {
			return project, true
		}
		return "", false
	}
	for _, doc := range documents {
		if docURI(doc) != uri {
			continue
		}
		switch doc.Kind {
		case "Application":
			if project, ok := checkApp(doc); ok {
				return project, true
			}
		case "ApplicationSet":
			for _, d := range definitionQueryDocuments([]Document{doc}) {
				if d.Kind == "Application" {
					if project, ok := checkApp(d); ok {
						return project, true
					}
				}
			}
		}
	}
	return "", false
}

func Definition(documents []Document, options DomainOptions, uri string, p Position) []Location {
	out, docs := []Location{}, definitionQueryDocuments(documents)
	for _, doc := range docs {
		if docURI(doc) == uri {
			if locs, handled := valueFileDefinition(doc, options, p); handled {
				return dedupLocations(locs)
			}
		}
	}
	for _, doc := range docs {
		if project := literal(specObj(doc)["project"]); docURI(doc) == uri && doc.Kind == "Application" && project != "" && !strings.Contains(project, "{{") && !pathUnknown(doc, pathSpecProject) && doc.exact(pathSpecProject) && contains(doc, doc.location(pathSpecProject), p) {
			for _, cand := range docs {
				if cand.Kind == "AppProject" && cand.exact(pathMetadataName) && metaStr(cand, "name") == project && (options.ControlPlaneNamespace == "" || metaStr(cand, "namespace") == options.ControlPlaneNamespace) {
					out = append(out, Location{docURI(cand), cand.rangeAt(pathMetadataName)})
				}
			}
		}
	}
	return dedupLocations(out)
}

func References(documents []Document, options DomainOptions, uri string, p Position, includeDecl bool) []Location {
	locs, _ := referenceQuery(documents, options, uri, p, includeDecl, false)
	return locs
}

func ReferencesExplained(documents []Document, options DomainOptions, uri string, p Position, includeDecl bool) ([]Location, *Refusal) {
	return referenceQuery(documents, options, uri, p, includeDecl, true)
}

func referenceQuery(documents []Document, options DomainOptions, uri string, p Position, includeDecl, explain bool) ([]Location, *Refusal) {
	out, orig, docs, ctx := []Location{}, documents, queryDocuments(documents), cmp.Or(options.Context, context.Background())
	for _, doc := range docs {
		if docURI(doc) == uri {
			if name, defs, uses, ok := sourceReferences(doc, p); ok {
				if len(defs[name]) != 1 {
					code := "AMBIGUOUS_BINDING"
					if len(defs[name]) == 0 {
						code = "BINDING_NOT_FOUND"
					}
					return out, Refuse(code, "source reference has no unique mapped definition")
				}
				out = append(out, uses[name]...)
				if includeDecl {
					out = append(out, defs[name]...)
				}
				if !explain {
					return out, nil
				}
				for k, unknown := range doc.UnknownPaths {
					parts := strings.Split(k, "/")
					if unknown && (k == "" || k == "spec" || len(parts) >= 2 && parts[0] == "spec" && parts[1] == "sources" && (len(parts) <= 3 || parts[3] == "ref" || parts[3] == "helm" && (len(parts) == 4 || parts[4] == "valueFiles" || parts[4] == "fileParameters"))) {
						return out, Refuse("DYNAMIC_REFERENCE", "dynamic or replaced source references prevent a complete location count")
					}
				}
				items, err := sourceOccurrences(ctx, doc)
				var ref *Refusal
				if err != nil {
					ref = ExplainRefusal(err)
				} else if slices.ContainsFunc(items, func(it sourceOccurrence) bool { return !it.precise }) {
					ref = Refuse("REFERENCE_COVERAGE_UNKNOWN", "shared or derived source references prevent a complete location count")
				}
				return out, cmp.Or(ref, projectionReferenceLimit(orig, uri))
			}
		}
	}
	project := ""
	for _, doc := range docs {
		if docURI(doc) == uri {
			if doc.Kind == "AppProject" && doc.exact(pathMetadataName) && contains(doc, locate(doc.Root, pathMetadataName), p) && metaStr(doc, "namespace") == options.ControlPlaneNamespace {
				project = metaStr(doc, "name")
			}
			if doc.Kind == "Application" && doc.exact(pathSpecProject) && contains(doc, locate(doc.Root, pathSpecProject), p) {
				project = literal(specObj(doc)["project"])
			}
		}
	}
	if options.ControlPlaneNamespace == "" {
		return out, Refuse("TARGET_UNKNOWN", "Project references require a known controlPlaneNamespace")
	}
	if project == "" {
		return out, Refuse("NOT_REFERENCE_TARGET", "position is not a supported literal reference binding")
	}
	if explain && strings.ContainsAny(project, "${}") {
		return out, Refuse("DYNAMIC_REFERENCE", "the selected Project reference is dynamic")
	}
	if explain && project == "default" {
		return out, Refuse("BUILTIN_BINDING", "the default Project has implicit uses; an explicit location list cannot prove their absence")
	}
	matches := 0
	for _, doc := range docs {
		if doc.Kind == "AppProject" && metaStr(doc, "name") == project && metaStr(doc, "namespace") == options.ControlPlaneNamespace {
			matches++
		}
	}
	if matches != 1 {
		code := "AMBIGUOUS_BINDING"
		if matches == 0 {
			code = "BINDING_NOT_FOUND"
		}
		return out, Refuse(code, "Project references require one declaration in the control-plane namespace")
	}
	for _, doc := range docs {
		if doc.Kind == "Application" && literal(specObj(doc)["project"]) == project && doc.exact(pathSpecProject) {
			out = append(out, Location{docURI(doc), doc.rangeAt(pathSpecProject)})
		}
		if includeDecl && doc.Kind == "AppProject" && metaStr(doc, "name") == project && metaStr(doc, "namespace") == options.ControlPlaneNamespace && doc.exact(pathMetadataName) {
			out = append(out, Location{docURI(doc), doc.rangeAt(pathMetadataName)})
		}
	}
	if !explain {
		return out, nil
	}
	for _, doc := range docs {
		if err := ctx.Err(); err != nil {
			return out, ExplainRefusal(err)
		}
		if doc.Kind == "AppProject" && strings.ContainsAny(metaStr(doc, "namespace"), "${}") {
			return out, Refuse("TARGET_UNKNOWN", "an unknown Project namespace prevents proving reference uniqueness")
		}
		if doc.Kind == "Application" {
			v, present := specObj(doc)["project"]
			unknown := doc.UnknownPaths[""] || doc.UnknownPaths["spec"] || doc.UnknownPaths["spec/project"]
			if present || unknown {
				proj, ok := v.(string)
				if !ok || unknown || strings.ContainsAny(proj, "${}") {
					return out, Refuse("DYNAMIC_REFERENCE", "unknown or dynamic Project uses prevent a complete reference count")
				}
				if !doc.exact(pathSpecProject) {
					return out, Refuse("REFERENCE_COVERAGE_UNKNOWN", "a Project use has no independent source location")
				}
			}
		}
	}
	return out, projectionReferenceLimit(orig, "")
}

func SchemaHover(ctx context.Context, doc Document, p Position) *Hover {
	off, err := offsetOf(doc.Snapshot, p)
	if err != nil {
		return nil
	}
	parts, node, isKey, ok := at(doc.Root, off, nil)
	if !ok || (!isKey && node.Kind() != yamlview.Scalar && node.Kind() != yamlview.Alias) {
		return nil
	}
	doc, err = automaticQueryDocument(ctx, doc, parts)
	if err != nil {
		return nil
	}
	var nodes []*schema.Schema
	var k string
	if prep := doc.meta.prepared(doc.CompiledSchema); prep != nil {
		cur, err := traceSq(ctx, "Lookup", func() (schemaquery.Cursor, error) {
			return prep.At(ctx, parts, doc.Value, schemaquery.Limits{})
		})
		if err != nil || cur.Empty() {
			return nil
		}
		nodes = cur.Nodes()
		if len(nodes) == 0 {
			return nil
		}
		k, err = traceSq(ctx, "Type", func() (string, error) {
			return cur.Type(ctx, schemaquery.Limits{})
		})
		if err != nil {
			return nil
		}
	} else {
		q, err := sqLookup(ctx, doc.CompiledSchema, parts, doc.Value)
		if err != nil || len(q.Nodes) == 0 {
			return nil
		}
		k, err = sqType(ctx, doc.CompiledSchema, parts, doc.Value)
		if err != nil {
			return nil
		}
		nodes = q.Nodes
	}
	descs := make([]string, 0, 2)
	var seen map[string]bool
	var firstDefault *any
	for _, n := range nodes {
		if firstDefault == nil && n.Default != nil {
			firstDefault = n.Default
		}
		if n.Description == "" {
			continue
		}
		if len(descs) == 0 {
			descs = append(descs, n.Description)
		} else if len(descs) == 1 && descs[0] == n.Description {
			continue
		} else {
			if seen == nil {
				seen = make(map[string]bool, 4)
				for _, d := range descs {
					seen[d] = true
				}
			}
			if !seen[n.Description] {
				seen[n.Description] = true
				descs = append(descs, n.Description)
			}
		}
	}
	text := strings.Join(descs, "\n\n") + fmt.Sprintf("\n\nType: %s\n\nTarget: %s\n\nSource: embedded Argo CD CRD\n\n%s", k, doc.Target, assets.SchemaSource(doc.Target, doc.Kind))
	if firstDefault != nil {
		b, _ := json.Marshal(*firstDefault)
		text += "\n\nDefault: " + string(b)
	}
	o := doc.origin(parts)
	if o.Kind != "exact" {
		text += "\n\nValue source: " + o.Kind
	}
	return &Hover{
		Contents: MarkupContent{Kind: "markdown", Value: text},
		Range:    nodeRange(doc, node),
	}
}

func Complete(ctx context.Context, doc Document, p Position) []Completion {
	out := []Completion{}
	off, err := offsetOf(doc.Snapshot, p)
	if err != nil {
		return out
	}
	parts, node, isKey, ok := at(doc.Root, off, nil)
	editRange, sep, suffix := nodeRange(doc, node), "", ""
	if empty, found := emptyValueAt(doc, doc.Root, off, nil); found {
		parts, isKey, ok, editRange = empty, false, true, Range{p, p}
		text := doc.Snapshot.Text()
		if off < len(text) && text[off] == '#' {
			suffix = " "
		}
		if off > 0 && text[off-1] == ':' {
			sep = " "
		}
	}
	if !ok || !doc.exact(parts) {
		return out
	}
	if isKey && len(parts) > 0 {
		raw, sp, quoted := unquoteSpan(node.Raw(), node.Span())
		if (len(node.Raw()) >= 2 && (node.Raw()[0] == '"' || node.Raw()[0] == '\'') && !quoted) || (quoted && strings.ContainsAny(raw, "\\\"'")) || off != sp.End {
			return out
		}
		r, rOK := spanRange(doc.Snapshot, sp)
		if !rOK {
			return out
		}
		return fieldCompletions(ctx, doc, parts[:len(parts)-1], doc.Snapshot.Text()[sp.Start:sp.End], r, "", parts[len(parts)-1])
	}
	doc, err = automaticQueryDocument(ctx, doc, parts)
	if err != nil {
		return out
	}
	vals, err := sqValues(ctx, doc.CompiledSchema, parts, doc.Value)
	if err != nil {
		return out
	}
	for _, v := range vals {
		if b, e := json.Marshal(v); e == nil {
			out = append(out, Completion{fmt.Sprint(v), 20, "Argo CD " + doc.Target, TextEdit{editRange, sep + string(b) + suffix}})
		}
	}
	slices.SortFunc(out, func(a, b Completion) int { return cmp.Compare(a.Label, b.Label) })
	return out
}

func at(node yamlview.Node, off int, parts []string) ([]string, yamlview.Node, bool, bool) {
	if !inSpan(off, node.Span()) {
		return nil, node, false, false
	}
	for i := range node.MemberCount() {
		m := node.MemberAt(i)
		keyHit := inSpan(off, m.Key.Span())
		valHit := !keyHit && inSpan(off, m.Value.Span())
		if !keyHit && !valHit {
			continue
		}
		if key, ok := decodeKey(m.Key.Raw()); ok {
			p := appendPath(parts, key)
			if keyHit {
				return p, m.Key, true, true
			}
			if pp, n, k, ok := at(m.Value, off, p); ok {
				return pp, n, k, ok
			}
		}
	}
	for i := range node.ElementCount() {
		child := node.ElementAt(i)
		if !inSpan(off, child.Span()) {
			continue
		}
		if pp, n, k, ok := at(child, off, appendPath(parts, itoaFast(i))); ok {
			return pp, n, k, ok
		}
	}
	return parts, node, false, true
}

func valueAt(value any, parts []string) any {
	for _, p := range parts {
		switch v := value.(type) {
		case M:
			value = v[p]
		case []any:
			i, err := strconv.Atoi(p)
			if err != nil || i < 0 || i >= len(v) {
				return nil
			}
			value = v[i]
		default:
			return nil
		}
	}
	return value
}

func queryDocuments(docs []Document) (out []Document) {
	for _, doc := range docs {
		v := []Document{doc}
		if doc.Kind == "ApplicationSet" {
			v, _ = appSetVariants(doc)
		}
		out = append(out, v...)
	}
	return out
}

func sourceReferences(doc Document, p Position) (string, map[string][]Location, map[string][]Location, bool) {
	defs, uses, decls, selected := map[string][]Location{}, map[string][]Location{}, map[string]int{}, ""
	if doc.Kind != "Application" || !sourceRefsActive(doc.Target, len(objectSlice(specObj(doc)["sources"]))) {
		return "", defs, uses, false
	}
	eachSourceRef(doc, func(parts []string, val string, def bool) {
		name := val
		if !def {
			rest, ok := strings.CutPrefix(val, "$")
			if !ok {
				return
			}
			name, _, _ = strings.Cut(rest, "/")
		} else if name == "" {
			return
		} else {
			decls[name]++
		}
		if doc.exact(parts) {
			node := locate(doc.Root, parts)
			m := uses
			if def {
				m = defs
			}
			m[name] = append(m[name], Location{docURI(doc), nodeRange(doc, node)})
			if contains(doc, node, p) {
				selected = name
			}
		}
	})
	for name, count := range decls {
		if count != len(defs[name]) {
			defs[name] = []Location{}
		}
	}
	return selected, defs, uses, selected != ""
}

func RecoverProjectUse(ctx context.Context, s source.Snapshot, target string, p Position) *Document {
	off, err := offsetOf(s, p)
	if err != nil {
		return nil
	}
	rec := recoverReferencePrefix(ctx, s, target, off)
	if rec == nil || rec.document.Kind != "Application" || !rec.permits(ctx, pathSpecProject) {
		return nil
	}
	doc := rec.document
	if _, ok := referenceLiteral(doc.location(pathSpecProject)); !ok || !contains(doc, doc.location(pathSpecProject), p) {
		return nil
	}
	return &doc
}

func automaticQueryDocument(ctx context.Context, doc Document, active []string) (Document, error) {
	if doc.Target != "auto" || doc.CompiledSchema == nil || len(doc.CompiledSchema.AnyOf) < 2 {
		return doc, nil
	}
	possible, err := traceSq(ctx, "SelectShapes", func() ([]*schema.Schema, error) {
		return schemaquery.SelectShapes(ctx, doc.CompiledSchema.AnyOf, doc.Value, active, schemaquery.Limits{})
	})
	if err != nil || len(possible) == 0 || len(possible) == len(doc.CompiledSchema.AnyOf) {
		return doc, err
	}
	sel := *doc.CompiledSchema
	sel.AnyOf, doc.CompiledSchema = possible, &sel
	return doc, nil
}

func fieldCompletions(ctx context.Context, doc Document, parent []string, prefix string, r Range, suffix, current string) []Completion {
	doc, err := automaticQueryDocument(ctx, doc, appendPath(parent, current))
	if err != nil {
		return nil
	}
	existing := object(valueAt(doc.Value, parent))
	if prep := doc.meta.prepared(doc.CompiledSchema); prep != nil {
		cur, err := traceSq(ctx, "Lookup", func() (schemaquery.Cursor, error) {
			return prep.At(ctx, parent, doc.Value, schemaquery.Limits{})
		})
		if err != nil {
			return nil
		}
		fields := map[string]bool{}
		for _, node := range cur.Nodes() {
			for name := range node.Properties {
				if strings.HasPrefix(name, prefix) {
					if _, exists := existing[name]; !exists || name == current {
						fields[name] = true
					}
				}
			}
		}
		out := make([]Completion, 0, len(fields))
		detailSuffix := "; Argo CD " + doc.Target
		if cur.Ambiguous() {
			detailSuffix += "; candidate (branch unresolved)"
		}
		for name := range fields {
			allowed, err := traceSq(ctx, "AllowsKey", func() (bool, error) {
				return cur.AllowsKey(ctx, name, schemaquery.Limits{})
			})
			if err != nil {
				return nil
			}
			if allowed {
				childCur, err := cur.StepProperty(ctx, name, existing[name], schemaquery.Limits{})
				if err != nil {
					return nil
				}
				k, err := traceSq(ctx, "Type", func() (string, error) {
					return childCur.Type(ctx, schemaquery.Limits{})
				})
				if err != nil {
					return nil
				}
				out = append(out, Completion{name, 10, k + detailSuffix, TextEdit{r, name + suffix}})
			}
		}
		slices.SortFunc(out, func(a, b Completion) int { return cmp.Compare(a.Label, b.Label) })
		return out
	}
	q, err := sqLookup(ctx, doc.CompiledSchema, parent, doc.Value)
	if err != nil {
		return nil
	}
	fields := map[string]bool{}
	for _, node := range q.Nodes {
		for name := range node.Properties {
			if strings.HasPrefix(name, prefix) {
				if _, exists := existing[name]; !exists || name == current {
					fields[name] = true
				}
			}
		}
	}
	out := make([]Completion, 0, len(fields))
	detailSuffix := "; Argo CD " + doc.Target
	if q.Ambiguous {
		detailSuffix += "; candidate (branch unresolved)"
	}
	for name := range fields {
		p := appendPath(parent, name)
		allowed, err := traceSq(ctx, "AllowsKey", func() (bool, error) {
			return schemaquery.AllowsKey(ctx, doc.CompiledSchema, p, doc.Value, schemaquery.Limits{})
		})
		if err != nil {
			return nil
		}
		if allowed {
			k, err := sqType(ctx, doc.CompiledSchema, p, doc.Value)
			if err != nil {
				return nil
			}
			out = append(out, Completion{name, 10, k + detailSuffix, TextEdit{r, name + suffix}})
		}
	}
	slices.SortFunc(out, func(a, b Completion) int { return cmp.Compare(a.Label, b.Label) })
	return out
}

func FieldCompletions(ctx context.Context, s source.Snapshot, target string, documents []Document, p Position, caches ...*SchemaCache) []Completion {
	for _, doc := range documents {
		if doc.Snapshot.URI() == s.URI() {
			if items := Complete(ctx, doc, p); len(items) > 0 {
				return items
			}
		}
	}
	off, err := offsetOf(s, p)
	if err != nil {
		return nil
	}
	text := s.Text()
	start, nl := lineStartOf(text, off), strings.IndexByte(text[off:], '\n')
	end := len(text)
	if nl >= 0 {
		end = off + nl
	}
	before := text[start:off]
	prefix := strings.TrimLeft(before, " ")
	if strings.HasPrefix(prefix, "- ") {
		prefix = strings.TrimLeft(prefix[2:], " ")
	}
	indent := len(before) - len(prefix)
	if indent == 0 || strings.TrimSpace(text[off:end]) != "" || strings.ContainsFunc(prefix, func(r rune) bool { return !isIdentRune(r) }) {
		return nil
	}
	const marker = "argocdQueryFieldPlaceholder"
	patched := text[:start+indent] + marker + ": null" + text[off:]
	snap, err := source.New(s.URI(), s.Revision(), patched)
	if err != nil {
		return nil
	}
	view, err := parseView(ctx, snap, "recovery")
	if err != nil {
		return nil
	}
	for _, d := range view.Documents() {
		if inSpan(start+indent, d.Span()) && !d.Complete() {
			if cut := strings.IndexByte(patched[start+indent:], '\n'); cut >= 0 {
				snap, err = source.New(s.URI(), s.Revision(), patched[:start+indent+cut+1])
				if err != nil {
					return nil
				}
				view, err = parseView(ctx, snap, "recovery")
				if err != nil {
					return nil
				}
			}
			break
		}
	}
	for _, d := range view.Documents() {
		if !d.Complete() || !inSpan(start+indent, d.Span()) {
			continue
		}
		if proj, e := projectValues(ctx, snap, d); e == nil {
			val, root := object(proj.Value), d.Root()
			api, k := literal(val["apiVersion"]), literal(val["kind"])
			parts, node, isKey, ok := at(root, start+indent+len(marker), nil)
			if !isOwned(api, k) || !ok || !isKey || node.Raw() != marker || len(parts) == 0 {
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			var compiled *schema.Schema
			var schemaData M
			var meta *lazySchemaMeta
			if i := slices.IndexFunc(documents, func(o Document) bool { return o.Target == target && o.Kind == k }); i >= 0 {
				compiled, schemaData, meta = documents[i].CompiledSchema, documents[i].SchemaData, documents[i].meta
				if compiled != nil {
					wt.Add(ctx, "schemaReuseHits", 1)
				}
			}
			if compiled == nil {
				var prep preparedSchema
				var err error
				if len(caches) > 0 && caches[0] != nil {
					prep, err = caches[0].get(ctx, target, api, k)
				} else {
					prep, err = loadAndCompileSchema(ctx, target, api, k)
				}
				if err != nil {
					return nil
				}
				compiled, schemaData, meta = prep.compiled, prep.data, prep.meta
			}
			doc := Document{meta: meta, SchemaData: schemaData, Snapshot: snap, Root: root, Value: val, Origin: proj.Origin, Kind: k, Target: target, CompiledSchema: compiled}
			if begin, e := s.Position(start + indent); e == nil && doc.exact(parts) {
				return fieldCompletions(ctx, doc, parts[:len(parts)-1], prefix, Range{Position{begin.Line, begin.UTF16Column}, p}, ": ", marker)
			}
		}
	}
	return nil
}

func emptyValueAt(doc Document, node yamlview.Node, off int, parts []string) ([]string, bool) {
	text := doc.Snapshot.Text()
	for i := range node.MemberCount() {
		m := node.MemberAt(i)
		if m.Value.Kind() == yamlview.Empty {
			end := m.Key.Span().End
			if off > end && end < len(text) && off <= len(text) && text[end] == ':' && isSpacesOrTabs(text[end+1:off]) {
				if key, ok := decodeKey(m.Key.Raw()); ok {
					return appendPath(parts, key), true
				}
			}
			continue
		}
		sp := m.Value.Span()
		if off < sp.Start || (off > sp.End && !isTrailingColonSpaces(text, sp.End, off)) {
			continue
		}
		if key, ok := decodeKey(m.Key.Raw()); ok {
			if found, ok := emptyValueAt(doc, m.Value, off, appendPath(parts, key)); ok {
				return found, true
			}
		}
	}
	for i := range node.ElementCount() {
		c := node.ElementAt(i)
		sp := c.Span()
		if off < sp.Start || (off > sp.End && !isTrailingColonSpaces(text, sp.End, off)) {
			continue
		}
		if found, ok := emptyValueAt(doc, c, off, appendPath(parts, itoaFast(i))); ok {
			return found, true
		}
	}
	return nil, false
}

func ReferenceCandidates(ctx context.Context, s source.Snapshot, target string, documents []Document, options DomainOptions, p Position) []Completion {
	out := []Completion{}
	off, err := offsetOf(s, p)
	if err != nil {
		return out
	}
	var selected []Document
	for _, d := range documents {
		if d.Snapshot.URI() == s.URI() && inSpan(off, d.Root.Span()) {
			selected = append(selected, d)
		}
	}
	var rec *referenceRecovery
	if len(selected) == 0 {
		rec = recoverReferencePrefix(ctx, s, target, off)
		if rec == nil {
			return out
		}
		selected = append(selected, rec.document)
	}
	for _, doc := range selected {
		if ctx.Err() != nil {
			return out
		}
		var tplPath []string
		if doc.Kind == "ApplicationSet" {
			tplPath = pathSpecTemplate
			doc.Origin, doc.Value, doc.Root, doc.Kind = doc.originBelow(tplPath), object(specObj(doc)["template"]), locate(doc.Root, tplPath), "Application"
		}
		if doc.Kind != "Application" {
			continue
		}
		parts, node, key, ok := at(doc.Root, off, nil)
		empty := emptyProjectAt(doc.Root, s, off)
		if empty {
			parts, key, ok = pathSpecProject, false, true
		}
		if !ok || key || !doc.exact(parts) || !exactReferencePath(doc.Root, parts) || (!empty && !isSimpleScalar(node)) || (rec != nil && !rec.permits(ctx, appendPath(tplPath, parts...))) {
			continue
		}
		nodeRaw, nodeSpan := node.Raw(), node.Span()
		if empty {
			nodeRaw, nodeSpan = "", source.Span{Start: off, End: off}
		}
		raw, sp, quoted := unquoteSpan(nodeRaw, nodeSpan)
		if strings.ContainsAny(raw, "\\") || strings.Contains(raw, "''") || off < sp.Start || off > sp.Start+len(raw) {
			continue
		}
		prefix := raw[:off-sp.Start]
		add := func(name, detail string, span source.Span) {
			text := name
			if quoted {
				if node.Raw()[0] == '\'' {
					text = strings.ReplaceAll(name, "'", "''")
				} else {
					b, _ := json.Marshal(name)
					text = string(b[1 : len(b)-1])
				}
			} else if len(parts) > 1 && parts[1] == "sources" {
				if strings.ContainsAny(name, " \t\r\n\"'\\:{}[],#") {
					return
				}
			} else {
				var v any
				if yaml.UnmarshalStrict([]byte(name), &v) != nil || v != name {
					b, _ := json.Marshal(name)
					text = string(b)
				}
			}
			if empty {
				lead, trail := "", ""
				if span.Start > 0 && s.Text()[span.Start-1] == ':' {
					lead = " "
				}
				if span.End < len(s.Text()) && s.Text()[span.End] == '#' {
					trail = " "
				}
				text = lead + text + trail
			}
			if r, ok := spanRange(s, span); ok {
				if rec != nil {
					detail += "; reliable prefix only"
				}
				out = append(out, Completion{name, 18, detail, TextEdit{r, text}})
			}
		}
		if strings.Join(parts, "/") == "spec/project" {
			for _, cand := range documents {
				if ctx.Err() != nil {
					return out
				}
				name, ns := metaStr(cand, "name"), metaStr(cand, "namespace")
				if cand.Kind == "AppProject" && name != "" && !strings.Contains(name, "{{") && strings.HasPrefix(name, prefix) && (options.ControlPlaneNamespace == "" || ns == options.ControlPlaneNamespace) {
					o := cand.origin(pathMetadataName)
					var detail string
					if o.Kind == "exact" {
						detail = fmt.Sprintf("AppProject %s/%s; %s:%d", ns, name, docURI(cand), cand.rangeAt(pathMetadataName).Start.Line+1)
					} else {
						detail = fmt.Sprintf("AppProject %s/%s; %s; %s location", ns, name, docURI(cand), o.Kind)
					}
					if options.ControlPlaneNamespace == "" {
						detail += "; navigation candidate; policy and reverse references require controlPlaneNamespace"
					}
					add(name, detail, source.Span{Start: sp.Start, End: sp.Start + len(raw)})
				}
			}
		} else if len(parts) >= 6 && parts[0] == "spec" && parts[1] == "sources" && parts[3] == "helm" && ((len(parts) == 6 && parts[4] == "valueFiles") || (len(parts) == 7 && parts[4] == "fileParameters" && parts[6] == "path")) && strings.HasPrefix(prefix, "$") {
			slash, sources := strings.IndexByte(raw, '/'), locate(doc.Root, pathSpecSources)
			if slash < 0 {
				slash = len(raw)
			}
			if off <= sp.Start+slash && sourceRefsActive(doc.Target, len(sources.Elements())) {
				for i, item := range sources.Elements() {
					rp := []string{"spec", "sources", strconv.Itoa(i), "ref"}
					if ref := locate(item, []string{"ref"}); doc.exact(rp) && exactReferencePath(doc.Root, rp) {
						if name, ok := referenceLiteral(ref); ok && strings.HasPrefix(name, prefix[1:]) {
							pos, _ := s.Position(ref.Span().Start)
							add(name, fmt.Sprintf("source ref; %s:%d:%d", s.URI(), pos.Line+1, pos.UTF16Column+1), source.Span{Start: sp.Start + 1, End: sp.Start + slash})
						}
					}
				}
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Completion) int {
		return cmp.Or(cmp.Compare(a.Label, b.Label), cmp.Compare(a.Detail, b.Detail))
	})
	return out
}

func referenceLiteral(node yamlview.Node) (string, bool) {
	return referenceLiteralFast(node)
}

func exactReferencePath(root yamlview.Node, parts []string) bool {
	node := root
	for _, part := range parts {
		if node.Kind() == yamlview.Sequence {
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= node.ElementCount() {
				return false
			}
			node = node.ElementAt(i)
			continue
		}
		matches := 0
		var next yamlview.Node
		for i := range node.MemberCount() {
			m := node.MemberAt(i)
			k, kOK := decodeKey(m.Key.Raw())
			if !kOK || k == "<<" {
				return false
			}
			if k == part {
				matches++
				next = m.Value
			}
		}
		if matches != 1 {
			return false
		}
		node = next
	}
	return true
}

func emptyProjectAt(root yamlview.Node, s source.Snapshot, off int) bool {
	return exactReferencePath(root, pathSpecProject) && slices.ContainsFunc(locate(root, pathSpec).Members(), func(m yamlview.Member) bool {
		k, ok := decodeKey(m.Key.Raw())
		start := m.Key.Span().End
		return ok && k == "project" && m.Value.Kind() == yamlview.Empty && off >= start && off <= len(s.Text()) && !strings.ContainsAny(s.Text()[start:off], "\r\n") && strings.TrimSpace(s.Text()[start:off]) == ":"
	})
}

func scanLines(text string, start, end int, fn func(at int, line, body string, col int) bool) {
	for at, n := start, 0; at < end; at += n + 1 {
		n = strings.IndexByte(text[at:end], '\n')
		if n < 0 {
			n = end - at
		}
		line := text[at : at+n]
		body := strings.TrimLeft(line, " \t")
		if !fn(at, line, body, len(line)-len(body)) {
			return
		}
	}
}

func recoverReferencePrefix(ctx context.Context, s source.Snapshot, target string, off int) *referenceRecovery {
	view, err := parseView(ctx, s, "recovery")
	if err != nil {
		return nil
	}
	docs := view.Documents()
	di := slices.IndexFunc(docs, func(d yamlview.Document) bool { return !d.Complete() && inSpan(off, d.Span()) })
	if di < 0 {
		return nil
	}
	damaged, end, nl := docs[di], len(s.Text()), strings.IndexByte(s.Text()[off:], '\n')
	if nl >= 0 {
		end = off + nl + 1
	}
	prefix, err := source.New(s.URI(), s.Revision(), s.Text()[:end])
	if err != nil {
		return nil
	}
	prefixView, err := parseView(ctx, prefix, "recovery")
	if err != nil {
		return nil
	}
	for _, d := range prefixView.Documents() {
		if root := d.Root(); d.Complete() && inSpan(off, root.Span()) && root.Span().Start >= damaged.Span().Start && root.Span().End <= damaged.Span().End {
			if proj, err := projectValues(ctx, prefix, d); err == nil {
				val := object(proj.Value)
				if k := literal(val["kind"]); literal(val["apiVersion"]) == argoAPIVersion && (k == "Application" || k == "ApplicationSet") {
					return &referenceRecovery{Document{Snapshot: s, Root: root, Kind: k, Target: target, Value: val, Origin: proj.Origin}, damaged.Span()}
				}
			}
		}
	}
	return nil
}

func (r referenceRecovery) permits(ctx context.Context, parts []string) bool {
	doc := r.document
	if !doc.exact(parts) || !exactReferencePath(doc.Root, parts) {
		return false
	}
	text := doc.Snapshot.Text()
	for i := r.span.Start; i < r.span.End; i++ {
		if (i%4096 == 0 && ctx.Err() != nil) || (strings.ContainsRune("*&!", rune(text[i])) && (i == r.span.Start || strings.ContainsRune(" \t\r\n[{,:?-", rune(text[i-1])))) {
			return false
		}
	}
	return r.identityKnown(ctx) && r.permitsPath(ctx, parts)
}

func (r referenceRecovery) permitsPath(ctx context.Context, parts []string) bool {
	doc, node, parentIndent := r.document, r.document.Root, -1
	for i, part := range parts {
		if node.Kind() == yamlview.Sequence {
			text := doc.Snapshot.Text()
			end := recoveryBlockEnd(text, lineStartOf(text, node.Span().Start), r.span.End, parentIndent)
			return node.Span().End <= end && !slices.ContainsFunc(strings.Split(text[node.Span().End:end], "\n"), func(l string) bool { rest := strings.TrimSpace(l); return rest != "" && !strings.HasPrefix(rest, "#") }) && exactReferencePath(node, parts[i:])
		}
		keys, indent, kOK := r.mappingKeys(ctx, node, parentIndent)
		if !kOK {
			return false
		}
		found := false
		for _, m := range node.Members() {
			if k, dOK := decodeKey(m.Key.Raw()); dOK && k == part {
				atPos, exists := keys[k]
				if !exists || atPos != m.Key.Span().Start {
					return false
				}
				if i == len(parts)-1 {
					return r.scalarComplete(ctx, m, k, indent, valueAt(doc.Value, parts))
				}
				node, parentIndent, found = m.Value, indent, true
				break
			}
		}
		if !found {
			return false
		}
	}
	return ctx.Err() == nil
}

func (r referenceRecovery) scalarComplete(ctx context.Context, m yamlview.Member, key string, indent int, expected any) bool {
	if m.Value.Kind() != yamlview.Scalar && m.Value.Kind() != yamlview.Empty {
		return false
	}
	text := r.document.Snapshot.Text()
	start, end := lineStartOf(text, m.Key.Span().Start), r.span.End
	scanLines(text, start, r.span.End, func(atPos int, _, body string, col int) bool {
		_, frag, kOK := recoveryLineKey(body)
		if ctx.Err() == nil && atPos > start && col <= indent && kOK && !frag {
			end = atPos
			return false
		}
		return ctx.Err() == nil
	})
	decoded := M{}
	if yaml.UnmarshalStrict([]byte(text[start:end]), &decoded) != nil || len(decoded) != 1 || ctx.Err() != nil {
		return false
	}
	actual, present := decoded[key]
	if !present {
		return false
	}
	if expected == nil {
		return actual == nil
	}
	a, okA := actual.(string)
	b, okB := expected.(string)
	return okA && okB && a == b
}

func (r referenceRecovery) mappingKeys(ctx context.Context, node yamlview.Node, parentIndent int) (map[string]int, int, bool) {
	members := node.Members()
	if node.Kind() != yamlview.Mapping || strings.HasPrefix(strings.TrimSpace(node.Raw()), "{") || len(members) == 0 {
		return nil, 0, false
	}
	text, start := r.document.Snapshot.Text(), members[0].Key.Span().Start
	lineStart := lineStartOf(text, start)
	indent := start - lineStart
	if strings.Trim(text[lineStart:start], " ") != "" || indent <= parentIndent {
		return nil, indent, false
	}
	keys, okAll := map[string]int{}, true
	scanLines(text, lineStart, r.span.End, func(ls int, line, body string, col int) bool {
		if strings.TrimSpace(body) == "" || strings.HasPrefix(body, "#") {
			return ctx.Err() == nil
		}
		if ctx.Err() != nil || strings.Contains(line[:col], "\t") || (col > parentIndent && col < indent) {
			okAll = false
			return false
		}
		if col <= parentIndent || col > indent {
			return col > indent
		}
		key, frag, kOK := recoveryLineKey(body)
		_, dup := keys[key]
		if !kOK || key == "<<" || (!frag && dup) || (frag && (parentIndent < 0 || slices.ContainsFunc(members, func(m yamlview.Member) bool {
			mk, ok := decodeKey(m.Key.Raw())
			return !ok || strings.HasPrefix(mk, key)
		}))) {
			okAll = false
			return false
		}
		if !frag {
			keys[key] = ls + col
		}
		return true
	})
	return keys, indent, okAll
}

func (r referenceRecovery) identityKnown(ctx context.Context) bool {
	doc := r.document
	keys, indent, kOK := r.mappingKeys(ctx, doc.Root, -1)
	if !kOK || !doc.exact([]string{"apiVersion"}) || !doc.exact([]string{"kind"}) {
		return false
	}
	start, exists := keys["metadata"]
	if !exists {
		return true
	}
	text := doc.Snapshot.Text()
	ls, id := lineStartOf(text, start), M{}
	if yaml.UnmarshalStrict([]byte(text[ls:recoveryBlockEnd(text, ls, r.span.End, indent)]), &id) != nil {
		return false
	}
	meta, ok := id["metadata"].(M)
	if !ok {
		return false
	}
	for _, f := range []string{"name", "namespace"} {
		if v, has := meta[f]; has {
			if _, isStr := v.(string); !isStr {
				return false
			}
		}
	}
	return ctx.Err() == nil
}

func recoveryBlockEnd(text string, start, end, parentIndent int) int {
	out := end
	scanLines(text, start, end, func(atPos int, _, body string, col int) bool {
		if atPos > start && strings.TrimSpace(body) != "" && !strings.HasPrefix(body, "#") && col <= parentIndent {
			out = atPos
			return false
		}
		return true
	})
	return out
}

func recoveryLineKey(line string) (string, bool, bool) {
	quote := byte(0)
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if quote != 0 {
			if quote == '"' && ch == '\\' {
				i++
			} else if ch == quote {
				if quote == '\'' && i+1 < len(line) && line[i+1] == quote {
					i++
				} else {
					quote = 0
				}
			}
		} else if ch == '\'' || ch == '"' {
			quote = ch
		} else if ch == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			line = line[:i]
			break
		} else if ch == ':' && (i+1 == len(line) || strings.ContainsRune(" \t\r", rune(line[i+1]))) {
			var v any
			err := yaml.UnmarshalStrict([]byte(line[:i]), &v)
			k, ok := v.(string)
			return k, false, err == nil && ok && k != ""
		}
	}
	frag := strings.TrimSpace(line)
	return frag, true, quote == 0 && frag != "" && !strings.ContainsFunc(frag, func(r rune) bool { return !isIdentRune(r) })
}

func candidateScalar(doc Document, parts []string) (string, Range, bool) {
	if doc.compact != nil || !doc.exact(parts) || !exactReferencePath(doc.Root, parts) {
		return "", Range{}, false
	}
	node := doc.location(parts)
	val, ok := referenceLiteral(node)
	if !ok {
		return "", Range{}, false
	}
	raw, sp, _ := unquoteSpan(node.Raw(), node.Span())
	if strings.ContainsAny(val, "${}\r\n") || raw != val || sp.Start < 0 || sp.End > len(doc.Snapshot.Text()) || sp.End < sp.Start {
		return "", Range{}, false
	}
	r, ok := spanRange(doc.Snapshot, sp)
	return val, r, ok
}

func ProjectCandidateSelection(documents []Document, uri string, pos Position) (string, Location, bool) {
	for _, doc := range documents {
		if docURI(doc) != uri {
			continue
		}
		var paths [][]string
		if doc.Kind == "Application" {
			paths = [][]string{pathSpecProject}
		} else if doc.Kind == "ApplicationSet" {
			paths = [][]string{{"spec", "template", "spec", "project"}}
			eachGenTemplate(specObj(doc), true, func(i int, k string, _ M) {
				paths = append(paths, []string{"spec", "generators", strconv.Itoa(i), k, "template", "spec", "project"})
			})
		}
		for _, parts := range paths {
			if name, sel, ok := candidateScalar(doc, parts); ok && len(name) <= 253 && projectResourceName.MatchString(name) && pos.Line == sel.Start.Line && pos.Character >= sel.Start.Character && pos.Character <= sel.End.Character {
				return name, Location{uri, sel}, true
			}
		}
	}
	return "", Location{}, false
}

func ProjectCandidateDeclarations(documents []Document, name string, limit int) ([]ProjectCandidate, bool) {
	items, complete := []ProjectCandidate{}, true
	for _, doc := range documents {
		if doc.Kind != "AppProject" || doc.Snapshot.URI() == source.URI("") || metaStr(doc, "name") != name {
			continue
		}
		decl, sel, exact := candidateScalar(doc, pathMetadataName)
		ns, valid := "", true
		if val, exists := object(doc.Value["metadata"])["namespace"]; exists {
			parts := pathMetadataNamespace
			if val == "" && doc.exact(parts) && exactReferencePath(doc.Root, parts) {
				raw := doc.location(parts).Raw()
				valid = raw == `""` || raw == "''"
			} else {
				var ok bool
				ns, _, ok = candidateScalar(doc, parts)
				valid = ok && len(ns) <= 63 && !strings.Contains(ns, ".") && projectResourceName.MatchString(ns)
			}
		}
		if !exact || decl != name || !valid {
			complete = false
			continue
		}
		items = append(items, ProjectCandidate{"AppProject", name, ns, Location{docURI(doc), sel}, Refuse("TARGET_UNKNOWN", "The name matches, but an unknown control-plane namespace does not establish a binding.")})
		if len(items) >= limit {
			break
		}
	}
	return items, complete
}

type helmActionSpan struct {
	span      source.Span
	trimLeft  bool
	trimRight bool
}

func isDisallowedHelmFunc(name string) bool {
	switch name {
	case "toYaml", "mustToYaml",
		"toPrettyJson", "mustToPrettyJson",
		"toToml", "mustToToml",
		"nindent", "indent",
		"tpl", "println",
		"wrap", "wrapWith",
		"fail", "lookup", "call",
		"fromYaml", "fromYamlArray",
		"fromJson", "fromJsonArray", "mustFromJson",
		"fromToml":
		return true
	}
	return false
}

func helmScalarActionAllowed(n *parse.ActionNode) bool {
	return n != nil && helmScalarPipeAllowed(n.Pipe, 0)
}

func helmScalarPipeAllowed(pipe *parse.PipeNode, depth int) bool {
	if pipe == nil || depth > 16 || len(pipe.Decl) != 0 || len(pipe.Cmds) == 0 {
		return false
	}
	for _, cmd := range pipe.Cmds {
		if cmd == nil || len(cmd.Args) == 0 {
			return false
		}
		for _, arg := range cmd.Args {
			if !helmScalarArgAllowed(arg, depth) {
				return false
			}
		}
	}
	return true
}

func helmScalarArgAllowed(arg parse.Node, depth int) bool {
	if depth > 16 || arg == nil {
		return false
	}
	switch a := arg.(type) {
	case *parse.FieldNode:
		return len(a.Ident) == 0 || a.Ident[0] != "Files"
	case *parse.DotNode, *parse.NumberNode, *parse.BoolNode, *parse.NilNode:
		return true
	case *parse.VariableNode:
		return len(a.Ident) > 0 && a.Ident[0] == "$" && (len(a.Ident) == 1 || a.Ident[1] != "Files")
	case *parse.StringNode:
		return !strings.ContainsAny(a.Text, "\r\n")
	case *parse.IdentifierNode:
		return !isDisallowedHelmFunc(a.Ident)
	case *parse.ChainNode:
		return helmScalarArgAllowed(a.Node, depth+1)
	case *parse.PipeNode:
		return helmScalarPipeAllowed(a, depth+1)
	default:
		return false
	}
}

func HelmSourceDocuments(ctx context.Context, s source.Snapshot, target string) []Document {
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	text := s.Text()
	t := parse.New("source")
	t.Mode = parse.SkipFuncCheck | parse.ParseComments
	treeSet := map[string]*parse.Tree{}
	tree, err := t.Parse(text, "{{", "}}", treeSet)
	if err != nil || len(treeSet) != 1 {
		return nil
	}
	actionCount := 0
	for _, node := range tree.Root.Nodes {
		switch n := node.(type) {
		case *parse.TextNode:
		case *parse.ActionNode:
			if !helmScalarActionAllowed(n) {
				return nil
			}
			actionCount++
		default:
			return nil
		}
	}
	masked, actions := []byte(text), make([]helmActionSpan, 0, actionCount)
	for cursor := 0; cursor < len(text); {
		rel := strings.Index(text[cursor:], "{{")
		if rel < 0 {
			break
		}
		start, quote, end := cursor+rel, byte(0), -1
		for i := start + 2; i < len(text) && end < 0; i++ {
			ch := text[i]
			if ch == '\n' || ch == '\r' {
				return nil
			}
			if quote != 0 {
				if ch == '\\' && quote != '`' {
					i++
				} else if ch == quote {
					quote = 0
				}
			} else if ch == '"' || ch == '\'' || ch == '`' {
				quote = ch
			} else if ch == '}' && i+1 < len(text) && text[i+1] == '}' {
				end = i + 2
			}
		}
		if end < 0 {
			return nil
		}
		ls := lineStartOf(text, start)
		if isSpacesOrTabs(text[ls:start]) {
			return nil
		}
		trimLeft := start+3 < end-2 && text[start+2] == '-' && (text[start+3] == ' ' || text[start+3] == '\t')
		trimRight := end-4 >= start+2 && text[end-3] == '-' && (text[end-4] == ' ' || text[end-4] == '\t')
		copy(masked[start:end], bytes.Repeat([]byte{'x'}, end-start))
		actions, cursor = append(actions, helmActionSpan{
			span:      source.Span{Start: start, End: end},
			trimLeft:  trimLeft,
			trimRight: trimRight,
		}), end
	}
	if len(actions) != actionCount {
		return nil
	}
	projSnap, err := source.New(s.URI(), s.Revision(), string(masked))
	if err != nil {
		return nil
	}
	view, err := parseView(ctx, projSnap, "helm")
	if err != nil || len(view.Issues()) != 0 {
		return nil
	}
	out, matchedActions := []Document{}, 0
	for _, syntax := range view.Documents() {
		if ctx != nil && ctx.Err() != nil {
			return nil
		}
		val, err := projectValues(ctx, projSnap, syntax)
		if err != nil {
			return nil
		}
		doc := Document{Snapshot: s, Root: syntax.Root(), Value: object(val.Value), Origin: val.Origin, Target: target, UnknownPaths: map[string]bool{}}
		for _, act := range actions {
			sp := act.span
			if sp.Start >= syntax.Span().Start && sp.Start < syntax.Span().End {
				matchedActions++
				parts, node, key, ok := at(syntax.Root(), sp.Start, nil)
				if !ok || len(parts) == 0 || key || node.Kind() != yamlview.Scalar || sp.End > node.Span().End || !doc.exact(parts) {
					return nil
				}
				nSpan := node.Span()
				if strings.ContainsAny(text[nSpan.Start:nSpan.End], "\r\n") {
					return nil
				}
				if act.trimLeft && isSpacesOrTabs(text[nSpan.Start:sp.Start]) {
					return nil
				}
				if act.trimRight && isSpacesOrTabs(text[sp.End:nSpan.End]) {
					return nil
				}
				switch p := valueAt(doc.Value, parts[:len(parts)-1]).(type) {
				case M:
					p[parts[len(parts)-1]] = nil
				case []any:
					i, err := strconv.Atoi(parts[len(parts)-1])
					if err != nil || i < 0 || i >= len(p) {
						return nil
					}
					p[i] = nil
				default:
					return nil
				}
				doc.UnknownPaths[strings.Join(parts, "/")] = true
			}
		}
		doc.Kind = literal(doc.Value["kind"])
		if isOwned(literal(doc.Value["apiVersion"]), doc.Kind) {
			out = append(out, doc)
		}
	}
	if matchedActions != len(actions) {
		return nil
	}
	return out
}

func HelmSourceOwned(ctx context.Context, s source.Snapshot) bool {
	tree, err := parseGoTemplate("ownership", s.Text())
	if err != nil {
		return false
	}
	var owned func(parse.Node) bool
	owned = func(node parse.Node) bool {
		if ctx.Err() != nil || node == nil {
			return false
		}
		switch n := node.(type) {
		case *parse.ListNode:
			return n != nil && slices.ContainsFunc(n.Nodes, owned)
		case *parse.IfNode:
			return owned(n.List) || owned(n.ElseList)
		case *parse.RangeNode:
			return owned(n.List) || owned(n.ElseList)
		case *parse.WithNode:
			return owned(n.List) || owned(n.ElseList)
		case *parse.TextNode:
			text := string(n.Text)
			end := strings.LastIndexByte(text, '\n')
			if end < 0 || (n.Pos != 0 && !strings.HasPrefix(text, "\n") && !strings.HasPrefix(text, "\r\n")) {
				return false
			}
			part, e1 := source.New(s.URI(), s.Revision(), text[:end+1])
			view, e2 := parseView(ctx, part, "helm")
			return e1 == nil && e2 == nil && slices.ContainsFunc(view.Documents(), func(doc yamlview.Document) bool {
				fields, counts := map[string]string{}, map[string]int{}
				for _, m := range doc.Root().Members() {
					if key, ok := decodeKey(m.Key.Raw()); ok && (key == "apiVersion" || key == "kind") {
						counts[key]++
						if v, vOK := decodeKey(m.Value.Raw()); m.Value.Kind() == yamlview.Scalar && vOK {
							fields[key] = v
						}
					}
				}
				return counts["apiVersion"] == 1 && counts["kind"] == 1 && isOwned(fields["apiVersion"], fields["kind"])
			})
		}
		return false
	}
	return owned(tree.Root)
}

func projectionReferenceLimit(documents []Document, uri string) *Refusal {
	for _, doc := range documents {
		if doc.Kind == "ApplicationSet" && (uri == "" || docURI(doc) == uri) {
			if _, ds := appSetVariants(doc); slices.ContainsFunc(ds, func(d Diagnostic) bool { return d.Severity == 1 }) {
				return Refuse("REFERENCE_COVERAGE_UNKNOWN", "ApplicationSet projection errors prevent a complete reference count")
			}
		}
	}
	return nil
}
