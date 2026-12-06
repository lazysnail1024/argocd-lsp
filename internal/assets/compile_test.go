package assets

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"

	schema "github.com/santhosh-tekuri/jsonschema/v6"
)

type testOfflineLoader struct{}

func (testOfflineLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("external schema reference forbidden: %s", url)
}

func referenceCompile(t *testing.T, v map[string]any) *schema.Schema {
	t.Helper()
	c := schema.NewCompiler()
	c.DefaultDraft(schema.Draft2020)
	c.UseLoader(testOfflineLoader{})
	if err := c.AddResource(embeddedSchemaBaseURL, v); err != nil {
		t.Fatalf("AddResource: %v", err)
	}
	s, err := c.Compile(embeddedSchemaBaseURL)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return s
}

func assertSchemaGraphEqual(t *testing.T, got, want *schema.Schema, seen map[*schema.Schema]*schema.Schema) {
	t.Helper()
	if got == nil || want == nil {
		if got != want {
			t.Fatalf("nil mismatch: got=%v want=%v", got, want)
		}
		return
	}
	if prev, ok := seen[want]; ok {
		if prev != got {
			t.Fatalf("graph isomorphism mismatch at %s: got %p want %p", want.Location, got, prev)
		}
		return
	}
	seen[want] = got

	if got.DraftVersion != want.DraftVersion {
		t.Fatalf("DraftVersion mismatch at %s: got %d want %d", want.Location, got.DraftVersion, want.DraftVersion)
	}
	if got.Location != want.Location {
		t.Fatalf("Location mismatch: got %q want %q", got.Location, want.Location)
	}
	if (got.Bool == nil) != (want.Bool == nil) || (got.Bool != nil && *got.Bool != *want.Bool) {
		t.Fatalf("Bool mismatch at %s: got %v want %v", want.Location, got.Bool, want.Bool)
	}
	if (got.Types == nil) != (want.Types == nil) || (got.Types != nil && *got.Types != *want.Types) {
		t.Fatalf("Types mismatch at %s: got %v want %v", want.Location, got.Types, want.Types)
	}
	if (got.Enum == nil) != (want.Enum == nil) || (got.Enum != nil && !reflect.DeepEqual(got.Enum.Values, want.Enum.Values)) {
		t.Fatalf("Enum mismatch at %s", want.Location)
	}
	if (got.Const == nil) != (want.Const == nil) || (got.Const != nil && !reflect.DeepEqual(*got.Const, *want.Const)) {
		t.Fatalf("Const mismatch at %s", want.Location)
	}
	if (got.Default == nil) != (want.Default == nil) || (got.Default != nil && !reflect.DeepEqual(*got.Default, *want.Default)) {
		t.Fatalf("Default mismatch at %s", want.Location)
	}
	if got.Title != want.Title || got.Description != want.Description {
		t.Fatalf("Title/Description mismatch at %s", want.Location)
	}
	if !slices.Equal(got.Required, want.Required) {
		t.Fatalf("Required mismatch at %s: got %v want %v", want.Location, got.Required, want.Required)
	}
	if (got.MinLength == nil) != (want.MinLength == nil) || (got.MinLength != nil && *got.MinLength != *want.MinLength) {
		t.Fatalf("MinLength mismatch at %s", want.Location)
	}
	if (got.MaxLength == nil) != (want.MaxLength == nil) || (got.MaxLength != nil && *got.MaxLength != *want.MaxLength) {
		t.Fatalf("MaxLength mismatch at %s", want.Location)
	}
	if (got.Pattern == nil) != (want.Pattern == nil) || (got.Pattern != nil && got.Pattern.String() != want.Pattern.String()) {
		t.Fatalf("Pattern mismatch at %s", want.Location)
	}
	if (got.Format == nil) != (want.Format == nil) {
		t.Fatalf("Format mismatch at %s", want.Location)
	}
	assertSchemaGraphEqual(t, got.Ref, want.Ref, seen)
	assertSchemaGraphEqual(t, got.Items2020, want.Items2020, seen)

	if len(got.Properties) != len(want.Properties) || (got.Properties == nil) != (want.Properties == nil) {
		t.Fatalf("Properties mismatch at %s: got %d want %d", want.Location, len(got.Properties), len(want.Properties))
	}
	for k, wChild := range want.Properties {
		assertSchemaGraphEqual(t, got.Properties[k], wChild, seen)
	}
	switch wAdd := want.AdditionalProperties.(type) {
	case nil:
		if got.AdditionalProperties != nil {
			t.Fatalf("AdditionalProperties expected nil at %s", want.Location)
		}
	case bool:
		gAdd, ok := got.AdditionalProperties.(bool)
		if !ok || gAdd != wAdd {
			t.Fatalf("AdditionalProperties bool mismatch at %s: got %v want %v", want.Location, got.AdditionalProperties, wAdd)
		}
	case *schema.Schema:
		gAdd, ok := got.AdditionalProperties.(*schema.Schema)
		if !ok {
			t.Fatalf("AdditionalProperties *Schema mismatch at %s", want.Location)
		}
		assertSchemaGraphEqual(t, gAdd, wAdd, seen)
	}
	for _, pair := range [][2][]*schema.Schema{{got.AnyOf, want.AnyOf}, {got.AllOf, want.AllOf}, {got.OneOf, want.OneOf}} {
		if len(pair[0]) != len(pair[1]) || (pair[0] == nil) != (pair[1] == nil) {
			t.Fatalf("combinator slice mismatch at %s: got %d want %d", want.Location, len(pair[0]), len(pair[1]))
		}
		for i := range pair[1] {
			assertSchemaGraphEqual(t, pair[0][i], pair[1][i], seen)
		}
	}
}

func collectSchemaURLs(err error) []string {
	var ve *schema.ValidationError
	if !errors.As(err, &ve) {
		return nil
	}
	var out []string
	var walk func(*schema.ValidationError)
	walk = func(e *schema.ValidationError) {
		out = append(out, strings.Join(e.InstanceLocation, "/")+"=>"+e.SchemaURL)
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)
	slices.Sort(out)
	return out
}

func TestCompileSchemaEquivalenceAndSchemaURL(t *testing.T) {
	entries, err := schemas.ReadDir("schemas")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("no embedded schemas")
	}
	for idx, entry := range entries {
		name := entry.Name()
		b, err := schemas.ReadFile("schemas/" + path.Base(name))
		if err != nil {
			t.Fatalf("ReadFile %s: %v", name, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("json.Unmarshal %s: %v", name, err)
		}
		if err := checkKeywords(doc); err != nil {
			t.Fatalf("checkKeywords %s: %v", name, err)
		}
		got, err := CompileSchema(doc)
		if err != nil {
			t.Fatalf("CompileSchema %s: %v", name, err)
		}
		// Compare against reference compiler on all auto schemas (which contain $defs/$ref)
		// plus a sample of release schemas to keep -race test runs fast.
		if _, hasDefs := doc["$defs"]; hasDefs || idx < 5 {
			want := referenceCompile(t, doc)
			assertSchemaGraphEqual(t, got, want, map[*schema.Schema]*schema.Schema{})

			// Verify ValidationError.SchemaURL matches byte-for-byte on failing instances.
			bad := map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       123,
				"spec": map[string]any{
					"project": 42,
					"source":  map[string]any{"repoURL": 99},
					"info":    []any{map[string]any{"name": 1}},
				},
			}
			gotErr := got.Validate(bad)
			wantErr := want.Validate(bad)
			if gotErr == nil || wantErr == nil {
				t.Fatalf("expected validation error for %s: got=%v want=%v", name, gotErr, wantErr)
			}
			gotURLs := collectSchemaURLs(gotErr)
			wantURLs := collectSchemaURLs(wantErr)
			if !slices.Equal(gotURLs, wantURLs) {
				t.Fatalf("SchemaURL mismatch for %s:\ngot:  %v\nwant: %v", name, gotURLs, wantURLs)
			}
		}
	}
}

func TestCompileSchemaSpecialPointerLocations(t *testing.T) {
	doc := map[string]any{
		"type": "object",
		"$defs": map[string]any{
			"a/b~c d": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"k/1":   map[string]any{"type": "string"},
					"k~2":   map[string]any{"type": "integer"},
					"k 3%4": map[string]any{"type": "array", "items": map[string]any{"type": "boolean"}},
				},
			},
		},
		"properties": map[string]any{
			"ref/item": map[string]any{"$ref": "#/$defs/a~1b~0c%20d"},
		},
	}
	got, err := CompileSchema(doc)
	if err != nil {
		t.Fatalf("CompileSchema: %v", err)
	}
	want := referenceCompile(t, doc)
	assertSchemaGraphEqual(t, got, want, map[*schema.Schema]*schema.Schema{})

	bad := map[string]any{
		"ref/item": map[string]any{
			"k/1":   123,
			"k~2":   "not-int",
			"k 3%4": []any{"not-bool"},
		},
	}
	gotURLs := collectSchemaURLs(got.Validate(bad))
	wantURLs := collectSchemaURLs(want.Validate(bad))
	if len(gotURLs) == 0 || !slices.Equal(gotURLs, wantURLs) {
		t.Fatalf("special pointer SchemaURL mismatch:\ngot:  %v\nwant: %v", gotURLs, wantURLs)
	}
}

func TestCompileSchemaFallbacks(t *testing.T) {
	// External ref must fail offline without network access.
	if _, err := CompileSchema(map[string]any{"$ref": "https://example.com/schema.json"}); err == nil {
		t.Fatal("expected external $ref error")
	}
	// Invalid regex must fail.
	if _, err := CompileSchema(map[string]any{"type": "string", "pattern": "[unclosed"}); err == nil {
		t.Fatal("expected invalid regex error")
	}
	// Unsupported keyword in fast path (minimum) must still compile via Draft 2020-12 fallback and validate properly.
	sch, err := CompileSchema(map[string]any{"type": "integer", "minimum": float64(5)})
	if err != nil {
		t.Fatalf("minimum fallback compile failed: %v", err)
	}
	if sch.Validate(float64(3)) == nil || sch.Validate(float64(6)) != nil {
		t.Fatal("minimum fallback validation incorrect")
	}
	// Invalid unreferenced $defs must fail.
	if _, err := CompileSchema(map[string]any{
		"type":  "object",
		"$defs": map[string]any{"bad": map[string]any{"type": 123}},
	}); err == nil {
		t.Fatal("expected invalid $defs error")
	}
}
