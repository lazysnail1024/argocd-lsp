package analysis

import (
	"context"
	"maps"
	"strconv"
	"strings"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemavalidate"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

func (a *Analyzer) SetSchemaCache(cache *SchemaCache) { a.cache = cache }
func (a *Analyzer) ProjectionNodes() int              { return a.projectionNodes }
func (a *Analyzer) BeginFile() {
	a.projectionNodes, a.projections, a.appSetBytes, a.appSetProjections = 0, nil, 0, nil
}

func (a *Analyzer) ReuseProjections(documents []Document) bool {
	var pending map[*valueOrigin]int
	var expansions map[applicationSetIdentity]applicationSetCost
	for _, doc := range documents {
		gn := doc.ProjectionNodes - doc.appSetExpansion.nodes
		if gn < 0 || doc.appSetExpansion.nodes < 0 || doc.appSetExpansion.bytes < 0 {
			return false
		}
		if doc.Origin != nil && !a.projections[doc.Origin] {
			if pending == nil {
				pending = make(map[*valueOrigin]int, len(documents))
			}
			pending[doc.Origin] = gn
		}
		if doc.appSetExpansion.nodes != 0 || doc.appSetExpansion.bytes != 0 {
			id := applicationSetIdentity{doc.Snapshot.URI(), doc.Snapshot.Revision(), doc.Root.Span()}
			if _, seen := a.appSetProjections[id]; !seen {
				if expansions == nil {
					expansions = make(map[applicationSetIdentity]applicationSetCost, 4)
				}
				expansions[id] = doc.appSetExpansion
			}
		}
	}
	total, nBytes := a.projectionNodes, a.appSetBytes
	for _, n := range pending {
		if n > maxProjectionNodes-total {
			return false
		}
		total += n
	}
	for _, c := range expansions {
		if c.nodes > maxProjectionNodes-total || c.bytes > maxApplicationSetExpansionBytes-nBytes {
			return false
		}
		total, nBytes = total+c.nodes, nBytes+c.bytes
	}
	if len(pending) > 0 {
		if a.projections == nil {
			a.projections = make(map[*valueOrigin]bool, len(pending))
		}
		for o := range pending {
			a.projections[o] = true
		}
	}
	if len(expansions) > 0 {
		if a.appSetProjections == nil {
			a.appSetProjections = make(map[applicationSetIdentity]applicationSetCost, len(expansions))
		}
		maps.Copy(a.appSetProjections, expansions)
	}
	a.projectionNodes, a.appSetBytes = total, nBytes
	return true
}

func (a *Analyzer) ReuseSchemas(documents []Document) {
	if a.schemas == nil {
		a.schemas = map[string]preparedSchema{}
	}
	for _, d := range documents {
		if d.compact == nil {
			m := d.meta
			if m == nil {
				m = &lazySchemaMeta{}
			}
			a.schemas[d.Target+"/"+d.Kind] = preparedSchema{d.SchemaData, d.CompiledSchema, m}
		}
	}
}

func (a *Analyzer) loadSchema(ctx context.Context, target, api, rk string) (preparedSchema, error) {
	key := target + "/" + rk
	if prepared, ok := a.schemas[key]; ok {
		wt.Add(ctx, "schemaReuseHits", 1)
		return prepared, nil
	}
	if a.schemas == nil {
		a.schemas = map[string]preparedSchema{}
	}
	var prepared preparedSchema
	var err error
	if a.cache != nil {
		prepared, err = a.cache.get(ctx, target, api, rk)
	} else {
		prepared, err = loadAndCompileSchema(ctx, target, api, rk)
	}
	if err != nil {
		return preparedSchema{}, err
	}
	a.schemas[key] = prepared
	return prepared, nil
}

func ParseFile(ctx context.Context, s source.Snapshot) (ParsedFile, error) {
	v, err := parseView(ctx, s, "source")
	return ParsedFile{s, v}, err
}

func (a *Analyzer) Analyze(ctx context.Context, s source.Snapshot, target string) (Result, error) {
	parsed, err := ParseFile(ctx, s)
	if err != nil {
		return Result{Diagnostics: []Diagnostic{}}, err
	}
	return a.AnalyzeParsed(ctx, parsed, target)
}

func (a *Analyzer) AnalyzeParsed(ctx context.Context, parsed ParsedFile, target string) (Result, error) {
	s, view := parsed.snapshot, parsed.view
	result := Result{Diagnostics: []Diagnostic{}, Incomplete: len(view.Issues()) > 0}
	emit := func(node yamlview.Node, code, msg string) {
		if r, ok := spanRange(s, node.Span()); ok {
			result.Diagnostics = append(result.Diagnostics, Diagnostic{
				URI:      string(s.URI()),
				Range:    r,
				Code:     code,
				Source:   "argocd-ls",
				Severity: 1,
				Message:  msg,
			})
		}
	}
	for _, doc := range view.Documents() {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		raw, err := s.Slice(doc.Span())
		if err != nil {
			return result, err
		}
		root, api, rk := doc.Root(), "", ""
		if !strings.Contains(raw, "!") {
			api, rk = ownershipHints(root)
		}
		hintOwned, foreign := isOwned(api, rk), (api != "" && api != argoAPIVersion) || (rk != "" && !isOwnedKind(rk))
		if !foreign && !doc.Complete() {
			result.Incomplete = true
		}
		if foreign || !doc.Complete() {
			continue
		}
		projected, pErr := projectValuesWithin(ctx, s, doc, maxProjectionNodes-a.projectionNodes)
		if pErr != nil {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			result.Incomplete = result.Incomplete || hintOwned || projected.Owned || !projected.IdentityKnown
			if hintOwned || projected.Owned {
				f := pErr.(*projectionError)
				emit(root, f.Code, f.Message)
			}
			continue
		}
		value := projected.Value
		if api, rk = literal(object(value)["apiVersion"]), literal(object(value)["kind"]); !isOwned(api, rk) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		expansion := applicationSetCost{}
		if rk == "ApplicationSet" {
			prev := a.appSetProjections[applicationSetIdentity{s.URI(), s.Revision(), root.Span()}]
			exp, eErr := applicationSetExpansion(ctx, object(value), maxProjectionNodes-a.projectionNodes-projected.Nodes+prev.nodes, maxApplicationSetExpansionBytes-a.appSetBytes+prev.bytes)
			if eErr != nil {
				if err := ctx.Err(); err != nil {
					return result, err
				}
				f := eErr.(*projectionError)
				result.Incomplete = true
				emit(root, f.Code, f.Message)
				continue
			}
			expansion = exp
		}
		prepared, err := a.loadSchema(ctx, target, api, rk)
		if err != nil {
			return result, err
		}
		unknownPaths := map[string]bool{}
		document := Document{
			meta:            prepared.meta,
			ProjectionNodes: projected.Nodes + expansion.nodes,
			appSetExpansion: expansion,
			Snapshot:        s,
			Root:            root,
			Value:           object(value),
			Origin:          projected.Origin,
			Kind:            rk,
			Target:          target,
			SchemaData:      prepared.data,
			CompiledSchema:  prepared.compiled,
		}
		a.ReuseProjections([]Document{document})
		if document.Value != nil {
			result.Documents = append(result.Documents, document)
			uf, qErr := UnknownFields(ctx, document)
			if qErr != nil {
				result.Incomplete = true
				return result, qErr
			}
			for _, u := range uf {
				unknownPaths[strings.Join(u.Path, "/")] = true
				result.Diagnostics = append(result.Diagnostics, Diagnostic{
					URI:      string(s.URI()),
					Range:    nodeRange(document, u.Key),
					Code:     "SCHEMA_UNKNOWN_FIELD",
					Source:   "argocd-ls",
					Severity: 2,
					Message:  document.locationMessage(u.Path, "Field is not declared by this target Schema"),
				})
			}
		}
		if vErr := validateSchema(ctx, prepared.compiled, value); vErr != nil {
			val, ok := vErr.(*schema.ValidationError)
			if !ok {
				return result, vErr
			}
			if target == "auto" {
				val = closestVersionError(val, unknownPaths)
			}
			walkValidationLeaves(val, func(e *schema.ValidationError) {
				switch k := e.ErrorKind.(type) {
				case *kind.AdditionalProperties:
					if target == "auto" {
						for _, name := range k.Properties {
							parts := appendPath(e.InstanceLocation, name)
							if !unknownPaths[strings.Join(parts, "/")] {
								emit(document.location(parts), "SCHEMA_VERSION_COMBINATION", "This field combination is not declared by any supported Argo CD release")
							}
						}
						return
					}
				case *kind.Required:
					for _, f := range k.Missing {
						emit(document.location(e.InstanceLocation), "SCHEMA_REQUIRED", document.locationMessage(e.InstanceLocation, "Missing required field "+strings.Join(appendPath(e.InstanceLocation, f), ".")))
					}
					return
				}
				code := "SCHEMA_CONSTRAINT"
				if _, isType := e.ErrorKind.(*kind.Type); isType {
					code = "SCHEMA_TYPE"
				}
				emit(document.location(e.InstanceLocation), code, document.locationMessage(e.InstanceLocation, e.Error()))
			})
		} else if target == "auto" && autoVersionSensitive(document) {
			if conflict, err := a.autoJointConflict(ctx, document, prepared); err != nil {
				return result, err
			} else if conflict != nil {
				result.Diagnostics = append(result.Diagnostics, *conflict)
			}
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
	}
	return result, nil
}

func appHasSoleSourceRef(spec M) bool {
	sources := objectSlice(spec["sources"])
	if len(sources) != 1 {
		return false
	}
	src := object(sources[0])
	if literal(src["ref"]) != "" {
		return true
	}
	if helm := object(src["helm"]); helm != nil {
		for _, vf := range helmValuePaths(helm) {
			if strings.HasPrefix(literal(vf.value), "$") {
				return true
			}
		}
	}
	return false
}

func autoVersionSensitive(doc Document) bool {
	switch doc.Kind {
	case "Application":
		return appHasSoleSourceRef(specObj(doc))
	case "ApplicationSet":
		if _, hasPatch := specObj(doc)["templatePatch"].(string); hasPatch {
			return true
		}
		variants, _ := appSetVariants(doc)
		for _, v := range variants {
			if v.Kind == "Application" && appHasSoleSourceRef(specObj(v)) {
				return true
			}
		}
	}
	return false
}

func (a *Analyzer) autoJointConflict(ctx context.Context, doc Document, prepared preparedSchema) (*Diagnostic, error) {
	meta, err := assets.CompatibilityIndex()
	if err != nil {
		return nil, nil
	}
	idx, ok := meta.Kinds[doc.Kind]
	if !ok || len(idx.Profiles) <= 1 || len(prepared.compiled.AnyOf) != len(idx.Branches) {
		return nil, nil
	}
	schemaSet := make([]bool, len(meta.Versions))
	valMemo := schemavalidate.NewMemo()
	hasSchemaMatch := false
	for i, br := range idx.Branches {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e := validateSchemaMemo(ctx, prepared.compiled.AnyOf[i], doc.Value, valMemo); e == nil {
			for _, id := range br.Versions {
				schemaSet[id] = true
				hasSchemaMatch = true
			}
		} else if _, isVal := e.(*schema.ValidationError); !isVal {
			return nil, e
		}
	}
	if !hasSchemaMatch {
		return nil, nil
	}
	_, hasPatch := specObj(doc)["templatePatch"].(string)
	var firstReason string
	var firstRange Range
	hasFirst := false
	for _, prof := range idx.Profiles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		intersects := false
		for _, id := range prof.Versions {
			if schemaSet[id] {
				intersects = true
				break
			}
		}
		if !intersects {
			continue
		}
		cand := doc
		cand.Target = prof.Representative
		if doc.Kind == "ApplicationSet" && hasPatch {
			p, err := a.loadSchema(ctx, prof.Representative, argoAPIVersion, doc.Kind)
			if err != nil {
				return nil, err
			}
			cand.SchemaData, cand.CompiledSchema, cand.meta = p.data, p.compiled, p.meta
		}
		var profileErr *Diagnostic
		for _, d := range Domain([]Document{cand}, DomainOptions{Context: ctx}) {
			if d.Severity == 1 {
				dc := d
				profileErr = &dc
				break
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if profileErr == nil {
			return nil, nil
		}
		if !hasFirst {
			firstReason, firstRange, hasFirst = profileErr.Message, profileErr.Range, true
		}
	}
	if !hasFirst {
		return nil, nil
	}
	for _, d := range Domain([]Document{doc}, DomainOptions{Context: ctx}) {
		if d.Severity == 1 {
			return nil, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Diagnostic{
		URI:      docURI(doc),
		Range:    firstRange,
		Code:     "SCHEMA_VERSION_COMBINATION",
		Source:   "argocd-ls",
		Severity: 1,
		Message:  "No single supported Argo CD release satisfies both this resource's schema and version-specific semantics: " + firstReason,
	}, nil
}

func walkValidationLeaves(e *schema.ValidationError, fn func(*schema.ValidationError)) {
	if len(e.Causes) == 0 {
		fn(e)
	}
	for _, c := range e.Causes {
		walkValidationLeaves(c, fn)
	}
}

func closestVersionError(e *schema.ValidationError, unknown map[string]bool) *schema.ValidationError {
	if _, ok := e.ErrorKind.(*kind.AnyOf); ok && len(e.InstanceLocation) == 0 && len(e.Causes) > 0 {
		best := e.Causes[0]
		bestScore := versionErrorScore(best, unknown)
		for _, c := range e.Causes[1:] {
			if sc := versionErrorScore(c, unknown); sc < bestScore {
				best, bestScore = c, sc
			}
		}
		return best
	}
	for i, c := range e.Causes {
		e.Causes[i] = closestVersionError(c, unknown)
	}
	return e
}

func versionErrorScore(e *schema.ValidationError, unknown map[string]bool) (total int) {
	hasUnknown := len(unknown) > 0
	walkValidationLeaves(e, func(leaf *schema.ValidationError) {
		switch k := leaf.ErrorKind.(type) {
		case *kind.AdditionalProperties:
			if !hasUnknown {
				total += len(k.Properties) * 100
				return
			}
			prefix := ""
			if len(leaf.InstanceLocation) > 0 {
				prefix = strings.Join(leaf.InstanceLocation, "/") + "/"
			}
			for _, name := range k.Properties {
				if !unknown[prefix+name] {
					total += 100
				}
			}
		case *kind.Required:
			total += len(k.Missing)
		default:
			total++
		}
	})
	return total
}

func ownershipHints(n yamlview.Node) (api, rk string) {
	var seenAPI, dupAPI, seenKind, dupKind bool
	for i := range n.MemberCount() {
		m := n.MemberAt(i)
		if m.Key.Kind() != yamlview.Scalar {
			return "", ""
		}
		key := m.Key.Raw()
		if key != "apiVersion" && key != "kind" && key != "metadata" && key != "spec" && key != "status" {
			var ok bool
			key, ok = decodeKey(key)
			if !ok {
				return "", ""
			}
		}
		if key == "apiVersion" {
			if seenAPI {
				dupAPI = true
			} else {
				api, _ = decodeKey(m.Value.Raw())
				seenAPI = true
			}
		} else if key == "kind" {
			if seenKind {
				dupKind = true
			} else {
				rk, _ = decodeKey(m.Value.Raw())
				seenKind = true
			}
		}
	}
	if dupAPI {
		api = ""
	}
	if dupKind {
		rk = ""
	}
	return api, rk
}

func locate(n yamlview.Node, parts []string) yamlview.Node {
	for _, part := range parts {
		found := false
		if n.Kind() == yamlview.Mapping {
			for i := range n.MemberCount() {
				m := n.MemberAt(i)
				k := m.Key.Raw()
				if k == part {
					if m.Value.Kind() == yamlview.Empty {
						n = m.Key
					} else {
						n = m.Value
					}
					found = true
					break
				}
				if dk, ok := decodeKey(k); ok && dk == part {
					if m.Value.Kind() == yamlview.Empty {
						n = m.Key
					} else {
						n = m.Value
					}
					found = true
					break
				}
			}
		} else if n.Kind() == yamlview.Sequence {
			if i, err := strconv.Atoi(part); err == nil {
				if i >= 0 && i < n.ElementCount() {
					n, found = n.ElementAt(i), true
				}
			}
		}
		if !found {
			return n
		}
	}
	return n
}
