// Package workspace owns filesystem scope, configuration and immutable inputs.
package workspace

import (
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

const MaxRetainedText, MaxFileText = 128 * 1024 * 1024, 5 * 1024 * 1024

type (
	Scope struct {
		Name          string   `json:"name"`
		Include       []string `json:"include"`
		TargetVersion string   `json:"targetVersion"`
	}
	Repository struct {
		RepoURL        string `json:"repoURL"`
		TargetRevision string `json:"targetRevision"`
		Path           string `json:"path"`
	}
	RenderProfile struct {
		Chart       string   `json:"chart"`
		Values      []string `json:"values,omitempty"`
		ReleaseName string   `json:"releaseName,omitempty"`
		Namespace   string   `json:"namespace,omitempty"`
		KubeVersion string   `json:"kubeVersion,omitempty"`
		APIVersions []string `json:"apiVersions,omitempty"`
	}
	Config struct {
		SchemaVersion         int                      `json:"schemaVersion"`
		TargetVersion         string                   `json:"targetVersion"`
		ReferencePolicy       string                   `json:"referencePolicy"`
		ControlPlaneNamespace string                   `json:"controlPlaneNamespace"`
		Exclude               []string                 `json:"exclude"`
		Scopes                []Scope                  `json:"scopes"`
		Repositories          []Repository             `json:"repositories"`
		RenderProfiles        map[string]RenderProfile `json:"renderProfiles,omitempty"`
	}
	DeprecationNote struct {
		Code           string `json:"code"`
		Feature        string `json:"feature"`
		Message        string `json:"message"`
		Migration      string `json:"migration,omitempty"`
		MigrationGuide string `json:"migrationGuide,omitempty"`
	}
	Target struct {
		SchemaHash string `json:"schemaHash"`
		RulesetID  string `json:"rulesetId"`
		ID         string `json:"id"`
		Root       string `json:"root"`
		Scope      string `json:"scope"`
		Version    string `json:"version"`
		Source     string `json:"source"`
		ConfigHash string `json:"configHash"`
		Complete   bool   `json:"complete"`
	}
	File struct {
		Snapshot source.Snapshot
		Target   Target
		Output   bool
		Path     string
	}
	Input struct {
		RepositoryDecodes, AcquisitionReads int
		Skipped                             []source.Snapshot
		LocalPaths                          map[string]map[string]bool
		Root                                string
		Config                              Config
		Targets                             []Target
		Files                               []File
		Complete                            bool
		Deprecations                        []DeprecationNote `json:"deprecations,omitempty"`
	}
	RenderFileIdentity struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
	}
	RenderSourceIdentity struct {
		URI      string `json:"uri"`
		Version  int    `json:"version"`
		Revision uint64 `json:"revision"`
		SHA256   string `json:"sha256"`
	}
	RenderOptions struct {
		Root, Scope, File, Chart, Profile, Target, ReleaseName, Namespace, KubeVersion string
		Values, APIVersions, Roots                                                     []string
		Config                                                                         *string
	}
	RenderRequest struct {
		Roots       []string              `json:"roots"`
		Root        string                `json:"root"`
		File        string                `json:"file"`
		Chart       string                `json:"chart"`
		Profile     string                `json:"profile"`
		Target      Target                `json:"target"`
		ReleaseName string                `json:"releaseName"`
		Namespace   string                `json:"namespace"`
		KubeVersion string                `json:"kubeVersion"`
		APIVersions []string              `json:"apiVersions"`
		ValuesFiles []RenderFileIdentity  `json:"valuesFiles"`
		Inputs      []RenderFileIdentity  `json:"inputs"`
		Links       map[string]string     `json:"links"`
		Fingerprint string                `json:"fingerprint"`
		Source      *RenderSourceIdentity `json:"source,omitempty"`
		Options     RenderOptions         `json:"-"`
	}
	Pin struct {
		Root           bool
		Scope, Version string
		Selection      source.Span
		Plan           edit.Plan
	}
	Catalog struct {
		Input Input
		roots []string
	}
	PathResolver  struct{ cache map[string]string }
	Error         struct{ Code, Message string }
	fileSelection struct {
		scope    string
		isolated bool
	}
)

func (e *Error) Error() string { return e.Message }
