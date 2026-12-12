package analysis

import (
	"cmp"
	"crypto/sha256"
	"hash"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

func ProjectKey(ns, n string) index.Key {
	return index.Key("project:" + strconv.Itoa(len(ns)) + ":" + ns + n)
}

func (doc Document) compactLocation(parts []string) (loc compactLocation, ok bool) {
	if doc.compact == nil {
		return loc, false
	}
	for p := strings.Join(parts, "/"); ; p = p[:strings.LastIndexByte(p, '/')] {
		if loc, ok = doc.compact.locations[p]; ok || !strings.Contains(p, "/") {
			if !ok {
				loc = doc.compact.locations[""]
			}
			return loc, true
		}
	}
}

func (doc Document) rangeAt(parts []string) Range {
	if loc, ok := doc.compactLocation(parts); ok {
		return loc.position
	}
	return nodeRange(doc, doc.location(parts))
}

func (doc Document) compactVariants() ([]Document, []Diagnostic, bool) {
	if doc.compact == nil || doc.Kind != "ApplicationSet" {
		return nil, nil, false
	}
	return doc.compact.variants, doc.compact.templateDiagnostics, true
}

func Summarize(documents []Document, controlPlaneNamespace string) Summary {
	out, digest, deps, uses, repos := Summary{Bytes: 128}, sha256.New(), map[index.Key]bool{}, map[index.Reference]bool{}, map[RepositoryReference]bool{}
	hw := digestWriter{h: digest}
	hw.writeString(controlPlaneNamespace)
	hw.writeInt(len(documents))
	for i, orig := range documents {
		doc := detachDocument(orig)
		out.Documents, out.Bytes = append(out.Documents, doc), out.Bytes+documentSummaryBytes(doc)
		writeDocumentMeaningFast(digest, doc)
		if name, ns := metaStr(doc, "name"), metaStr(doc, "namespace"); name != "" {
			sel, _ := doc.compactLocation(pathMetadataName)
			root, _ := doc.compactLocation(nil)
			key := index.Key("resource:" + itoaFast(len(doc.Kind)) + ":" + doc.Kind + string(ProjectKey(ns, name)))
			if doc.Kind == "AppProject" {
				key = ProjectKey(ns, name)
			}
			sym := index.Symbol{ID: index.SymbolID("document:" + itoaFast(i)), Key: key, Name: name, Kind: doc.Kind, Span: root.span, Selection: sel.span}
			out.Facts.Symbols = append(out.Facts.Symbols, sym)
			if doc.Kind == "AppProject" && ns != "" {
				out.Facts.Symbols = append(out.Facts.Symbols, index.Symbol{ID: sym.ID + ":any-namespace", Key: ProjectKey("", name), Name: name, Kind: doc.Kind, Span: root.span, Selection: sel.span})
			}
		}
		effective := []Document{doc}
		if doc.Kind == "ApplicationSet" {
			effective, _, _ = doc.compactVariants()
		}
		var prevCompact *compactDocument
		for _, app := range effective {
			if app.Kind != "Application" {
				continue
			}
			if app.compact != nil && app.compact == prevCompact {
				continue
			}
			prevCompact = app.compact
			spec := specObj(app)
			if project := literal(spec["project"]); project != "" {
				key := ProjectKey(controlPlaneNamespace, project)
				loc, _ := app.compactLocation(pathSpecProject)
				if loc.kind == "exact" {
					uses[index.Reference{Target: key, Span: loc.span}] = true
				} else {
					deps[key] = true
				}
			}
			for j, v := range effectiveSources(spec) {
				if ref, ok := staticRepositoryReference(app, object(v), effectiveSourcePath(spec, j)); ok {
					repos[ref] = true
				}
			}
		}
	}
	for u := range uses {
		out.Facts.References = append(out.Facts.References, u)
		delete(deps, u.Target)
	}
	slices.SortFunc(out.Facts.References, func(a, b index.Reference) int {
		return cmp.Or(cmp.Compare(a.Target, b.Target), cmp.Compare(a.Span.Start, b.Span.Start), cmp.Compare(a.Span.End, b.Span.End))
	})
	out.Facts.Dependencies, out.Repositories = slices.Sorted(maps.Keys(deps)), slices.Collect(maps.Keys(repos))
	slices.SortFunc(out.Repositories, func(a, b RepositoryReference) int {
		return cmp.Or(cmp.Compare(a.RepoURL, b.RepoURL), cmp.Compare(a.TargetRevision, b.TargetRevision), cmp.Compare(a.Path, b.Path))
	})
	digest.Sum(out.Facts.SemanticDigest[:0])
	for _, s := range out.Facts.Symbols {
		out.Bytes += 192 + len(s.ID) + len(s.Key) + len(s.Name) + len(s.Kind)
	}
	for _, u := range out.Facts.References {
		out.Bytes += 64 + len(u.Target)
	}
	for _, k := range out.Facts.Dependencies {
		out.Bytes += 32 + len(k)
	}
	for _, r := range out.Repositories {
		out.Bytes += 96 + len(r.RepoURL) + len(r.TargetRevision) + len(r.Path)
	}
	return out
}

func detachDocument(orig Document) Document {
	if orig.compact != nil {
		return orig
	}
	snap, _ := source.New(source.URI(strings.Clone(docURI(orig))), orig.Snapshot.Revision(), "")
	doc := Document{
		Snapshot: snap,
		Kind:     internKindString(orig.Kind),
		Target:   strings.Clone(orig.Target),
		Value:    summaryFields(orig.Value, "apiVersion", "kind"),
		compact:  &compactDocument{locations: make(map[string]compactLocation, 12)},
	}
	if meta := object(orig.Value["metadata"]); meta != nil {
		doc.Value["metadata"] = summaryFields(meta, "name", "namespace")
	}
	if len(orig.UnknownPaths) > 0 {
		doc.UnknownPaths = make(map[string]bool, len(orig.UnknownPaths))
		for p, u := range orig.UnknownPaths {
			doc.UnknownPaths[strings.Clone(p)] = u
		}
	}
	rememberKey := func(key string, parts []string) {
		o := orig.origin(parts)
		sp := o.Node.Span()
		r, _ := spanRange(orig.Snapshot, sp)
		exactScalar := false
		if o.Kind == "exact" && o.Node.Kind() == yamlview.Scalar && !o.Node.Damaged() && !strings.ContainsAny(o.Node.Raw(), "\r\n") {
			if val := literal(valueAt(orig.Value, parts)); val != "" {
				if decoded, ok := decodeKey(o.Node.Raw()); ok && decoded == val {
					exactScalar = true
				}
			}
		}
		doc.compact.locations[key] = compactLocation{sp, r, internOriginKind(o.Kind), exactScalar}
	}
	rememberKey("", nil)
	rememberKey("metadata/name", pathMetadataName)
	rememberKey("metadata/namespace", pathMetadataNamespace)
	spec := specObj(orig)
	switch orig.Kind {
	case "AppProject":
		if spec != nil {
			policy := M{}
			if sr, ok1 := spec["sourceRepos"].([]any); ok1 {
				outSR := make([]any, len(sr))
				for i, x := range sr {
					outSR[i] = summaryScalar(x)
				}
				policy["sourceRepos"] = outSR
			}
			if xs, ok := spec["destinations"].([]any); ok {
				outDest := make([]any, len(xs))
				for i, e := range xs {
					if m := object(e); m != nil {
						outDest[i] = summaryFields(m, "name", "server", "namespace")
					}
				}
				policy["destinations"] = outDest
			}
			doc.Value["spec"] = policy
		} else if rawSpec, present := orig.Value["spec"]; present {
			doc.Value["spec"] = summaryScalar(rawSpec)
		}
	case "Application":
		var val M
		if spec != nil {
			val = summaryFields(spec, "project")
			if dest := object(spec["destination"]); dest != nil {
				val["destination"] = summaryFields(dest, "name", "server", "namespace")
			}
			if raw, ok1 := spec["source"]; ok1 {
				val["source"] = compactSource(raw)
			}
			if xs, ok2 := spec["sources"].([]any); ok2 {
				outSrc := make([]any, len(xs))
				for i, x := range xs {
					outSrc[i] = compactSource(x)
				}
				val["sources"] = outSrc
			}
			doc.Value["spec"] = val
		} else if rawSpec, present := orig.Value["spec"]; present {
			doc.Value["spec"] = summaryScalar(rawSpec)
		}
		rememberKey("spec", pathSpec)
		rememberKey("spec/project", pathSpecProject)
		rememberKey("spec/destination", pathSpecDestination)
		rememberKey("spec/source", pathSpecSource)
		for i, raw := range effectiveSources(val) {
			parts := effectiveSourcePath(val, i)
			baseKey := strings.Join(parts, "/")
			rememberKey(baseKey, parts)
			rememberKey(baseKey+"/ref", appendPath(parts, "ref"))
			rememberKey(baseKey+"/path", appendPath(parts, "path"))
			if helm := object(object(raw)["helm"]); helm != nil {
				for _, f := range helmValuePaths(helm) {
					full := appendPath(parts, append([]string{"helm"}, f.path...)...)
					rememberKey(strings.Join(full, "/"), full)
				}
			}
		}
	case "ApplicationSet":
		variants, ds, isBase := appSetVariantsTagged(orig)
		detached := make([]Document, len(variants))
		var baseDetached Document
		hasBaseDetached := false
		for i, v := range variants {
			if len(isBase) > i && isBase[i] {
				if !hasBaseDetached {
					baseDetached = detachDocument(v)
					hasBaseDetached = true
				}
				detached[i] = baseDetached
				continue
			}
			detached[i] = detachDocument(v)
		}
		doc.compact.variants = detached
		clonedDS := make([]Diagnostic, len(ds))
		for i, d := range ds {
			d.URI, d.TargetID, d.Code, d.Source, d.Message = strings.Clone(d.URI), strings.Clone(d.TargetID), strings.Clone(d.Code), strings.Clone(d.Source), strings.Clone(d.Message)
			clonedDS[i] = d
		}
		doc.compact.templateDiagnostics = clonedDS
	}
	return doc
}

func compactSource(value any) any {
	src := object(value)
	if src == nil {
		return summaryScalar(value)
	}
	out := summaryFields(src, "repoURL", "targetRevision", "path", "chart", "ref", "helm", "kustomize", "ksonnet", "directory", "plugin")
	if helm := object(src["helm"]); helm != nil {
		val := M{}
		if vf, ok1 := helm["valueFiles"].([]any); ok1 {
			outVF := make([]any, len(vf))
			for i, x := range vf {
				outVF[i] = summaryScalar(x)
			}
			val["valueFiles"] = outVF
		}
		if fp, ok2 := helm["fileParameters"].([]any); ok2 {
			outFP := make([]any, len(fp))
			for i, f := range fp {
				outFP[i] = summaryFields(object(f), "path")
			}
			val["fileParameters"] = outFP
		}
		out["helm"] = val
	}
	return out
}

func summaryFields(v M, names ...string) M {
	out := make(M, len(names))
	for _, n := range names {
		if x, ok := v[n]; ok {
			out[n] = summaryScalar(x)
		}
	}
	return out
}

func summaryScalar(v any) any {
	if s, ok := v.(string); ok {
		return strings.Clone(s)
	}
	if v == nil {
		return nil
	}
	return true
}

func writeDocumentMeaning(digest hash.Hash, doc Document) {
	writeDocumentMeaningFast(digest, doc)
}

func documentSummaryBytes(doc Document) int {
	n := 768 + len(doc.Snapshot.URI()) + len(doc.Kind) + len(doc.Target) + summaryValueBytes(doc.Value)
	for p := range doc.UnknownPaths {
		n += 64 + len(p)
	}
	for p, loc := range doc.compact.locations {
		n += 128 + len(p) + len(loc.kind)
	}
	for _, v := range doc.compact.variants {
		n += documentSummaryBytes(v)
	}
	for _, d := range doc.compact.templateDiagnostics {
		n += 192 + len(d.URI) + len(d.TargetID) + len(d.Code) + len(d.Source) + len(d.Message)
	}
	return n
}

func summaryValueBytes(v any) (n int) {
	switch x := v.(type) {
	case M:
		n = 64
		for k, c := range x {
			n += 96 + len(k) + summaryValueBytes(c)
		}
	case []any:
		n = 32 + len(x)*24
		for _, c := range x {
			n += summaryValueBytes(c)
		}
	case string:
		return 16 + len(x)
	default:
		return 16
	}
	return n
}
