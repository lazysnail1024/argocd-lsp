package workspace

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lazysnail1024/argocd-lsp/internal/applog"
	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"sigs.k8s.io/yaml"
)

var profileName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func validateRelativeGlob(g string) error {
	if g == "" || strings.HasPrefix(g, "/") || strings.Contains(g, "\\") || strings.Contains(g, "..") {
		return &Error{"CONFIG_INVALID", fmt.Sprintf("invalid relative glob %q", g)}
	}
	for _, seg := range strings.Split(g, "/") {
		if _, err := path.Match(seg, ""); err != nil {
			return &Error{"CONFIG_INVALID", fmt.Sprint(err)}
		}
	}
	return nil
}

func validateRenderProfiles(profiles map[string]RenderProfile) error {
	relOK := func(p string) bool {
		c := filepath.Clean(p)
		return p != "" && !filepath.IsAbs(p) && filepath.VolumeName(p) == "" && !strings.Contains(p, "\\") && c != ".." && !strings.HasPrefix(c, ".."+string(filepath.Separator))
	}
	for name, p := range profiles {
		if !profileName.MatchString(name) || !relOK(p.Chart) {
			return &Error{"CONFIG_INVALID", fmt.Sprintf("invalid render profile %s name or chart path", name)}
		}
		for _, v := range p.Values {
			if !relOK(v) {
				return &Error{"CONFIG_INVALID", fmt.Sprintf("profile %s values must be root-relative paths without traversal", name)}
			}
		}
		if err := validateRenderArguments(p.ReleaseName, p.Namespace, p.KubeVersion, p.APIVersions); err != nil {
			return &Error{"CONFIG_INVALID", fmt.Sprintf("profile %s: %v", name, err)}
		}
	}
	return nil
}

// CollectDeprecations returns non-fatal migration notices for a parsed
// workspace configuration. hasConfig indicates whether an explicit
// .argocd-ls.yaml file (or override) was present.
func CollectDeprecations(cfg Config, hasConfig bool, raw []byte) []DeprecationNote {
	if !hasConfig {
		return nil
	}
	var notes []DeprecationNote
	if cfg.SchemaVersion == 1 {
		if !bytes.Contains(raw, []byte("schemaVersion")) {
			notes = append(notes, DeprecationNote{
				Code:           "CONFIG_SCHEMA_VERSION_OMITTED",
				Feature:        "implicit schemaVersion: 1",
				Message:        "Configuration omits schemaVersion and defaults to 1.",
				Migration:      "Add schemaVersion: 2 to .argocd-ls.yaml for explicit schema selection and renderProfiles support.",
				MigrationGuide: "docs/configuration.md",
			})
		} else {
			notes = append(notes, DeprecationNote{
				Code:           "CONFIG_SCHEMA_V1_LEGACY",
				Feature:        "schemaVersion: 1",
				Message:        "schemaVersion: 1 is a legacy configuration schema that does not support renderProfiles.",
				Migration:      "Migrate .argocd-ls.yaml to schemaVersion: 2 when adopting named render profiles.",
				MigrationGuide: "docs/configuration.md",
			})
		}
	}
	return notes
}

func loadConfig(ctx context.Context, root, override string, configOverride *string) (Config, map[string]Target, []DeprecationNote, error) {
	cfg := Config{SchemaVersion: 1, ReferencePolicy: "open"}
	var raw []byte
	var cfgErr error
	if configOverride != nil {
		if len(*configOverride) > 1<<20 {
			return Config{}, nil, nil, &Error{"CONFIG_INVALID", "configuration exceeds 1 MiB"}
		}
		raw = []byte(*configOverride)
	} else {
		finish := wt.Read(ctx)
		raw, _, cfgErr = readBoundedOnce(ctx, filepath.Join(root, ".argocd-ls.yaml"), 1<<20, true)
		finish(cfgErr)
	}
	if err := ctx.Err(); err != nil {
		return Config{}, nil, nil, err
	}
	if cfgErr != nil && !os.IsNotExist(cfgErr) {
		return Config{}, nil, nil, cfgErr
	}
	hasConfig := cfgErr == nil
	if hasConfig {
		wt.Add(ctx, "configDecodes", 1)
		if err := yaml.UnmarshalStrict(raw, &cfg); err != nil {
			return Config{}, nil, nil, &Error{"CONFIG_INVALID", fmt.Sprint(err)}
		}
	}
	if (cfg.SchemaVersion != 1 && cfg.SchemaVersion != 2) || (cfg.ReferencePolicy != "open" && cfg.ReferencePolicy != "closed") {
		return Config{}, nil, nil, &Error{"CONFIG_INVALID", "unsupported schemaVersion or referencePolicy"}
	}
	if hasConfig && cfg.SchemaVersion == 1 && (cfg.RenderProfiles != nil || bytes.Contains(raw, []byte("renderProfiles"))) {
		presence := map[string]any{}
		if cfg.RenderProfiles == nil {
			wt.Add(ctx, "configDecodes", 1)
			_ = yaml.UnmarshalStrict(raw, &presence)
		}
		_, hasRP := presence["renderProfiles"]
		if cfg.RenderProfiles != nil || hasRP {
			return Config{}, nil, nil, &Error{"CONFIG_INVALID", "renderProfiles requires schemaVersion: 2"}
		}
	}
	if err := validateRenderProfiles(cfg.RenderProfiles); err != nil {
		return Config{}, nil, nil, err
	}
	configHash := wt.SHA256Hex(raw)
	names := map[string]bool{}
	scopeTargets := map[string]Target{}
	makeTarget := func(name, pin string) (Target, error) {
		ver, origin := cfg.TargetVersion, "root"
		if pin != "" {
			ver, origin = pin, "scope"
		}
		if override != "" {
			ver, origin = override, "override"
		}
		if ver == "" {
			ver, origin = assets.DefaultVersion(), "default"
		}
		if ver == "" {
			return Target{}, &Error{"TARGET_NOT_VERIFIED", "no verified default target"}
		}
		if !assets.Known(ver) {
			return Target{}, &Error{"TARGET_UNKNOWN", "unknown exact target " + ver}
		}
		return Target{assets.BundleHash(ver), "argocd-local-static-1", name + ":" + ver, root, name, ver, origin, configHash, true}, nil
	}
	for _, sc := range cfg.Scopes {
		if sc.Name == "" || sc.Name == "unassigned" || names[sc.Name] || len(sc.Include) == 0 {
			return Config{}, nil, nil, &Error{"CONFIG_INVALID", "scope name must be unique and include nonempty"}
		}
		names[sc.Name] = true
		for _, g := range sc.Include {
			if err := validateRelativeGlob(g); err != nil {
				return Config{}, nil, nil, err
			}
		}
		tgt, err := makeTarget(sc.Name, sc.TargetVersion)
		if err != nil {
			return Config{}, nil, nil, err
		}
		scopeTargets[sc.Name] = tgt
	}
	for _, g := range cfg.Exclude {
		if err := validateRelativeGlob(g); err != nil {
			return Config{}, nil, nil, err
		}
	}
	implicit := "root"
	if len(cfg.Scopes) > 0 {
		implicit = "unassigned"
	}
	tgt, err := makeTarget(implicit, "")
	if err != nil {
		return Config{}, nil, nil, err
	}
	scopeTargets[implicit] = tgt
	for _, repo := range cfg.Repositories {
		if repo.RepoURL == "" || repo.Path == "" || filepath.IsAbs(repo.Path) || !wt.PathWithin(root, filepath.Join(root, repo.Path)) {
			return Config{}, nil, nil, &Error{"CONFIG_INVALID", "invalid or escaping repository mapping"}
		}
	}
	deprecations := CollectDeprecations(cfg, hasConfig, raw)
	for _, d := range deprecations {
		applog.FromContext(ctx).Debug("workspace config deprecation", "root", root, "code", d.Code, "feature", d.Feature)
	}
	return cfg, scopeTargets, deprecations, nil
}
