package workspace

import (
	"path"
	"strings"
	"testing"
)

func matchRef(pattern, name string) bool {
	if f, _, _ := strings.Cut(pattern, "/"); !strings.ContainsAny(f, "*?[\\") && !strings.HasPrefix(name+"/", f+"/") {
		return false
	}
	ps, ns := strings.Split(pattern, "/"), strings.Split(name, "/")
	var walk func(int, int) bool
	walk = func(i, j int) bool {
		if i == len(ps) {
			return j == len(ns)
		}
		if ps[i] == "**" {
			return walk(i+1, j) || (j < len(ns) && walk(i, j+1))
		}
		seg := ""
		if j < len(ns) {
			seg = ns[j]
		}
		ok, _ := path.Match(ps[i], seg)
		return j < len(ns) && ok && walk(i+1, j+1)
	}
	return walk(0, 0)
}

func TestMatchEquivalence(t *testing.T) {
	patterns := []string{
		"**", "apps/**", "apps/prod/**", "**/*.yaml", "**/*.yml",
		"apps/**/prod/*.yaml", "a/**/b/**/c", "*.yaml", "apps/app.yaml",
		"apps/*/app.yaml", "**/templates/**", "dir/[ab].yaml",
	}
	names := []string{
		"app.yaml", "apps", "apps/app.yaml", "apps/prod", "apps/prod/app.yaml",
		"apps/prod/sub/app.yaml", "apps/staging/app.yml", "other/apps/app.yaml",
		"a/b/c", "a/x/b/y/z/c", "a/x/c", "charts/app/templates/a.yaml",
		"templates/a.yaml", "dir/a.yaml", "dir/c.yaml", "apps2/app.yaml",
	}
	for _, pat := range patterns {
		for _, name := range names {
			got := match(pat, name)
			want := matchRef(pat, name)
			if got != want {
				t.Errorf("match(%q, %q) = %v, want %v", pat, name, got, want)
			}
		}
	}
}
