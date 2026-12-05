package assets

import (
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"testing"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
)

func reqT(t *testing.T, ok bool, f string, a ...any) {
	t.Helper()
	wt.DoIf(!ok, func() { t.Fatalf(f, a...) })
}
func mustCompile(t *testing.T, ver, api, kind string) *schema.Schema {
	t.Helper()
	return wt.Must(CompileSchema(wt.Must(SchemaData(ver, api, kind))))
}
func inspectDeclaredSchema(t *testing.T, declared map[string]any, node *schema.Schema, loc string) int {
	t.Helper()
	reqT(t, node != nil, "declared schema node missing at %s", loc)
	if kind, ok := declared["type"].(string); ok {
		reqT(t, node.Types != nil && slices.Equal(node.Types.ToStrings(), []string{kind}), "declared type discarded at %s: want %s", loc, kind)
		for _, p := range []struct {
			v any
			k []string
		}{{nil, []string{"null"}}, {true, []string{"boolean"}}, {"text", []string{"string"}}, {float64(3), []string{"integer", "number"}}, {float64(3.5), []string{"number"}}, {[]any{}, []string{"array"}}, {map[string]any{}, []string{"object"}}} {
			reqT(t, slices.Contains(p.k, kind) || node.Validate(p.v) != nil, "declared type not enforced at %s", loc)
		}
	} else {
		_, exists := declared["type"]
		reqT(t, !exists, "unhandled declared type shape at %s", loc)
	}
	if required, ok := declared["required"].([]any); ok {
		want, got := wt.Map(required, func(n any) string { return n.(string) }), slices.Clone(node.Required)
		slices.Sort(want)
		slices.Sort(got)
		reqT(t, slices.Equal(want, got) && (len(want) == 0 || node.Validate(map[string]any{}) != nil), "declared required discarded at %s", loc)
	}
	if values, ok := declared["enum"].([]any); ok {
		reqT(t, node.Enum != nil && reflect.DeepEqual(values, node.Enum.Values) && node.Validate("__not_a_declared_enum_value__") != nil, "declared enum discarded at %s", loc)
	}
	count := 1
	if props, ok := declared["properties"].(map[string]any); ok {
		for name, child := range props {
			count += inspectDeclaredSchema(t, child.(map[string]any), node.Properties[name], loc+"/properties/"+name)
		}
	}
	if items, ok := declared["items"].(map[string]any); ok {
		count += inspectDeclaredSchema(t, items, node.Items2020, loc+"/items")
	}
	if additional, ok := declared["additionalProperties"].(map[string]any); ok {
		child, _ := node.AdditionalProperties.(*schema.Schema)
		count += inspectDeclaredSchema(t, additional, child, loc+"/additionalProperties")
	}
	for _, g := range []struct {
		n  string
		ns []*schema.Schema
	}{{"anyOf", node.AnyOf}, {"allOf", node.AllOf}, {"oneOf", node.OneOf}} {
		if children, ok := declared[g.n].([]any); ok {
			reqT(t, len(children) == len(g.ns), "declared %s branches discarded at %s", g.n, loc)
			for i, c := range children {
				count += inspectDeclaredSchema(t, c.(map[string]any), g.ns[i], fmt.Sprintf("%s/%s/%d", loc, g.n, i))
			}
		}
	}
	_, hasRef := declared["$ref"]
	reqT(t, !hasRef, "exact source schema acquired an uninspected reference at %s", loc)
	return count
}
func sample(kind string) map[string]any {
	app := map[string]any{"project": "default", "source": map[string]any{"repoURL": "https://example.com/repo"}, "destination": map[string]any{"server": "https://kubernetes.default.svc", "namespace": "default"}}
	spec := wt.Pick(kind == "AppProject", map[string]any{"sourceRepos": []any{"*"}, "destinations": []any{map[string]any{"server": "*", "namespace": "*"}}}, wt.Pick(kind == "ApplicationSet", map[string]any{"generators": []any{map[string]any{"list": map[string]any{"elements": []any{}}}}, "template": map[string]any{"metadata": map[string]any{"name": "child"}, "spec": app}}, app))
	return map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": kind, "metadata": map[string]any{"name": "sample"}, "spec": spec}
}
func TestEveryReleaseSchemaConstraints(t *testing.T) {
	cat := wt.Must(catalogData())
	compiled, auto, count := map[string]*schema.Schema{}, map[string]*schema.Schema{}, 0
	wt.Each(cat.AutoSchemas, func(e schemaEntry) { auto[e.Kind] = mustCompile(t, "auto", e.APIVersion, e.Kind) })
	for _, rel := range cat.Versions {
		for _, e := range rel.Schemas {
			cur := compiled[e.Hash]
			if cur == nil {
				var declared map[string]any
				reqT(t, json.Unmarshal(wt.Must(schemas.ReadFile("schemas/"+path.Base(e.Path))), &declared) == nil, "unmarshal %s", e.Path)
				cur = mustCompile(t, rel.Version, e.APIVersion, e.Kind)
				compiled[e.Hash], count = cur, count+inspectDeclaredSchema(t, declared, cur, rel.Version+"/"+e.Kind)
			}
			doc := sample(e.Kind)
			reqT(t, cur.Validate(doc) == nil && auto[e.Kind].Validate(doc) == nil, "%s %s sample rejected", rel.Version, e.Kind)
		}
	}
	reqT(t, len(cat.Versions) > 0 && len(compiled) > 0 && count > 0, "empty release schema coverage")
}
func TestAutoWholeVersion(t *testing.T) {
	checks := []struct {
		name, fields string
		valid        bool
	}{
		{"legacy ksonnet", `{"source":{"repoURL":"https://example.com/repo","ksonnet":{"environment":"dev"}}}`, true}, {"current enabled", `{"syncPolicy":{"automated":{"enabled":true}}}`, true},
		{"new field wrong type", `{"syncPolicy":{"automated":{"enabled":"yes"}}}`, false}, {"legacy field wrong type", `{"source":{"repoURL":"https://example.com/repo","ksonnet":{"environment":42}}}`, false},
		{"legacy required parameter value", `{"source":{"repoURL":"https://example.com/repo","ksonnet":{"parameters":[{"name":"missing-value"}]}}}`, false}, {"impossible version combination", `{"source":{"repoURL":"https://example.com/repo","ksonnet":{"environment":"dev"}},"syncPolicy":{"automated":{"enabled":true}}}`, false},
	}
	for _, kind := range []string{"Application", "ApplicationSet"} {
		compiled := mustCompile(t, "auto", "argoproj.io/v1alpha1", kind)
		for _, chk := range checks {
			t.Run(kind+"/"+chk.name, func(t *testing.T) {
				value := sample(kind)
				spec := value["spec"].(map[string]any)
				wt.DoIf(kind == "ApplicationSet", func() { spec = spec["template"].(map[string]any)["spec"].(map[string]any) })
				fields := map[string]any{}
				reqT(t, json.Unmarshal([]byte(chk.fields), &fields) == nil, "unmarshal fields")
				maps.Copy(spec, fields)
				reqT(t, (compiled.Validate(value) == nil) == chk.valid, "accepted!=%v", chk.valid)
			})
		}
	}
}
func TestHistoricalApplicationSetSource(t *testing.T) {
	for ver, commit := range map[string]string{"2.3.0": "eab46ad3d633317279ddf3a56855823b0057a13e", "2.3.17": "a5712ba564afaff0b23697135d6281d413e60345"} {
		reqT(t, SchemaSource(ver, "ApplicationSet") == "https://raw.githubusercontent.com/argoproj/applicationset/"+commit+"/manifests/install.yaml", "%s source mismatch", ver)
	}
}
