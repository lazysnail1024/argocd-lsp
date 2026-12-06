package analysis

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	yamlv3 "gopkg.in/yaml.v3"
	"sigs.k8s.io/yaml"
)

func appSet(doc Document) (Document, []Diagnostic) {
	spec := specObj(doc)
	goTemplate, _ := spec["goTemplate"].(bool)
	diags, unknown := []Diagnostic{}, map[string]bool{}
	if len(doc.UnknownPaths) > 0 {
		for u, isUnknown := range doc.UnknownPaths {
			if !isUnknown {
				continue
			}
			if u == "" || u == "spec" || u == "spec/template" {
				unknown[""] = true
			} else if rest, ok := strings.CutPrefix(u, "spec/template/"); ok {
				unknown[rest] = true
			}
		}
	}
	pathBuf := make([]string, 2, 16)
	pathBuf[0], pathBuf[1] = "spec", "template"
	var walk func(any) any
	walk = func(value any) any {
		switch v := value.(type) {
		case string:
			if !isDynamicTemplate(v, goTemplate) {
				return v
			}
			if len(pathBuf) > 2 && pathBuf[0] == "spec" && pathBuf[1] == "template" {
				unknown[strings.Join(pathBuf[2:], "/")] = true
			}
			diags = append(diags, diagnostic(doc, pathBuf, "CD_APPSET_DYNAMIC_FIELD", 3, "Template value is dynamic; dependent value checks are not evaluated"))
			var err error
			if goTemplate {
				_, err = parseGoTemplate("field", v)
			} else {
				for _, after, ok := strings.Cut(v, "{{"); ok; _, after, ok = strings.Cut(after, "{{") {
					if _, after, ok = strings.Cut(after, "}}"); !ok {
						err = fmt.Errorf("unclosed template tag")
						break
					}
				}
			}
			if err != nil {
				diags = append(diags, diagnostic(doc, pathBuf, "CD_APPSET_TEMPLATE_SYNTAX", 1, "Invalid template syntax: "+err.Error()))
			}
			return nil
		case M:
			cp := make(M, len(v))
			for k, x := range v {
				pathBuf = append(pathBuf, k)
				cp[k] = walk(x)
				pathBuf = pathBuf[:len(pathBuf)-1]
			}
			return cp
		case []any:
			cp := make([]any, len(v))
			for i, x := range v {
				pathBuf = append(pathBuf, itoaFast(i))
				cp[i] = walk(x)
				pathBuf = pathBuf[:len(pathBuf)-1]
			}
			return cp
		default:
			return v
		}
	}
	transformed, origins := object(walk(object(spec["template"]))), map[string]yamlview.Node{}
	if patch, ok := spec["templatePatch"].(string); ok {
		pathBuf = pathBuf[:2]
		pathBuf[0], pathBuf[1] = "spec", "templatePatch"
		if _, static := walk(patch).(string); static {
			var value any
			if err := yaml.UnmarshalStrict([]byte(patch), &value); err != nil || object(value) == nil {
				diags = append(diags, diagnostic(doc, pathSpecTemplatePatch, "CD_APPSET_TEMPLATE_SYNTAX", 1, "Static templatePatch must be a valid YAML object"))
			} else {
				diags = append(diags, applyStaticTemplatePatch(doc, transformed, object(value), origins, unknown)...)
			}
		} else {
			transformed["spec"], unknown["spec"] = M{"project": object(transformed["spec"])["project"]}, true
		}
	}
	return Document{
		OverrideOrigins: origins,
		Origin:          doc.originBelow(pathSpecTemplate),
		UnknownPaths:    unknown,
		Snapshot:        doc.Snapshot,
		Root:            locate(doc.Root, pathSpecTemplate),
		Value:           transformed,
		Kind:            "Application",
		Target:          doc.Target,
	}, diags
}

func applyStaticTemplatePatch(doc Document, transformed, patch M, origins map[string]yamlview.Node, unknown map[string]bool) []Diagnostic {
	var diags []Diagnostic
	parts, project := pathSpecTemplatePatch, object(transformed["spec"])["project"]
	ps, hasSpec := patch["spec"]
	badSpec := hasSpec && ps != nil && object(ps) == nil
	if badSpec || patchUnsupported(patch) {
		transformed["spec"], unknown["spec"] = M{"project": project}, true
		if badSpec {
			return []Diagnostic{diagnostic(doc, parts, "CD_APPSET_TEMPLATE_SYNTAX", 1, "Static templatePatch spec must be a YAML object or null")}
		}
		return []Diagnostic{diagnostic(doc, parts, "CD_APPSET_DYNAMIC_FIELD", 3, "Patch directives or merged list effects are not evaluated")}
	}
	mergeTemplate(transformed, patch, nil, origins, locate(doc.Root, parts), true)
	effSpec := object(transformed["spec"])
	if effSpec == nil {
		effSpec = M{}
	}
	effSpec["project"], transformed["spec"] = project, effSpec
	delete(origins, "spec/project")
	for field := range unknown {
		if field == "spec/project" {
			continue
		}
		if valueAt(transformed, strings.Split(field, "/")) != nil {
			delete(unknown, field)
		}
		for anc := field; unknown[field]; anc = anc[:strings.LastIndexByte(anc, '/')] {
			_, changed := origins[anc]
			if changed {
				delete(unknown, field)
			}
			if changed || !strings.Contains(anc, "/") {
				break
			}
		}
	}
	specSchema := doc.CompiledSchema
	for _, name := range []string{"spec", "template", "spec"} {
		if specSchema != nil {
			specSchema = specSchema.Properties[name]
		}
	}
	if specSchema == nil {
		return diags
	}
	for _, name := range specSchema.Required {
		if _, ok := effSpec[name]; !ok {
			diags = append(diags, diagnostic(doc, parts, "CD_APPSET_STATIC_FIELD", 1, "SCHEMA_REQUIRED: Static templatePatch removes required Application spec field "+name))
		}
	}
	return diags
}

func mergeTemplate(dst, patch M, prefix []string, origins map[string]yamlview.Node, site yamlview.Node, deletion bool) {
	for key, val := range patch {
		parts := appendPath(prefix, key)
		if items, ok := val.([]any); (!deletion && (ok && len(items) == 0 || val == nil || val == "" || val == false)) || strings.HasPrefix(key, "$") {
			continue
		} else if val == nil && deletion {
			delete(dst, key)
			origins[strings.Join(parts, "/")] = site
		} else if nested, ok := val.(M); ok {
			prior, ok := dst[key].(M)
			if !ok {
				prior = M{}
				dst[key] = prior
			}
			mergeTemplate(prior, nested, parts, origins, site, deletion)
		} else {
			dst[key], origins[strings.Join(parts, "/")] = val, site
		}
	}
}

func appSetVariants(doc Document) ([]Document, []Diagnostic) {
	variants, ds, _ := appSetVariantsTagged(doc)
	return variants, ds
}

func appSetVariantsTagged(doc Document) ([]Document, []Diagnostic, []bool) {
	if variants, ds, ok := doc.compactVariants(); ok {
		return variants, ds, nil
	}
	variants, diags := []Document{}, []Diagnostic{}
	var isBase []bool
	var baseEmb Document
	var baseDS []Diagnostic
	hasBase := false
	eachGenTemplate(specObj(doc), false, func(i int, k string, override M) {
		if len(override) == 0 {
			if !hasBase {
				baseEmb, baseDS = appSet(doc)
				hasBase = true
			}
			variants = append(variants, baseEmb)
			diags = append(diags, baseDS...)
			isBase = append(isBase, true)
			return
		}
		cand, origins := doc, map[string]yamlview.Node{}
		clone := cloneObject(doc.Value)
		cSpec := object(clone["spec"])
		tpl := object(cSpec["template"])
		if tpl == nil {
			tpl = M{}
			cSpec["template"] = tpl
		}
		mergeTemplate(tpl, override, nil, origins, locate(doc.Root, []string{"spec", "generators", itoaFast(i), k, "template"}), false)
		cand.Value = clone
		emb, ds := appSet(cand)
		for p, node := range origins {
			if _, replaced := emb.OverrideOrigins[p]; !replaced {
				emb.OverrideOrigins[p] = node
			}
		}
		variants = append(variants, emb)
		diags = append(diags, ds...)
		isBase = append(isBase, false)
	})
	if len(variants) == 0 {
		emb, ds := appSet(doc)
		return []Document{emb}, ds, []bool{true}
	}
	return variants, diags, isBase
}

func cloneObject(v M) M {
	out := make(M, len(v))
	for k, x := range v {
		if m, ok := x.(M); ok {
			out[k] = cloneObject(m)
		} else {
			out[k] = x
		}
	}
	return out
}

func patchUnsupported(v any) bool {
	switch x := v.(type) {
	case M:
		for k, child := range x {
			if strings.HasPrefix(k, "$") || patchUnsupported(child) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(x, func(c any) bool { _, ok := c.(M); return ok })
	}
	return false
}

func checkAppSetCost(cost applicationSetCost, depth, remaining int) error {
	if depth > 256 || cost.nodes > remaining || cost.bytes > maxApplicationSetExpansionBytes {
		return errAppSetBudget
	}
	return nil
}

func applicationSetExpansion(ctx context.Context, value M, remaining, remainingBytes int) (applicationSetCost, error) {
	var total applicationSetCost
	if err := ctx.Err(); err != nil {
		return total, err
	}
	spec := object(value["spec"])
	goTemplate, _ := spec["goTemplate"].(bool)
	base, err := applicationSetValueCost(ctx, spec["template"], false, goTemplate, false, remaining)
	if err != nil {
		return total, err
	}
	var patchCost applicationSetCost
	if patch, ok := spec["templatePatch"].(string); ok {
		patchCost.bytes = len(patch)
		if !isDynamicTemplate(patch, goTemplate) {
			c, err := applicationSetPatchCost(ctx, patch, remaining)
			if err != nil {
				return total, err
			}
			patchCost.nodes, patchCost.bytes = patchCost.nodes+c.nodes, patchCost.bytes+c.bytes
		}
	}
	variants := 0
	var cloned *applicationSetCost
	admit := func(override M) error {
		cost := applicationSetCost{base.nodes + patchCost.nodes, base.bytes + patchCost.bytes}
		if len(override) != 0 {
			if cloned == nil {
				cc, err := applicationSetValueCost(ctx, value, true, goTemplate, false, remaining)
				if err != nil {
					return err
				}
				cloned = &cc
			}
			rep, err := applicationSetValueCost(ctx, override, false, goTemplate, true, remaining)
			if err != nil {
				return err
			}
			cost.nodes, cost.bytes = cost.nodes+cloned.nodes+rep.nodes, cost.bytes+rep.bytes
		}
		if cost.nodes > remaining-total.nodes || cost.bytes > remainingBytes-total.bytes {
			return errAppSetBudget
		}
		total.nodes, total.bytes, variants = total.nodes+cost.nodes, total.bytes+cost.bytes, variants+1
		return ctx.Err()
	}
	var admitErr error
	eachGenTemplate(spec, false, func(_ int, _ string, tpl M) {
		if admitErr == nil {
			admitErr = admit(tpl)
		}
	})
	if admitErr != nil {
		return total, admitErr
	}
	if variants == 0 {
		if err := admit(nil); err != nil {
			return total, err
		}
	}
	return total, nil
}

func applicationSetValueCost(ctx context.Context, value any, mapsOnly, goTemplate, originPaths bool, remaining int) (applicationSetCost, error) {
	var cost applicationSetCost
	var visit func(any, int, int, bool) error
	visit = func(v any, depth, pathBytes int, origin bool) error {
		cost.nodes++
		if err := checkAppSetCost(cost, depth, remaining); err != nil {
			return err
		}
		if cost.nodes%256 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		switch v := v.(type) {
		case M:
			for k, child := range v {
				cost.nodes++
				if !mapsOnly {
					cost.bytes += len(k)
				}
				if err := visit(child, depth+1, pathBytes+len(k)+wt.B2i(pathBytes != 0), origin); err != nil {
					return err
				}
			}
		case []any:
			if !mapsOnly {
				if origin {
					cost.bytes += pathBytes
				}
				for i, child := range v {
					if err := visit(child, depth+1, pathBytes+1+len(strconv.Itoa(i)), false); err != nil {
						return err
					}
				}
			}
		case string:
			if !mapsOnly {
				cost.bytes += len(v)
				if origin {
					cost.bytes += pathBytes
				}
				if isDynamicTemplate(v, goTemplate) {
					cost.bytes += 2 * pathBytes
					cost.nodes += depth
				}
			}
		default:
			if !mapsOnly && origin {
				cost.bytes += pathBytes
			}
		}
		return checkAppSetCost(cost, depth, remaining)
	}
	if err := visit(value, 0, 0, originPaths); err != nil {
		return cost, err
	}
	return cost, ctx.Err()
}

func applicationSetPatchCost(ctx context.Context, patch string, remaining int) (applicationSetCost, error) {
	var cost applicationSetCost
	tree, active := yamlv3.Node{}, map[*yamlv3.Node]bool{}
	if yamlv3.Unmarshal([]byte(patch), &tree) != nil {
		return cost, ctx.Err()
	}
	var visit func(*yamlv3.Node, int, int, bool) error
	visit = func(node *yamlv3.Node, depth, pathBytes int, origin bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		cost.nodes++
		if node == nil || active[node] {
			return errAppSetBudget
		}
		if err := checkAppSetCost(cost, depth, remaining); err != nil {
			return err
		}
		active[node] = true
		defer delete(active, node)
		switch node.Kind {
		case yamlv3.DocumentNode:
			for _, c := range node.Content {
				if err := visit(c, depth+1, pathBytes, origin); err != nil {
					return err
				}
			}
		case yamlv3.AliasNode:
			if err := visit(node.Alias, depth+1, pathBytes, origin); err != nil {
				return err
			}
		case yamlv3.MappingNode:
			for i := 0; i+1 < len(node.Content); i += 2 {
				before := cost.bytes
				if err := visit(node.Content[i], depth+1, 0, false); err != nil {
					return err
				}
				if err := visit(node.Content[i+1], depth+1, pathBytes+cost.bytes-before+wt.B2i(pathBytes != 0), origin); err != nil {
					return err
				}
			}
		case yamlv3.SequenceNode:
			if origin {
				cost.bytes += pathBytes
			}
			for i, c := range node.Content {
				if err := visit(c, depth+1, pathBytes+1+len(strconv.Itoa(i)), false); err != nil {
					return err
				}
			}
		case yamlv3.ScalarNode:
			cost.bytes += len(node.Value)
			if origin {
				cost.bytes += pathBytes
			}
		}
		return checkAppSetCost(cost, depth, remaining)
	}
	if err := visit(&tree, 0, 0, true); err != nil {
		return cost, err
	}
	return cost, nil
}
