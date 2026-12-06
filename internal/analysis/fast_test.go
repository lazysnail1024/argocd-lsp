package analysis

import (
	"context"
	"strings"
	"testing"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
	"sigs.k8s.io/yaml"
)

func TestDecodeKeyFastEquivalence(t *testing.T) {
	cases := []string{
		"", "a", "apiVersion", "kind", "metadata", "spec", "project", "repoURL",
		"foo_bar", "foo-bar", "foo.bar", "argoproj.io/v1alpha1", "app.kubernetes.io/name",
		"y", "Y", "n", "N", "yes", "Yes", "YES", "no", "No", "NO",
		"on", "On", "ON", "off", "Off", "OFF",
		"true", "True", "TRUE", "false", "False", "FALSE",
		"null", "Null", "NULL", "~",
		"0", "1", "-1", "+1", "3.14", ".inf", "-.inf", ".nan", "2020-01-01",
		"\"\"", "''", "\"true\"", "'true'", "\"null\"", "'null'", "\"on\"", "'off'",
		"\"hello-world\"", "'hello-world'", "\"hello world\"", "'hello world'",
		"\"hello\\nworld\"", "'it''s'", "\"a\"b\"", "'a'b'",
		"a: b", "a # comment", " leading", "trailing ", "<<", "=", "*alias", "&anchor", "!tag",
		"utf8-\u00e9", "\"utf8-\u00e9\"", "'utf8-\u00e9'",
		"YES1", "true_flag", "nullable", "online", "offline", "no-op", "y2k",
	}
	for _, raw := range cases {
		var want string
		wantOK := yaml.UnmarshalStrict([]byte(raw), &want) == nil
		got, gotOK := decodeKeyFast(raw)
		if gotOK != wantOK || (wantOK && got != want) {
			t.Errorf("decodeKeyFast(%q) = (%q, %v), want (%q, %v)", raw, got, gotOK, want, wantOK)
		}
	}
}

func TestIsDynamicTemplateEquivalence(t *testing.T) {
	cases := []string{
		"", "plain", "http://example.com", "{{", "}}", "{{}}", "{{ .name }}",
		"a{{b}}c", "a{{b\nc}}d", "a{{b\nc{{d}}e", "a}}b{{c", "line1\n{{x}}\nline3",
		"{{a\n{{b}}\n}}",
	}
	for _, s := range cases {
		for _, goTpl := range []bool{false, true} {
			want := goTpl && strings.Contains(s, "{{") || !goTpl && fastTemplateMarker.MatchString(s)
			got := isDynamicTemplate(s, goTpl)
			if got != want {
				t.Errorf("isDynamicTemplate(%q, %v) = %v, want %v", s, goTpl, got, want)
			}
		}
	}
}

func TestPreserveLocationsEquivalence(t *testing.T) {
	ctx := context.Background()
	for _, target := range []string{"auto", "3.5.6", "2.14.0"} {
		for _, kind := range []string{"Application", "ApplicationSet", "AppProject"} {
			data, err := assets.SchemaDataContext(ctx, target, argoAPIVersion, kind)
			if err != nil {
				t.Fatalf("SchemaData(%s, %s): %v", target, kind, err)
			}
			compiled, err := assets.CompileSchemaContext(ctx, data)
			if err != nil {
				t.Fatalf("CompileSchema(%s, %s): %v", target, kind, err)
			}
			cache, hasOnRef := collectPreserveLocations(data)
			if hasOnRef {
				t.Fatalf("unexpected preserve-unknown-fields on $ref in %s %s", target, kind)
			}
			seen := map[*schema.Schema]bool{}
			var walk func(s *schema.Schema)
			walk = func(s *schema.Schema) {
				if s == nil || seen[s] {
					return
				}
				seen[s] = true
				_, frag, _ := strings.Cut(s.Location, "#")
				got := cache[frag]
				want := preservesUnknown(data, s.Location)
				if got != want {
					t.Fatalf("preserveLocations mismatch target=%s kind=%s loc=%s: got=%v want=%v", target, kind, s.Location, got, want)
				}
				if s.Ref != nil {
					walk(s.Ref)
				}
				for _, child := range s.Properties {
					walk(child)
				}
				if s.Items2020 != nil {
					walk(s.Items2020)
				}
				if add, ok := s.AdditionalProperties.(*schema.Schema); ok {
					walk(add)
				}
				for _, child := range s.AllOf {
					walk(child)
				}
				for _, child := range s.AnyOf {
					walk(child)
				}
				for _, child := range s.OneOf {
					walk(child)
				}
			}
			walk(compiled)
		}
	}

	// Verify RFC 6901 (~0/~1) and RFC 3986 percent-encoding agreement between
	// upstream schemacompile Locations, collectPreserveLocations, and preservesUnknown.
	special := M{
		"type": "object",
		"$defs": M{
			"def/a~b c": M{
				"type":                                "object",
				"x-kubernetes-preserve-unknown-fields": true,
				"properties": M{
					"nested/key~1": M{
						"type":                                "object",
						"x-kubernetes-preserve-unknown-fields": true,
					},
				},
			},
		},
		"properties": M{
			"plain":   M{"type": "object"},
			"a/b":     M{"type": "object", "x-kubernetes-preserve-unknown-fields": true},
			"x~y":     M{"type": "object", "x-kubernetes-preserve-unknown-fields": true},
			"k 3%4":   M{"type": "object", "x-kubernetes-preserve-unknown-fields": true},
			"a:b+c@d": M{"type": "object", "x-kubernetes-preserve-unknown-fields": true},
			"viaRef":  M{"$ref": "#/$defs/def~1a~0b%20c"},
		},
	}
	compiled, err := assets.CompileSchemaContext(ctx, special)
	if err != nil {
		t.Fatalf("CompileSchema(special): %v", err)
	}
	cache, hasOnRef := collectPreserveLocations(special)
	if hasOnRef {
		t.Fatal("unexpected preserve-unknown-fields on $ref in special schema")
	}
	seen := map[*schema.Schema]bool{}
	trueCount := 0
	var walkSpecial func(s *schema.Schema)
	walkSpecial = func(s *schema.Schema) {
		if s == nil || seen[s] {
			return
		}
		seen[s] = true
		_, frag, _ := strings.Cut(s.Location, "#")
		got := cache[frag]
		want := preservesUnknown(special, s.Location)
		if got != want {
			t.Fatalf("special preserveLocations mismatch loc=%s frag=%s: got=%v want=%v", s.Location, frag, got, want)
		}
		if got {
			trueCount++
		}
		walkSpecial(s.Ref)
		for _, child := range s.Properties {
			walkSpecial(child)
		}
	}
	walkSpecial(compiled)
	if trueCount != 6 {
		t.Fatalf("expected 6 preserved nodes in special schema, got %d", trueCount)
	}
}
