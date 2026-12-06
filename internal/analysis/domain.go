package analysis

import (
	"cmp"
	"context"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"text/template/parse"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func sourceRefsActive(t string, n int) bool { return n > 1 || n == 1 && assets.SingleSourceRefs(t) }

func isDynamicTemplate(v string, g bool) bool {
	i := strings.Index(v, "{{")
	if i < 0 {
		return false
	}
	if g {
		return true
	}
	for {
		rest := v[i+2:]
		nl := strings.IndexByte(rest, '\n')
		end := strings.Index(rest, "}}")
		if end >= 0 && (nl < 0 || end < nl) {
			return true
		}
		if nl < 0 {
			return false
		}
		next := strings.Index(rest[nl+1:], "{{")
		if next < 0 {
			return false
		}
		i = i + 2 + nl + 1 + next
	}
}

func parseGoTemplate(name, text string) (*parse.Tree, error) {
	t := parse.New(name)
	t.Mode = parse.SkipFuncCheck
	_, err := t.Parse(text, "{{", "}}", map[string]*parse.Tree{})
	return t, err
}

func diagnostic(doc Document, parts []string, code string, sev int, msg string) Diagnostic {
	return Diagnostic{
		URI:      docURI(doc),
		Range:    doc.rangeAt(parts),
		Code:     code,
		Source:   "argocd-ls",
		Severity: sev,
		Message:  doc.locationMessage(parts, msg),
	}
}

func eachGenTemplate(spec M, sorted bool, fn func(i int, kind string, tpl M)) {
	for i, gen := range objectSlice(spec["generators"]) {
		m := object(gen)
		if !sorted {
			for k, v := range m {
				if k != "selector" {
					fn(i, k, object(object(v)["template"]))
				}
			}
			continue
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if k != "selector" {
				fn(i, k, object(object(m[k])["template"]))
			}
		}
	}
}

func helmValuePaths(helm M) (out []helmValuePath) {
	for i, v := range objectSlice(helm["valueFiles"]) {
		out = append(out, helmValuePath{v, []string{"valueFiles", strconv.Itoa(i)}})
	}
	for i, v := range objectSlice(helm["fileParameters"]) {
		out = append(out, helmValuePath{object(v)["path"], []string{"fileParameters", strconv.Itoa(i), "path"}})
	}
	return out
}

func effectiveSources(spec M) []any {
	if s := objectSlice(spec["sources"]); len(s) > 0 {
		return s
	}
	if one := object(spec["source"]); one != nil {
		return []any{one}
	}
	return nil
}

func effectiveSourcePath(spec M, i int) []string {
	if len(objectSlice(spec["sources"])) > 0 {
		return []string{"spec", "sources", itoaFast(i)}
	}
	return pathSpecSource
}

func normalizedRepository(repo string) string {
	repo = strings.ToLower(strings.TrimSpace(repo))
	if strings.IndexByte(repo, '@') >= 0 && !strings.HasPrefix(repo, "ssh://") && sshRepository.MatchString(repo) {
		repo = "ssh://" + strings.Replace(repo, ":", "/", 1)
	}
	p, err := url.Parse(strings.TrimSuffix(repo, ".git"))
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(p.String(), "ssh://")
}

func Domain(documents []Document, options DomainOptions) []Diagnostic {
	ctx := cmp.Or(options.Context, context.Background())
	defer wt.Measure(ctx, "domainPasses", "domainNs")()
	projects, projCount := map[string][]Document{}, 0
	for _, doc := range documents {
		if ctx.Err() != nil {
			return []Diagnostic{}
		}
		wt.Add(ctx, "domainResources", 1)
		if doc.Kind == "AppProject" {
			projCount++
			if options.ControlPlaneNamespace == "" || metaStr(doc, "namespace") == options.ControlPlaneNamespace {
				n := metaStr(doc, "name")
				projects[n] = append(projects[n], doc)
			}
		}
	}
	return domainWithProjects(ctx, documents, projects, projCount, options)
}

func domainWithProjects(ctx context.Context, documents []Document, projects map[string][]Document, projCount int, options DomainOptions) []Diagnostic {
	diags := []Diagnostic{}
	for _, doc := range documents {
		if ctx.Err() != nil {
			return diags
		}
		if doc.Kind == "ApplicationSet" {
			variants, tplDiags, isBase := appSetVariantsTagged(doc)
			diags = append(diags, tplDiags...)
			if wt.From(ctx) != nil {
				wt.Add(ctx, "domainPasses", 1)
				wt.Add(ctx, "domainResources", int64(len(variants)+projCount))
			}
			var baseDiags []Diagnostic
			hasBaseDiags := false
			for idx, v := range variants {
				if ctx.Err() != nil {
					return diags
				}
				if len(isBase) > idx && isBase[idx] {
					if !hasBaseDiags {
						baseDiags = domainApplication(ctx, v, projects, options)
						for j := range baseDiags {
							baseDiags[j].Message = baseDiags[j].Code + ": " + baseDiags[j].Message
							baseDiags[j].Code = "CD_APPSET_STATIC_FIELD"
						}
						hasBaseDiags = true
					}
					diags = append(diags, baseDiags...)
					continue
				}
				for _, d := range domainApplication(ctx, v, projects, options) {
					d.Message, d.Code = d.Code+": "+d.Message, "CD_APPSET_STATIC_FIELD"
					diags = append(diags, d)
				}
			}
		} else if doc.Kind == "Application" {
			diags = append(diags, domainApplication(ctx, doc, projects, options)...)
		}
	}
	return diags
}

func domainApplication(ctx context.Context, doc Document, projects map[string][]Document, options DomainOptions) []Diagnostic {
	if doc.Kind != "Application" {
		return nil
	}
	var diags []Diagnostic
	spec := specObj(doc)
	emit := func(p []string, code string, sev int, msg string) {
		diags = append(diags, diagnostic(doc, p, code, sev, msg))
	}
	if project := literal(spec["project"]); project != "" && options.Complete {
		cands := projects[project]
		switch {
		case options.ControlPlaneNamespace == "":
			emit(pathSpecProject, "CD_PROJECT_NAMESPACE_UNBOUND", 3, "Local project candidates are available for navigation; project policy and reverse references require an explicit controlPlaneNamespace in .argocd-ls.yaml")
		case len(cands) > 1:
			emit(pathSpecProject, "CD_PROJECT_AMBIGUOUS", 2, "Multiple AppProject declarations with this name exist in the configured control-plane namespace. Resolve duplicate declarations within this scope before project policy or reverse references can be established.")
		case len(cands) == 0:
			sev := 3
			if options.ReferencePolicy == "closed" {
				sev = 1
			}
			emit(pathSpecProject, "CD_PROJECT_UNRESOLVED", sev, "Project is not resolved in this local control-plane scope")
		default:
			diags = append(diags, projectPolicy(doc, cands[0])...)
		}
	}
	dest := object(spec["destination"])
	if literal(dest["name"]) != "" && literal(dest["server"]) != "" {
		emit(pathSpecDestination, "CD_DESTINATION_CONFLICT", 1, "destination.name and destination.server cannot both identify the target")
	}
	sources, hasSources := spec["sources"].([]any)
	_, hasSrc := spec["source"]
	if hasSources && len(sources) > 0 && hasSrc {
		emit(pathSpecSource, "CD_SOURCE_IGNORED", 2, "source is ignored when nonempty sources is supplied")
	}
	srcListCount := len(sources)
	if (!hasSources || len(sources) == 0) && object(spec["source"]) != nil {
		sources = []any{object(spec["source"])}
	}
	var refs map[string]int
	unknownRef := false
	for p := range doc.UnknownPaths {
		if strings.HasPrefix(p, "spec/sources/") && strings.HasSuffix(p, "/ref") {
			unknownRef = true
			break
		}
	}
	for _, v := range sources {
		if r := literal(object(v)["ref"]); r != "" {
			if refs == nil {
				refs = make(map[string]int, len(sources))
			}
			refs[r]++
		}
	}
	for i, v := range sources {
		if ctx.Err() != nil {
			return diags
		}
		src, parts := object(v), effectiveSourcePath(spec, i)
		if options.Complete {
			if lr, known := staticRepositoryReference(doc, src, parts); known {
				cleaned := path.Clean(lr.Path)
				if cleaned != ".." && !strings.HasPrefix(cleaned, "../") && !strings.HasPrefix(cleaned, "/") {
					if exists, checked := options.LocalPaths[lr.RepoURL+"\x00"+lr.TargetRevision][cleaned]; checked && !exists {
						emit(appendPath(parts, "path"), "CD_LOCAL_PATH_MISSING", 2, "Path is absent from the explicitly mapped local repository")
					}
				}
			}
		}
		if ref := literal(src["ref"]); ref != "" {
			if refs[ref] > 1 {
				emit(appendPath(parts, "ref"), "CD_SOURCE_REF_DUPLICATE", 1, "Source ref is duplicated within this Application")
			}
			if sourceRefsActive(doc.Target, srcListCount) && (literal(src["chart"]) != "" || !sourceRefName.MatchString(ref)) {
				emit(appendPath(parts, "ref"), "CD_VALUES_REF_INVALID", 1, "Source ref cannot contain a path or be combined with chart")
			}
		}
		if wt.B2i(src["helm"] != nil)+wt.B2i(src["kustomize"] != nil)+wt.B2i(src["ksonnet"] != nil)+wt.B2i(src["directory"] != nil)+wt.B2i(src["plugin"] != nil) > 1 {
			emit(parts, "CD_SOURCE_OPTIONS_CONFLICT", 1, "Only one source generation option may be selected")
		}
		if hasSources && srcListCount > 0 {
			if helm := object(src["helm"]); helm != nil {
				for _, vf := range helmValuePaths(helm) {
					if file := literal(vf.value); file != "" && strings.HasPrefix(file, "$") {
						field := appendPath(parts, append([]string{"helm"}, vf.path...)...)
						key, _, _ := strings.Cut(file[1:], "/")
						soleErr := len(sources) == 1 && refs[key] > 0 && !assets.SingleSourceRefs(doc.Target)
						if soleErr {
							emit(field, "CD_VERSION_FEATURE", 1, "This target cannot resolve a ref from a sole sources entry; support starts in Argo CD 3.5")
						} else if refs[key] == 0 && !unknownRef {
							emit(field, "CD_VALUES_REF_MISSING", 1, "Values path references an undeclared source ref")
						}
					}
				}
			}
		}
	}
	return diags
}

func projectPolicy(app, project Document) []Diagnostic {
	policy, spec, out := specObj(project), specObj(app), []Diagnostic{}
	sourceRepos := objectSlice(policy["sourceRepos"])
	for _, v := range effectiveSources(spec) {
		if repo := literal(object(v)["repoURL"]); repo != "" {
			match, known := false, true
			normRepo, normReady := "", false
			for _, a := range sourceRepos {
				s := literal(a)
				if !match {
					if s == "*" {
						match = true
					} else {
						if !normReady {
							normRepo, normReady = normalizedRepository(repo), true
						}
						if normalizedRepository(s) == normRepo {
							match = true
						}
					}
				}
				if known {
					known = s != "" && !strings.HasPrefix(s, "!") && (s == "*" || !strings.ContainsAny(s, "*?[]{}\\"))
				}
			}
			if known && !match {
				out = append(out, diagnostic(app, pathSpec, "CD_PROJECT_POLICY_CONTRADICTION", 2, "Static repository URL is absent from the local Project allow list"))
				break
			}
		}
	}
	dest := object(spec["destination"])
	if server, ns := literal(dest["server"]), literal(dest["namespace"]); server != "" && ns != "" {
		allowed, known := false, true
		for _, e := range objectSlice(policy["destinations"]) {
			item := object(e)
			s, n := literal(item["server"]), literal(item["namespace"])
			if known {
				known = literal(item["name"]) == "" && s != "" && n != "" && (s == "*" || !strings.ContainsAny(s, "*?[]{}!\\")) && (n == "*" || !strings.ContainsAny(n, "*?[]{}!\\"))
			}
			if !allowed && (s == "*" || s == server) && (n == "*" || n == ns) {
				allowed = true
			}
		}
		if known && !allowed {
			out = append(out, diagnostic(app, pathSpecDestination, "CD_PROJECT_POLICY_CONTRADICTION", 2, "Static destination is absent from the local Project allow list"))
		}
	}
	return out
}

func RepositoryReferences(ctx context.Context, snapshot source.Snapshot, value M) ([]RepositoryReference, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if literal(value["apiVersion"]) != argoAPIVersion {
		return nil, nil
	}
	doc := Document{Snapshot: snapshot, Value: value, Kind: literal(value["kind"])}
	docs := []Document{doc}
	if doc.Kind == "ApplicationSet" {
		if _, err := applicationSetExpansion(ctx, value, maxProjectionNodes, maxApplicationSetExpansionBytes); err != nil {
			return nil, err
		}
		docs, _ = appSetVariants(doc)
	}
	refs := []RepositoryReference{}
	for _, eff := range docs {
		if err := ctx.Err(); err != nil {
			return refs, err
		}
		if eff.Kind == "Application" {
			spec := specObj(eff)
			for i, v := range effectiveSources(spec) {
				if ref, ok := staticRepositoryReference(eff, object(v), effectiveSourcePath(spec, i)); ok {
					refs = append(refs, ref)
				}
			}
		}
	}
	return refs, ctx.Err()
}

func staticRepositoryReference(doc Document, src M, parts []string) (RepositoryReference, bool) {
	if len(doc.UnknownPaths) > 0 {
		prefix := ""
		for _, field := range [3]string{"repoURL", "targetRevision", "path"} {
			if v, present := src[field]; present && v == nil {
				if prefix == "" {
					prefix = strings.Join(parts, "/") + "/"
				}
				fp := prefix + field
				for u := range doc.UnknownPaths {
					if fp == u || (len(fp) > len(u) && fp[len(u)] == '/' && strings.HasPrefix(fp, u)) {
						return RepositoryReference{}, false
					}
				}
			}
		}
	}
	ref := RepositoryReference{literal(src["repoURL"]), literal(src["targetRevision"]), literal(src["path"])}
	return ref, ref.RepoURL != "" && ref.Path != "" && !strings.Contains(ref.Path, "{{") && !strings.Contains(ref.RepoURL, "{{") && !strings.Contains(ref.TargetRevision, "{{")
}
