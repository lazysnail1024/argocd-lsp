// Package assets resolves the immutable release inventory embedded in this binary.
package assets

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"sync"
)

//go:embed catalog.json
var catalogBytes []byte

type schemaEntry struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Path       string `json:"path"`
	Hash       string `json:"sha256"`
	SourceURL  string `json:"sourceURL,omitempty"`
}

type versionRecord struct {
	UpstreamCommit string        `json:"upstreamCommit"`
	Version        string        `json:"version"`
	Verified       bool          `json:"semanticsVerified"`
	Schemas        []schemaEntry `json:"schemas"`
	LocalRules     struct {
		SingleSourceRefs bool `json:"singleSourceRefs"`
	} `json:"localRules"`
}

type catalog struct {
	DefaultVersion  string          `json:"defaultVersion"`
	LatestVersion   string          `json:"latestVersion"`
	SupportedMajors []int           `json:"supportedMajors"`
	AutoSchemas     []schemaEntry   `json:"autoSchemas"`
	Ready           bool            `json:"ready"`
	Versions        []versionRecord `json:"versions"`
}

var catalogOnce sync.Once
var decodedCatalog catalog
var catalogByVersion map[string]*versionRecord
var catalogAnySingleSourceRefs bool
var catalogError error

var catalogHashOnce sync.Once
var cachedCatalogHash string

var bundleHashCache sync.Map

func catalogData() (catalog, error) {
	catalogOnce.Do(func() {
		catalogError = json.Unmarshal(catalogBytes, &decodedCatalog)
		if catalogError != nil {
			return
		}
		catalogByVersion = make(map[string]*versionRecord, len(decodedCatalog.Versions))
		for i := range decodedCatalog.Versions {
			rec := &decodedCatalog.Versions[i]
			catalogByVersion[rec.Version] = rec
			if rec.LocalRules.SingleSourceRefs {
				catalogAnySingleSourceRefs = true
			}
		}
	})
	return decodedCatalog, catalogError
}

func CatalogHash() string {
	catalogHashOnce.Do(func() {
		h := sha256.Sum256(catalogBytes)
		cachedCatalogHash = hex.EncodeToString(h[:])
	})
	return cachedCatalogHash
}

// Known accepts auto or an exact collected stable version; it never guesses a patch.
func Known(version string) bool {
	c, err := catalogData()
	if err != nil {
		return false
	}
	if version == "auto" {
		return len(c.AutoSchemas) > 0
	}
	_, ok := catalogByVersion[version]
	return ok
}

func schemaEntries(version string) []schemaEntry {
	c, err := catalogData()
	if err != nil {
		return nil
	}
	if version == "auto" {
		return c.AutoSchemas
	}
	if rec, ok := catalogByVersion[version]; ok {
		return rec.Schemas
	}
	return nil
}

// SchemaHash returns the embedded schema content digest for version/apiVersion/kind,
// allowing releases sharing an identical normalized schema to reuse one compiled instance.
func SchemaHash(version, apiVersion, kind string) string {
	for _, entry := range schemaEntries(version) {
		if entry.APIVersion == apiVersion && entry.Kind == kind {
			return entry.Hash
		}
	}
	return ""
}

func BundleHash(version string) string {
	if cached, ok := bundleHashCache.Load(version); ok {
		return cached.(string)
	}
	entries := schemaEntries(version)
	if len(entries) == 0 {
		return ""
	}
	b, _ := json.Marshal(entries)
	h := sha256.Sum256(b)
	sum := hex.EncodeToString(h[:])
	bundleHashCache.Store(version, sum)
	return sum
}

// SingleSourceRefs follows the selected release, or any covered release in auto.
func SingleSourceRefs(version string) bool {
	_, err := catalogData()
	if err != nil {
		return false
	}
	if version == "auto" {
		return catalogAnySingleSourceRefs
	}
	if rec, ok := catalogByVersion[version]; ok {
		return rec.LocalRules.SingleSourceRefs
	}
	return false
}

// SchemaSource links exact targets to immutable official source. Auto cites its
// complete, content-addressed catalog rather than suggesting one release was chosen.
func SchemaSource(version, kind string) string {
	if version == "auto" {
		return "https://github.com/lazysnail1024/argocd-lsp/blob/main/compat/catalog.lock.json"
	}
	name := map[string]string{"Application": "application", "AppProject": "appproject", "ApplicationSet": "applicationset"}[kind]
	if name == "" {
		return ""
	}
	_, err := catalogData()
	if err != nil {
		return ""
	}
	if rec, ok := catalogByVersion[version]; ok {
		for _, entry := range rec.Schemas {
			if entry.Kind == kind && entry.SourceURL != "" {
				return entry.SourceURL
			}
		}
		return "https://raw.githubusercontent.com/argoproj/argo-cd/" + rec.UpstreamCommit + "/manifests/crds/" + name + "-crd.yaml"
	}
	return ""
}

// DefaultVersion never requires a workspace pin for supported stable releases.
func DefaultVersion() string {
	c, err := catalogData()
	if err != nil || !c.Ready {
		return ""
	}
	return c.DefaultVersion
}

// Verified covers this product's tested local editing contract, not controller execution.
func Verified(version string) bool {
	c, err := catalogData()
	if err != nil {
		return false
	}
	if version == "auto" {
		return c.Ready
	}
	if rec, ok := catalogByVersion[version]; ok {
		return rec.Verified
	}
	return false
}

type SupportWindow struct {
	Min          string `json:"min"`
	Max          string `json:"max"`
	Majors       []int  `json:"majors"`
	ReleaseCount int    `json:"releaseCount"`
}

func SupportedVersions() SupportWindow {
	c, err := catalogData()
	if err != nil || len(c.Versions) == 0 {
		return SupportWindow{}
	}
	return SupportWindow{c.Versions[0].Version, c.LatestVersion, c.SupportedMajors, len(c.Versions)}
}
