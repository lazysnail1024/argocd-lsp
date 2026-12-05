package assets

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed catalog.json
var catalogBytes []byte

//go:embed compatibility.json
var compatibilityBytes []byte

//go:embed schemas/*.json
var schemas embed.FS

type (
	schemaEntry struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Path       string `json:"path"`
		Hash       string `json:"sha256"`
		SourceURL  string `json:"sourceURL,omitempty"`
	}
	versionRecord struct {
		UpstreamCommit, Version string
		Verified                bool `json:"semanticsVerified"`
		Schemas                 []schemaEntry
		LocalRules              struct{ SingleSourceRefs bool }
	}
	catalog struct {
		DefaultVersion, LatestVersion string
		SupportedMajors               []int
		AutoSchemas                   []schemaEntry
		Ready                         bool
		Versions                      []versionRecord
	}
	CompatibilityBranch struct {
		Ref      string
		Versions []int
	}
	CompatibilityProfile struct {
		Representative   string
		SingleSourceRefs bool
		TemplateRequired []string
		Versions         []int
	}
	CompatibilityKind struct {
		APIVersion string
		SchemaHash string `json:"schemaSHA256"`
		Branches   []CompatibilityBranch
		Profiles   []CompatibilityProfile
	}
	EvidenceCoverage struct {
		ModeledInventorySHA256     string   `json:"modeledInventorySHA256"`
		HistoricalReleaseCount     int      `json:"historicalReleaseCount"`
		HistoricalVersions         []string `json:"historicalVersions"`
		BoundarySampleVersions     []string `json:"boundarySampleVersions"`
		AllCatalogSemanticsAudited bool     `json:"allCatalogSemanticsAudited"`
		Statement                  string   `json:"statement"`
	}
	CompatibilityMetadata struct {
		SchemaVersion          int
		CatalogHash            string `json:"catalogSHA256"`
		RuleEvidenceHash       string `json:"ruleEvidenceSHA256"`
		HistoricalEvidenceHash string `json:"historicalEvidenceSHA256"`
		EvidenceCoverage       EvidenceCoverage
		Versions               []string
		Kinds                  map[string]CompatibilityKind
	}
	noNetwork struct{}
)

var (
	catalogOnce, catalogHashOnce, compatOnce sync.Once
	decodedCatalog                           catalog
	catalogByVersion                         map[string]*versionRecord
	catalogAnySingleSourceRefs               bool
	catalogError, compatError                error
	cachedCatalogHash                        string
	compatMetadata                           CompatibilityMetadata
	bundleHashCache                          sync.Map
)

func (noNetwork) Load(url string) (any, error) {
	return nil, fmt.Errorf("external schema reference forbidden: %s", url)
}
func catalogData() (catalog, error) {
	catalogOnce.Do(func() {
		if catalogError = json.Unmarshal(catalogBytes, &decodedCatalog); catalogError == nil {
			catalogByVersion = make(map[string]*versionRecord, len(decodedCatalog.Versions))
			for i := range decodedCatalog.Versions {
				rec := &decodedCatalog.Versions[i]
				catalogByVersion[rec.Version], catalogAnySingleSourceRefs = rec, catalogAnySingleSourceRefs || rec.LocalRules.SingleSourceRefs
			}
		}
	})
	return decodedCatalog, catalogError
}
func CatalogHash() string {
	catalogHashOnce.Do(func() { cachedCatalogHash = wt.SHA256Hex(catalogBytes) })
	return cachedCatalogHash
}
func CompatibilityHash() string { return wt.SHA256Hex(compatibilityBytes) }
func Known(v string) bool {
	c, err := catalogData()
	return err == nil && (v == "auto" && len(c.AutoSchemas) > 0 || catalogByVersion[v] != nil)
}
func schemaEntries(v string) []schemaEntry {
	c, err := catalogData()
	return wt.Pick(err != nil, nil, wt.Pick(v == "auto", c.AutoSchemas, wt.Pick(catalogByVersion[v] != nil, func() []schemaEntry { return catalogByVersion[v].Schemas }, func() []schemaEntry { return nil })()))
}
func findSchema(ver, api, kind string) (schemaEntry, bool) {
	es := schemaEntries(ver)
	i := slices.IndexFunc(es, func(e schemaEntry) bool { return e.APIVersion == api && e.Kind == kind })
	return wt.Pick(i >= 0, func() schemaEntry { return es[i] }, func() schemaEntry { return schemaEntry{} })(), i >= 0
}
func SchemaHash(ver, api, kind string) string { e, _ := findSchema(ver, api, kind); return e.Hash }
func BundleHash(ver string) string {
	if cached, ok := bundleHashCache.Load(ver); ok {
		return cached.(string)
	}
	entries := schemaEntries(ver)
	if len(entries) == 0 {
		return ""
	}
	b, _ := json.Marshal(entries)
	sum := wt.SHA256Hex(b)
	bundleHashCache.Store(ver, sum)
	return sum
}
func SingleSourceRefs(ver string) bool {
	_, err := catalogData()
	return err == nil && (ver == "auto" && catalogAnySingleSourceRefs || catalogByVersion[ver] != nil && catalogByVersion[ver].LocalRules.SingleSourceRefs)
}
func SchemaSource(ver, kind string) string {
	if ver == "auto" {
		return "https://github.com/lazysnail1024/argocd-lsp/blob/main/compat/catalog.lock.json"
	}
	name := map[string]string{"Application": "application", "AppProject": "appproject", "ApplicationSet": "applicationset"}[kind]
	if _, err := catalogData(); name == "" || err != nil || catalogByVersion[ver] == nil {
		return ""
	}
	rec := catalogByVersion[ver]
	i := slices.IndexFunc(rec.Schemas, func(e schemaEntry) bool { return e.Kind == kind && e.SourceURL != "" })
	return wt.Pick(i >= 0, func() string { return rec.Schemas[i].SourceURL }, func() string {
		return "https://raw.githubusercontent.com/argoproj/argo-cd/" + rec.UpstreamCommit + "/manifests/crds/" + name + "-crd.yaml"
	})()
}
func DefaultVersion() string {
	c, err := catalogData()
	return wt.Pick(err == nil && c.Ready, c.DefaultVersion, "")
}
func Verified(ver string) bool {
	c, err := catalogData()
	return err == nil && (ver == "auto" && c.Ready || catalogByVersion[ver] != nil && catalogByVersion[ver].Verified)
}
func SupportedVersions() map[string]any {
	if c, err := catalogData(); err == nil && len(c.Versions) > 0 {
		return map[string]any{"min": c.Versions[0].Version, "max": c.LatestVersion, "majors": c.SupportedMajors, "releaseCount": len(c.Versions)}
	}
	return map[string]any{"min": "", "max": "", "majors": []int(nil), "releaseCount": 0}
}
func CompatibilityIndex() (*CompatibilityMetadata, error) {
	compatOnce.Do(func() {
		defer wt.Catch(&compatError)
		wt.Chk(json.Unmarshal(compatibilityBytes, &compatMetadata))
		m, c := &compatMetadata, wt.Must(catalogData())
		wt.Reqf(m.SchemaVersion == 1 && m.CatalogHash == CatalogHash() && len(m.Versions) == len(c.Versions), "compatibility metadata does not match the embedded catalog")
		for i, t := range c.Versions {
			wt.Reqf(m.Versions[i] == t.Version, "compatibility release identity differs")
		}
		badIdx := func(xs []int) bool {
			return slices.ContainsFunc(xs, func(i int) bool { return i < 0 || i >= len(m.Versions) })
		}
		for _, k := range m.Kinds {
			wt.Each(k.Branches, func(b CompatibilityBranch) {
				wt.Reqf(!badIdx(b.Versions), "compatibility branch contains an invalid release")
			})
			wt.Each(k.Profiles, func(p CompatibilityProfile) {
				wt.Reqf(Known(p.Representative) && !badIdx(p.Versions), "compatibility profile contains an invalid or unknown release")
			})
		}
	})
	return &compatMetadata, compatError
}
func CompileSchema(v map[string]any) (*schema.Schema, error) {
	return CompileSchemaContext(context.Background(), v)
}
func CompileSchemaContext(ctx context.Context, value map[string]any) (_ *schema.Schema, err error) {
	defer wt.Catch(&err)
	c := schema.NewCompiler()
	c.DefaultDraft(schema.Draft2020)
	c.UseLoader(noNetwork{})
	wt.Chk(c.AddResource("urn:argocd:embedded-schema", value))
	defer wt.Measure(ctx, "schemaCompiles", "schemaCompileNs")()
	return c.Compile("urn:argocd:embedded-schema")
}
func SchemaData(ver, api, kind string) (map[string]any, error) {
	return SchemaDataContext(context.Background(), ver, api, kind)
}
func SchemaDataContext(ctx context.Context, ver, api, kind string) (value map[string]any, err error) {
	defer wt.Catch(&err)
	e, ok := findSchema(ver, api, kind)
	wt.Reqf(ok, "no collected schema for %s %s %s", ver, api, kind)
	b := wt.Must(schemas.ReadFile("schemas/" + path.Base(e.Path)))
	defer wt.Measure(ctx, "schemaLoads", "schemaLoadNs")()
	wt.Chk(json.Unmarshal(b, &value))
	return value, checkKeywords(value)
}
func checkKeywords(value any) (err error) {
	defer wt.Catch(&err)
	m, ok := value.(map[string]any)
	wt.StopIf(!ok)
	for k, v := range m {
		switch k {
		case "type", "description", "default", "const", "required", "format", "minLength", "maxLength", "pattern", "enum", "x-kubernetes-preserve-unknown-fields", "x-kubernetes-int-or-string", "x-kubernetes-list-type", "x-kubernetes-map-type":
		case "$ref":
			ref, ok := v.(string)
			wt.Reqf(ok && strings.HasPrefix(ref, "#/"), "only local schema references are supported")
		case "properties", "$defs", "definitions":
			for _, child := range v.(map[string]any) {
				wt.Chk(checkKeywords(child))
			}
		case "items", "additionalProperties":
			wt.Chk(checkKeywords(v))
		case "anyOf", "allOf", "oneOf":
			wt.Each(v.([]any), func(c any) { wt.Chk(checkKeywords(c)) })
		default:
			wt.Reqf(false, "unsupported OpenAPI keyword %q", k)
		}
	}
	return nil
}
