package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCollectDeprecations(t *testing.T) {
	if notes := CollectDeprecations(Config{SchemaVersion: 1}, false, nil); len(notes) != 0 {
		t.Fatalf("expected no deprecations without config file, got %+v", notes)
	}
	if notes := CollectDeprecations(Config{SchemaVersion: 2}, true, []byte("schemaVersion: 2\n")); len(notes) != 0 {
		t.Fatalf("expected no deprecations for schemaVersion 2, got %+v", notes)
	}
	omitted := CollectDeprecations(Config{SchemaVersion: 1}, true, []byte("targetVersion: \"3.5.6\"\n"))
	if len(omitted) != 1 || omitted[0].Code != "CONFIG_SCHEMA_VERSION_OMITTED" {
		t.Fatalf("expected omitted schemaVersion deprecation, got %+v", omitted)
	}
	v1 := CollectDeprecations(Config{SchemaVersion: 1}, true, []byte("schemaVersion: 1\n"))
	if len(v1) != 1 || v1[0].Code != "CONFIG_SCHEMA_V1_LEGACY" {
		t.Fatalf("expected v1 deprecation, got %+v", v1)
	}
}

func TestLoadPopulatesDeprecationsForV1Config(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, ".argocd-ls.yaml"), []byte("schemaVersion: 1\nreferencePolicy: open\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input, err := Load(context.Background(), ws, "", "", "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(input.Deprecations) != 1 || input.Deprecations[0].Code != "CONFIG_SCHEMA_V1_LEGACY" {
		t.Fatalf("expected v1 deprecation in Input, got %+v", input.Deprecations)
	}
}
