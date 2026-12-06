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
	"github.com/lazysnail1024/k8s-crd-toolkit/schemacompile"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
)

const embeddedSchemaBaseURL = "urn:argocd:embedded-schema"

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
	SupportedVersionsInfo struct {
		Min          string `json:"min"`
		Max          string `json:"max"`
		Majors       []int  `json:"majors"`
		ReleaseCount int    `json:"releaseCount"`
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
)

var (
	catalogOnce, catalogHashOnce, compatHashOnce, compatOnce sync.Once
	decodedCatalog                                           catalog
	catalogByVersion                                         map[string]*versionRecord
	catalogAnySingleSourceRefs                               bool
	catalogError, compatError                                error
	cachedCatalogHash, cachedCompatHash                      string
	compatMetadata                                           CompatibilityMetadata
	bundleHashCache                                          sync.Map
	schemaCompileCache                                       = schemacompile.NewCache()
)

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
func CompatibilityHash() string {
	compatHashOnce.Do(func() { cachedCompatHash = wt.SHA256Hex(compatibilityBytes) })
	return cachedCompatHash
}
func Known(v string) bool {
	c, err := catalogData()
	return err == nil && (v == "auto" && len(c.AutoSchemas) > 0 || catalogByVersion[v] != nil)
}
func schemaEntries(v string) []schemaEntry {
	c, err := catalogData()
	if err != nil {
		return nil
	}
	if v == "auto" {
		return c.AutoSchemas
	}
	if rec := catalogByVersion[v]; rec != nil {
		return rec.Schemas
	}
	return nil
}
func findSchema(ver, api, kind string) (schemaEntry, bool) {
	es := schemaEntries(ver)
	for i := range es {
		if es[i].APIVersion == api && es[i].Kind == kind {
			return es[i], true
		}
	}
	return schemaEntry{}, false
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
	var name string
	switch kind {
	case "Application":
		name = "application"
	case "AppProject":
		name = "appproject"
	case "ApplicationSet":
		name = "applicationset"
	default:
		return ""
	}
	if _, err := catalogData(); err != nil {
		return ""
	}
	rec := catalogByVersion[ver]
	if rec == nil {
		return ""
	}
	for i := range rec.Schemas {
		if rec.Schemas[i].Kind == kind && rec.Schemas[i].SourceURL != "" {
			return rec.Schemas[i].SourceURL
		}
	}
	return "https://raw.githubusercontent.com/argoproj/argo-cd/" + rec.UpstreamCommit + "/manifests/crds/" + name + "-crd.yaml"
}
func DefaultVersion() string {
	c, err := catalogData()
	return wt.Pick(err == nil && c.Ready, c.DefaultVersion, "")
}
func Verified(ver string) bool {
	c, err := catalogData()
	return err == nil && (ver == "auto" && c.Ready || catalogByVersion[ver] != nil && catalogByVersion[ver].Verified)
}
func SupportedVersions() SupportedVersionsInfo {
	if c, err := catalogData(); err == nil && len(c.Versions) > 0 {
		return SupportedVersionsInfo{
			Min:          c.Versions[0].Version,
			Max:          c.LatestVersion,
			Majors:       c.SupportedMajors,
			ReleaseCount: len(c.Versions),
		}
	}
	return SupportedVersionsInfo{}
}
func CompatibilityIndex() (*CompatibilityMetadata, error) {
	compatOnce.Do(func() {
		if err := json.Unmarshal(compatibilityBytes, &compatMetadata); err != nil {
			compatError = err
			return
		}
		c, err := catalogData()
		if err != nil {
			compatError = err
			return
		}
		m := &compatMetadata
		if m.SchemaVersion != 1 || m.CatalogHash != CatalogHash() || len(m.Versions) != len(c.Versions) {
			compatError = fmt.Errorf("compatibility metadata does not match the embedded catalog")
			return
		}
		for i, t := range c.Versions {
			if m.Versions[i] != t.Version {
				compatError = fmt.Errorf("compatibility release identity differs")
				return
			}
		}
		badIdx := func(xs []int) bool {
			return slices.ContainsFunc(xs, func(i int) bool { return i < 0 || i >= len(m.Versions) })
		}
		for _, k := range m.Kinds {
			for _, b := range k.Branches {
				if badIdx(b.Versions) {
					compatError = fmt.Errorf("compatibility branch contains an invalid release")
					return
				}
			}
			for _, p := range k.Profiles {
				if !Known(p.Representative) || badIdx(p.Versions) {
					compatError = fmt.Errorf("compatibility profile contains an invalid or unknown release")
					return
				}
			}
		}
	})
	return &compatMetadata, compatError
}
func CompileSchema(v map[string]any) (*schema.Schema, error) {
	return CompileSchemaContext(context.Background(), v)
}
func CompileSchemaContext(ctx context.Context, value map[string]any) (*schema.Schema, error) {
	defer wt.Measure(ctx, "schemaCompiles", "schemaCompileNs")()
	return schemaCompileCache.CompileValue(embeddedSchemaBaseURL, value)
}
func SchemaData(ver, api, kind string) (map[string]any, error) {
	return SchemaDataContext(context.Background(), ver, api, kind)
}
func SchemaDataContext(ctx context.Context, ver, api, kind string) (map[string]any, error) {
	e, ok := findSchema(ver, api, kind)
	if !ok {
		return nil, fmt.Errorf("no collected schema for %s %s %s", ver, api, kind)
	}
	b, err := schemas.ReadFile("schemas/" + path.Base(e.Path))
	if err != nil {
		return nil, err
	}
	defer wt.Measure(ctx, "schemaLoads", "schemaLoadNs")()
	var value map[string]any
	if err := json.Unmarshal(b, &value); err != nil {
		return nil, err
	}
	if err := checkKeywords(value); err != nil {
		return nil, err
	}
	return value, nil
}
func checkKeywords(value any) error {
	m, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	for k, v := range m {
		switch k {
		case "type", "description", "default", "const", "required", "format", "minLength", "maxLength", "pattern", "enum", "x-kubernetes-preserve-unknown-fields", "x-kubernetes-int-or-string", "x-kubernetes-list-type", "x-kubernetes-map-type":
		case "$ref":
			ref, ok := v.(string)
			if !ok || !strings.HasPrefix(ref, "#/") {
				return fmt.Errorf("only local schema references are supported")
			}
		case "properties", "$defs", "definitions":
			children, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("invalid %q schema map", k)
			}
			for _, child := range children {
				if err := checkKeywords(child); err != nil {
					return err
				}
			}
		case "items", "additionalProperties":
			if err := checkKeywords(v); err != nil {
				return err
			}
		case "anyOf", "allOf", "oneOf":
			children, ok := v.([]any)
			if !ok {
				return fmt.Errorf("invalid %q schema array", k)
			}
			for _, c := range children {
				if err := checkKeywords(c); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("unsupported OpenAPI keyword %q", k)
		}
	}
	return nil
}
