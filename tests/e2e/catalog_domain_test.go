package e2e_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func sampleResource(kind string) map[string]any {
	appSpec := map[string]any{
		"project":     "",
		"source":      map[string]any{"repoURL": "https://example.com/repo"},
		"destination": map[string]any{"server": "https://kubernetes.default.svc", "namespace": "default"},
	}
	spec := appSpec
	switch kind {
	case "AppProject":
		spec = map[string]any{
			"sourceRepos":  []any{"*"},
			"destinations": []any{map[string]any{"server": "*", "namespace": "*"}},
		}
	case "ApplicationSet":
		spec = map[string]any{
			"generators": []any{map[string]any{"list": map[string]any{"elements": []any{}}}},
			"template":   map[string]any{"metadata": map[string]any{"name": "child"}, "spec": appSpec},
		}
	}
	return map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       kind,
		"metadata":   map[string]any{"name": "sample"},
		"spec":       spec,
	}
}

func deepCloneMap(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func parseSemver3(v string) [3]int {
	parts := strings.Split(v, ".")
	var res [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		res[i], _ = strconv.Atoi(parts[i])
	}
	return res
}

func semverLE3(a, b [3]int) bool {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return true
}

func TestCatalogProvenanceIntegrity(t *testing.T) {
	t.Parallel()
	recordTest(t, "catalog-integrity", nil)

	lockBytes, err := os.ReadFile(filepath.Join(repoRoot, "compat", "catalog.lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var catalog map[string]any
	if err := json.Unmarshal(lockBytes, &catalog); err != nil {
		t.Fatal(err)
	}
	if catalog["ready"] != true || catalog["defaultVersion"] != "auto" {
		t.Fatalf("catalog not ready/auto: ready=%v default=%v", catalog["ready"], catalog["defaultVersion"])
	}

	tagRe := regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	cutoff := catalog["cutoff"].(string)
	majors := map[int]bool{}
	var majorList []int
	for _, m := range catalog["supportedMajors"].([]any) {
		iv := intFromAny(m)
		majors[iv] = true
		majorList = append(majorList, iv)
	}
	newest := parseSemver3(catalog["latestVersion"].(string))
	if !reflect.DeepEqual(majorList, []int{newest[0] - 1, newest[0]}) {
		t.Fatalf("rolling major window mismatch: %v vs latest %s", majorList, catalog["latestVersion"])
	}

	observed := map[string]bool{}
	for _, rawSrc := range catalog["inventorySources"].([]any) {
		src := rawSrc.(map[string]any)
		p := filepath.Join(repoRoot, filepath.FromSlash(src["file"].(string)))
		data, err := os.ReadFile(p)
		if err != nil || sha256Hex(data) != src["sha256"] {
			t.Fatalf("inventory source digest mismatch: %s", src["file"])
		}
		var rows []map[string]any
		if err := json.Unmarshal(data, &rows); err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			tag, _ := row["tag_name"].(string)
			draft, _ := row["draft"].(bool)
			pre, _ := row["prerelease"].(bool)
			pub, _ := row["published_at"].(string)
			if tagRe.MatchString(tag) && !draft && !pre && pub <= cutoff {
				sv := parseSemver3(tag[1:])
				if majors[sv[0]] {
					observed[tag[1:]] = true
				}
			}
		}
	}

	actual := map[string]bool{}
	for _, rawT := range catalog["versions"].([]any) {
		actual[rawT.(map[string]any)["version"].(string)] = true
	}
	for v := range observed {
		if !actual[v] {
			t.Fatalf("missing stable release %s from catalog.lock.json", v)
		}
	}

	refs := map[string]map[string]any{}
	objects := map[string]map[string]any{}
	for _, rawSrc := range catalog["tagSources"].([]any) {
		src := rawSrc.(map[string]any)
		p := filepath.Join(repoRoot, filepath.FromSlash(src["file"].(string)))
		data, err := os.ReadFile(p)
		if err != nil || sha256Hex(data) != src["sha256"] {
			t.Fatalf("tag source digest mismatch: %s", src["file"])
		}
		if src["type"] == "refs" {
			var arr []map[string]any
			if err := json.Unmarshal(data, &arr); err != nil {
				t.Fatal(err)
			}
			for _, row := range arr {
				parts := strings.Split(row["ref"].(string), "/")
				tag := parts[len(parts)-1]
				if tagRe.MatchString(tag) {
					sv := parseSemver3(tag[1:])
					if majors[sv[0]] && semverLE3(sv, newest) {
						refs[tag[1:]] = row["object"].(map[string]any)
					}
				}
			}
		} else {
			var obj map[string]any
			if err := json.Unmarshal(data, &obj); err != nil {
				t.Fatal(err)
			}
			objects[obj["sha"].(string)] = obj["object"].(map[string]any)
		}
	}
	if len(refs) != len(actual) {
		t.Fatalf("tag refs count=%d catalog versions=%d", len(refs), len(actual))
	}

	loaded := map[string][]byte{}
	checkEvidence := func(src map[string]any) []byte {
		lp := src["localPath"].(string)
		if b, ok := loaded[lp]; ok {
			return b
		}
		b, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(lp)))
		if err != nil || sha256Hex(b) != src["sha256"] {
			t.Fatalf("evidence digest mismatch for %s", lp)
		}
		loaded[lp] = b
		return b
	}

	checkedSchemas := map[string]bool{}
	for _, rawT := range catalog["versions"].([]any) {
		target := rawT.(map[string]any)
		ver := target["version"].(string)
		obj := refs[ver]
		seen := map[string]bool{}
		for obj != nil && obj["type"] == "tag" && !seen[obj["sha"].(string)] {
			seen[obj["sha"].(string)] = true
			obj = objects[obj["sha"].(string)]
		}
		if obj == nil || obj["type"] != "commit" || obj["sha"] != target["upstreamCommit"] {
			t.Fatalf("tag commit mismatch for %s", ver)
		}
		for _, rawSrc := range target["sources"].([]any) {
			checkEvidence(rawSrc.(map[string]any))
		}
		for _, rawS := range target["schemas"].([]any) {
			s := rawS.(map[string]any)
			h := s["sha256"].(string)
			if !checkedSchemas[h] {
				if sha256File(t, filepath.Join(repoRoot, filepath.FromSlash(s["path"].(string)))) != h {
					t.Fatalf("schema digest mismatch: %s", s["path"])
				}
				checkedSchemas[h] = true
			}
		}
	}
	for _, rawA := range catalog["autoSchemas"].([]any) {
		a := rawA.(map[string]any)
		if sha256File(t, filepath.Join(repoRoot, filepath.FromSlash(a["path"].(string)))) != a["sha256"] {
			t.Fatalf("auto schema digest mismatch: %s", a["path"])
		}
	}

	// Verify runtime internal/assets/catalog.json equals the exact lock projection.
	runtimeBytes, err := os.ReadFile(filepath.Join(repoRoot, "internal", "assets", "catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	var runtimeCat map[string]any
	if err := json.Unmarshal(runtimeBytes, &runtimeCat); err != nil {
		t.Fatal(err)
	}
	projVersions := make([]any, 0, len(catalog["versions"].([]any)))
	for _, rawT := range catalog["versions"].([]any) {
		tgt := rawT.(map[string]any)
		item := map[string]any{}
		for _, k := range []string{"version", "upstreamCommit", "schemas", "semanticsVerified", "localRules"} {
			if val, ok := tgt[k]; ok {
				item[k] = val
			}
		}
		projVersions = append(projVersions, item)
	}
	projection := map[string]any{
		"product":         catalog["product"],
		"defaultVersion":  catalog["defaultVersion"],
		"latestVersion":   catalog["latestVersion"],
		"supportedMajors": catalog["supportedMajors"],
		"autoSchemas":     catalog["autoSchemas"],
		"ready":           catalog["ready"],
		"versions":        projVersions,
	}
	if !reflect.DeepEqual(runtimeCat, projection) {
		t.Fatalf("embedded runtime catalog differs from compat/catalog.lock.json projection")
	}
}

func TestMultiVersionCatalogAndAuto(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", map[string]any{"short": testing.Short()})

	lockBytes, err := os.ReadFile(filepath.Join(repoRoot, "compat", "catalog.lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var catalog struct {
		Versions []struct {
			Version string `json:"version"`
			Schemas []struct {
				Kind   string `json:"kind"`
				SHA256 string `json:"sha256"`
			} `json:"schemas"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(lockBytes, &catalog); err != nil {
		t.Fatal(err)
	}

	type targetSpec struct {
		version string
		kinds   []string
	}
	var selected []targetSpec
	seenBundles := map[string]bool{}
	for _, v := range catalog.Versions {
		var hashes, kinds []string
		for _, s := range v.Schemas {
			hashes = append(hashes, s.SHA256)
			kinds = append(kinds, s.Kind)
		}
		bundleKey := strings.Join(hashes, ",")
		if testing.Short() && seenBundles[bundleKey] {
			continue
		}
		seenBundles[bundleKey] = true
		selected = append(selected, targetSpec{version: v.Version, kinds: kinds})
	}
	selected = append(selected, targetSpec{version: "", kinds: []string{"Application", "AppProject", "ApplicationSet"}})

	checkTarget := func(spec targetSpec, useSubprocess bool) error {
		ws := t.TempDir()
		if r, err := filepath.EvalSymlinks(ws); err == nil {
			ws = r
		}
		expectations := map[string][]string{}
		for _, kind := range spec.kinds {
			base := sampleResource(kind)
			type subCase struct {
				name  string
				value map[string]any
				want  []string
			}
			subCases := []subCase{{name: "valid", value: base, want: []string{}}}

			invType := deepCloneMap(base)
			switch kind {
			case "Application":
				invType["spec"].(map[string]any)["project"] = 42
			case "AppProject":
				invType["spec"].(map[string]any)["sourceRepos"] = 42
			default:
				invType["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["project"] = 42
			}
			subCases = append(subCases, subCase{name: "type", value: invType, want: []string{"SCHEMA_TYPE"}})

			invReq := deepCloneMap(base)
			switch kind {
			case "Application":
				delete(invReq["spec"].(map[string]any), "destination")
			case "AppProject":
				invReq["spec"].(map[string]any)["roles"] = []any{map[string]any{}}
			default:
				delete(invReq["spec"].(map[string]any), "template")
			}
			subCases = append(subCases, subCase{name: "required", value: invReq, want: []string{"SCHEMA_REQUIRED"}})

			if kind == "Application" {
				invConf := deepCloneMap(base)
				invConf["spec"].(map[string]any)["destination"].(map[string]any)["name"] = "cluster"
				subCases = append(subCases, subCase{name: "conflict", value: invConf, want: []string{"CD_DESTINATION_CONFLICT"}})
			}

			for _, sc := range subCases {
				p := filepath.Join(ws, kind+"-"+sc.name+".yaml")
				b, _ := json.MarshalIndent(sc.value, "", "  ")
				if err := os.WriteFile(p, append(b, '\n'), 0o600); err != nil {
					return err
				}
				expectations[fileURI(p)] = sc.want
			}
		}

		args := []string{"check", "--root", ws, "--format", "json"}
		if spec.version != "" {
			args = append(args, "--target-version", spec.version)
		}
		var ec int
		var stdout []byte
		if useSubprocess {
			ec, stdout, _ = runCLISubprocess(t, "", nil, args...)
		} else {
			ec, stdout, _ = runCLIInProc(args...)
		}
		if ec != 1 {
			return &targetErr{spec.version, fmt.Sprintf("expected exit 1, got %d", ec)}
		}
		var rep map[string]any
		if err := json.Unmarshal(stdout, &rep); err != nil {
			return err
		}
		if rep["analysisComplete"] != true || len(mapSlice(rep["configurationErrors"])) != 0 {
			return &targetErr{spec.version, "incomplete report"}
		}
		if intFromAny(rep["resourcesAnalyzed"]) != len(expectations) {
			return &targetErr{spec.version, "resources dropped"}
		}
		wantVer := spec.version
		if wantVer == "" {
			wantVer = "auto"
		}
		tgts := mapSlice(rep["targets"])
		if len(tgts) != 1 || tgts[0]["version"] != wantVer {
			return &targetErr{spec.version, "wrong resolved target"}
		}
		gotByURI := map[string]map[string]bool{}
		for _, d := range mapSlice(rep["diagnostics"]) {
			if intFromAny(d["severity"]) == 1 {
				u := d["uri"].(string)
				if gotByURI[u] == nil {
					gotByURI[u] = map[string]bool{}
				}
				gotByURI[u][d["code"].(string)] = true
			}
		}
		for uri, want := range expectations {
			var got []string
			for c := range gotByURI[uri] {
				got = append(got, c)
			}
			sort.Strings(got)
			if len(got) == 0 {
				got = []string{}
			}
			if !reflect.DeepEqual(got, want) {
				return &targetErr{spec.version, uri + ": got " + strings.Join(got, ",") + " want " + strings.Join(want, ",")}
			}
		}
		return nil
	}

	// Parallelize across all selected catalog versions (370 in full mode, representatives in -short)
	// while bounding concurrency so per-call CLI checks do not starve against the 5s check deadline
	// under -race or on small CI runners.
	workers := runtime.GOMAXPROCS(0)
	maxWorkers := 4
	if testing.Short() {
		maxWorkers = 2
	}
	if workers > maxWorkers {
		workers = maxWorkers
	}
	if workers < 1 {
		workers = 1
	}
	ch := make(chan targetSpec, len(selected))
	for _, s := range selected {
		ch <- s
	}
	close(ch)
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var errs []error
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for spec := range ch {
				if err := checkTarget(spec, false); err != nil {
					errMu.Lock()
					errs = append(errs, err)
					errMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("multi-version failures (%d): %v", len(errs), errs[0])
	}
	// Spot-check auto mode through the real subprocess binary as well.
	if err := checkTarget(targetSpec{version: "", kinds: []string{"Application", "AppProject", "ApplicationSet"}}, true); err != nil {
		t.Fatalf("subprocess auto spot-check failed: %v", err)
	}

	// Cross-version auto fields (legacy ksonnet, current enabled, impossible combination, unknown warning).
	t.Run("auto-old-new-combination", func(t *testing.T) {
		ws := realTempDir(t)
		type combo struct {
			name   string
			fields map[string]any
			codes  []string
		}
		combos := []combo{
			{"legacy-valid", map[string]any{"source": map[string]any{"repoURL": "x", "ksonnet": map[string]any{"environment": "dev"}}}, []string{}},
			{"legacy-type", map[string]any{"source": map[string]any{"repoURL": "x", "ksonnet": map[string]any{"environment": 42}}}, []string{"SCHEMA_TYPE"}},
			{"current-valid", map[string]any{"syncPolicy": map[string]any{"automated": map[string]any{"enabled": true}}}, []string{}},
			{"current-type", map[string]any{"syncPolicy": map[string]any{"automated": map[string]any{"enabled": "yes"}}}, []string{"SCHEMA_TYPE"}},
			{"impossible-combination", map[string]any{
				"source":     map[string]any{"repoURL": "x", "ksonnet": map[string]any{"environment": "dev"}},
				"syncPolicy": map[string]any{"automated": map[string]any{"enabled": true}},
			}, []string{"SCHEMA_VERSION_COMBINATION"}},
			{"unknown-warning", map[string]any{"mystery": true}, []string{"SCHEMA_UNKNOWN_FIELD"}},
		}
		wantByURI := map[string][]string{}
		for _, kind := range []string{"Application", "ApplicationSet"} {
			for _, c := range combos {
				val := sampleResource(kind)
				var appSpec map[string]any
				if kind == "Application" {
					appSpec = val["spec"].(map[string]any)
				} else {
					appSpec = val["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
				}
				for k, fv := range c.fields {
					appSpec[k] = fv
				}
				prefix := ""
				if kind == "ApplicationSet" {
					prefix = "appset-"
				}
				p := filepath.Join(ws, prefix+c.name+".yaml")
				b, _ := json.Marshal(val)
				if err := os.WriteFile(p, b, 0o600); err != nil {
					t.Fatal(err)
				}
				wantByURI[fileURI(p)] = c.codes
			}
		}
		val := sampleResource("ApplicationSet")
		val["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["source"].(map[string]any)["ksonnet"] = map[string]any{
			"parameters": []any{map[string]any{"name": "missing-value"}},
		}
		p := filepath.Join(ws, "appset-legacy-required.yaml")
		b, _ := json.Marshal(val)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		wantByURI[fileURI(p)] = []string{"SCHEMA_REQUIRED"}

		ec, out, _ := runCLIInProc("check", "--root", ws, "--format", "json")
		if ec != 1 {
			t.Fatalf("auto cross-version exit=%d want=1", ec)
		}
		var rep map[string]any
		if err := json.Unmarshal(out, &rep); err != nil {
			t.Fatal(err)
		}
		gotByURI := map[string][]string{}
		for _, d := range mapSlice(rep["diagnostics"]) {
			u := d["uri"].(string)
			gotByURI[u] = append(gotByURI[u], d["code"].(string))
		}
		for uri, want := range wantByURI {
			got := gotByURI[uri]
			if got == nil {
				got = []string{}
			}
			sort.Strings(got)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: got=%v want=%v", uri, got, want)
			}
		}
	})

	// Auto LSP whole-version completion and hover branch selection.
	t.Run("auto-lsp-completion", func(t *testing.T) {
		ws := realTempDir(t)
		appPath := writeFile(t, ws, "app.yaml", fixtureApp)
		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		const (
			head      = "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: demo}\nspec:\n"
			req       = "  project: \"\"\n  destination: {}\n"
			legacy    = "  source: {repoURL: x, ksonnet: {environment: dev}}\n"
			current   = "  syncPolicy: {automated: {enabled: true}}\n"
			automated = "  syncPolicy:\n    automated:\n      |\n"
			source    = "  source:\n    repoURL: x\n    |\n"
			asHead    = "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata: {name: demo}\nspec:\n  generators: [{list: {elements: []}}]\n  template:\n    metadata: {name: child}\n    spec:\n"
			asReq     = "      project: \"\"\n      destination: {}\n"
			asLegacy  = "      source: {repoURL: x, ksonnet: {environment: dev}}\n"
			asCurrent = "      syncPolicy: {automated: {enabled: true}}\n"
		)
		cases := []struct {
			name      string
			text      string
			labels    []string
			forbidden []string
		}{
			{"legacy-field", head + req + "  source:\n    repoURL: x\n    kson|\n", []string{"ksonnet"}, nil},
			{"current-field", head + req + "  source: {repoURL: x}\n  syncPolicy:\n    automated:\n      ena|\n", []string{"enabled"}, nil},
			{"legacy-selects-whole-version", head + req + legacy + automated, []string{"prune"}, []string{"enabled"}},
			{"current-selects-whole-version", head + req + current + source, []string{"helm"}, []string{"ksonnet"}},
			{"active-legacy-field-excluded", head + req + current + "  source:\n    repoURL: x\n    ksonnet|: {environment: dev}\n", nil, []string{"ksonnet"}},
			{"active-current-field-excluded", head + req + legacy + "  syncPolicy:\n    automated:\n      enabled|: true\n", nil, []string{"enabled"}},
			{"missing-required-still-completes", head + legacy + automated, []string{"prune"}, []string{"enabled"}},
			{"ordinary-type-errors-still-complete", head + "  project: 42\n  destination: {}\n" + strings.Replace(legacy, "environment: dev", "environment: 42", 1) + automated, []string{"prune"}, []string{"enabled"}},
			{"current-type-error-still-selects", head + req + strings.Replace(current, "enabled: true", "enabled: \"yes\"", 1) + source, []string{"helm"}, []string{"ksonnet"}},
			{"array-selects-whole-version", head + req + "  source: {repoURL: x}\n" + automated + "status:\n  history:\n    - source: {repoURL: x, ksonnet: {environment: dev}}\n", []string{"prune"}, []string{"enabled"}},
			{"unknown-sibling-repair", head + req + "  unknown: true\n" + current + source, []string{"helm"}, nil},
			{"conflicting-siblings-repair", head + req + current + "  source:\n    repoURL: x\n    ksonnet: {environment: dev}\n    hel|\n", []string{"helm"}, nil},
			{"appset-legacy-field", asHead + asReq + "      source:\n        repoURL: x\n        kson|\n", []string{"ksonnet"}, nil},
			{"appset-legacy-selects-whole-version", asHead + asReq + asLegacy + "      syncPolicy:\n        automated:\n          |\n", []string{"prune"}, []string{"enabled"}},
			{"appset-current-selects-whole-version", asHead + asReq + asCurrent + "      source:\n        repoURL: x\n        |\n", []string{"helm"}, []string{"ksonnet"}},
		}
		rev := 0
		for _, tc := range cases {
			rev++
			idx := strings.IndexByte(tc.text, '|')
			plain := strings.Replace(tc.text, "|", "", 1)
			if rev == 1 {
				client.Open(appPath, plain, rev)
			} else {
				client.Change(appPath, plain, rev)
			}
			client.WaitDiagnostics(appPath, rev, "workspace")
			resp := client.Request("textDocument/completion", map[string]any{
				"textDocument": map[string]any{"uri": fileURI(appPath)},
				"position":     positionUTF16(plain, idx),
			})
			if resp["error"] != nil {
				t.Fatalf("%s error: %v", tc.name, resp["error"])
			}
			got := map[string]bool{}
			for _, item := range mapSlice(resp["result"]) {
				got[item["label"].(string)] = true
			}
			for _, want := range tc.labels {
				if !got[want] {
					t.Fatalf("%s missing label %q (got=%v)", tc.name, want, got)
				}
			}
			for _, forbid := range tc.forbidden {
				if got[forbid] {
					t.Fatalf("%s has forbidden label %q", tc.name, forbid)
				}
			}
		}
		rev++
		hoverMarked := asHead + asReq + "      source:\n        repoURL: x\n        ksonnet:\n          environ|ment: dev\n"
		idx := strings.IndexByte(hoverMarked, '|')
		plain := strings.Replace(hoverMarked, "|", "", 1)
		client.Change(appPath, plain, rev)
		diags := client.WaitDiagnostics(appPath, rev, "workspace")
		if len(diags) != 0 {
			t.Fatalf("appset-legacy-hover unexpected diags: %v", diags)
		}
		resp := client.Request("textDocument/hover", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appPath)},
			"position":     positionUTF16(plain, idx),
		})
		resMap, _ := resp["result"].(map[string]any)
		val, _ := resMap["contents"].(map[string]any)["value"].(string)
		if !strings.Contains(val, "Type: string") || !strings.Contains(val, "Target: auto") {
			t.Fatalf("appset-legacy-hover unexpected hover: %q", val)
		}
		if code := client.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}
	})
}

type targetErr struct {
	version, msg string
}

func (e *targetErr) Error() string { return e.version + ": " + e.msg }

func TestDomainRulesAndMatrix(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", map[string]any{"fixture": "tests/domain-matrix-cases.json"})

	// 1. Core domain rules + projection/schema boundary cases (domain_e2e + cd3_e2e + helm_source_e2e).
	t.Run("domain-core-and-helm-static", func(t *testing.T) {
		ws := realTempDir(t)
		writeFile(t, ws, ".argocd-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.0.0\"\ncontrolPlaneNamespace: argocd\n")
		writeFile(t, ws, "chart/Chart.yaml", "apiVersion: v2\nname: demo\nversion: 0.1.0\n")
		writeFile(t, ws, "chart/templates/app.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Release.Name }}\nspec:\n  project: 42\n")
		writeFile(t, ws, "plain.yaml", fixtureApp)
		writeFile(t, ws, "project.yaml", fixtureProj)
		ec, out, _ := runCLIInProc("check", "--root", ws, "--format", "json")
		if ec != 0 {
			t.Fatalf("helm-static check exit=%d out=%s", ec, string(out))
		}
		var rep map[string]any
		if err := json.Unmarshal(out, &rep); err != nil {
			t.Fatal(err)
		}
		foundNotEval := false
		for _, ne := range rep["notEvaluated"].([]any) {
			if ne == "unrendered-helm-templates" {
				foundNotEval = true
			}
		}
		if !foundNotEval || rep["analysisComplete"] != true || len(mapSlice(rep["diagnostics"])) != 0 {
			t.Fatalf("helm-static unexpected report: %v", rep)
		}
	})

	// 2. Historical domain-matrix-cases.json across boundary versions (3.0.0, 3.4.12, 3.5.0, 3.5.6).
	rawMatrix, err := os.ReadFile(filepath.Join(repoRoot, "tests", "domain-matrix-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var matrix struct {
		Cases []struct {
			ID          string            `json:"id"`
			Application map[string]any    `json:"application"`
			Project     map[string]any    `json:"project"`
			Config      string            `json:"config"`
			Files       map[string]string `json:"files"`
			Expected    [][]any           `json:"expected"`
			Expected35  [][]any           `json:"expected35"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(rawMatrix, &matrix); err != nil {
		t.Fatal(err)
	}

	versions := []string{"3.0.0", "3.4.12", "3.5.0", "3.5.6"}
	if testing.Short() {
		versions = []string{"3.4.12", "3.5.6"}
	}
	for _, ver := range versions {
		ver := ver
		t.Run("matrix-"+ver, func(t *testing.T) {
			t.Parallel()
			is35 := ver == "3.5.0" || ver == "3.5.6"
			for _, tc := range matrix.Cases {
				ws := realTempDir(t)
				cfg := "schemaVersion: 1\ntargetVersion: \"" + ver + "\"\n"
				if !strings.Contains(tc.Config, "controlPlaneNamespace:") {
					cfg += "controlPlaneNamespace: argocd\n"
				}
				writeFile(t, ws, ".argocd-ls.yaml", cfg+tc.Config)
				appBytes, _ := json.MarshalIndent(tc.Application, "", "  ")
				writeFile(t, ws, "input.yaml", string(appBytes)+"\n")
				if tc.Project != nil {
					projBytes, _ := json.MarshalIndent(tc.Project, "", "  ")
					writeFile(t, ws, "project.yaml", string(projBytes)+"\n")
				}
				for name, body := range tc.Files {
					writeFile(t, ws, name, body)
				}
				want := tc.Expected
				if is35 && tc.Expected35 != nil {
					want = tc.Expected35
				}
				ec, out, _ := runCLIInProc("check", "--root", ws, "--format", "json")
				var rep map[string]any
				if err := json.Unmarshal(out, &rep); err != nil {
					t.Fatalf("%s/%s unmarshal: %v", ver, tc.ID, err)
				}
				if rep["analysisComplete"] != true || len(mapSlice(rep["configurationErrors"])) != 0 {
					t.Fatalf("%s/%s incomplete: %v", ver, tc.ID, rep)
				}
				var gotPairs, wantPairs []string
				hasError := false
				for _, d := range mapSlice(rep["diagnostics"]) {
					gotPairs = append(gotPairs, d["code"].(string)+":"+strconv.Itoa(intFromAny(d["severity"])))
				}
				for _, w := range want {
					sev := intFromAny(w[1])
					if sev == 1 {
						hasError = true
					}
					wantPairs = append(wantPairs, w[0].(string)+":"+strconv.Itoa(sev))
				}
				sort.Strings(gotPairs)
				sort.Strings(wantPairs)
				wantExit := 0
				if hasError {
					wantExit = 1
				}
				if ec != wantExit || !reflect.DeepEqual(gotPairs, wantPairs) {
					t.Fatalf("%s/%s exit=%d wantExit=%d got=%v want=%v", ver, tc.ID, ec, wantExit, gotPairs, wantPairs)
				}
			}
		})
	}

	// 3. Live LSP target-version switching across 3.4.12 <-> 3.5.0 <-> 3.5.6 <-> 3.4.12 (domain_matrix_lsp_e2e).
	t.Run("domain-matrix-lsp-transitions", func(t *testing.T) {
		byID := map[string]struct {
			app        map[string]any
			proj       map[string]any
			expected   [][]any
			expected35 [][]any
		}{}
		for _, tc := range matrix.Cases {
			byID[tc.ID] = struct {
				app        map[string]any
				proj       map[string]any
				expected   [][]any
				expected35 [][]any
			}{tc.Application, tc.Project, tc.Expected, tc.Expected35}
		}
		ws := realTempDir(t)
		cfgText := func(v string) string {
			return "schemaVersion: 1\ntargetVersion: \"" + v + "\"\ncontrolPlaneNamespace: argocd\n"
		}
		cfgPath := writeFile(t, ws, ".argocd-ls.yaml", cfgText("3.0.0"))
		projBytes, _ := json.MarshalIndent(byID["resolved"].proj, "", "  ")
		writeFile(t, ws, "project.yaml", string(projBytes)+"\n")
		initApp, _ := json.MarshalIndent(byID["resolved"].app, "", "  ")
		appPath := writeFile(t, ws, "input.yaml", string(initApp)+"\n")

		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		rev := 1
		client.Open(appPath, string(initApp)+"\n", rev)
		client.WaitDiagnostics(appPath, rev, "workspace")

		transitions := []string{"3.0.0", "3.4.12", "3.5.0", "3.5.6", "3.4.12"}
		selected := []string{"sole-source-ref-version", "invalid-ref-dot", "file-parameter-ref-missing", "appset-dynamic-project-static-conflict", "resolved"}
		for _, target := range transitions {
			writeFile(t, ws, ".argocd-ls.yaml", cfgText(target))
			client.Notify("workspace/didChangeWatchedFiles", map[string]any{
				"changes": []map[string]any{{"uri": fileURI(cfgPath), "type": 2}},
			})
			is35 := target == "3.5.0" || target == "3.5.6"
			for _, name := range selected {
				fx := byID[name]
				rev++
				b, _ := json.MarshalIndent(fx.app, "", "  ")
				text := string(b) + "\n"
				client.Change(appPath, text, rev)
				ds := client.WaitDiagnostics(appPath, rev, "workspace")
				want := fx.expected
				if is35 && fx.expected35 != nil {
					want = fx.expected35
				}
				var gotPairs, wantPairs []string
				for _, d := range ds {
					gotPairs = append(gotPairs, d["code"].(string)+":"+strconv.Itoa(intFromAny(d["severity"])))
				}
				for _, w := range want {
					wantPairs = append(wantPairs, w[0].(string)+":"+strconv.Itoa(intFromAny(w[1])))
				}
				sort.Strings(gotPairs)
				sort.Strings(wantPairs)
				if !reflect.DeepEqual(gotPairs, wantPairs) {
					t.Fatalf("LSP transition %s/%s: got=%v want=%v", target, name, gotPairs, wantPairs)
				}
				if name == "sole-source-ref-version" {
					off := strings.Index(text, "$values") + len("$values")
					params := map[string]any{"textDocument": map[string]any{"uri": fileURI(appPath)}, "position": positionUTF16(text, off)}
					defs := mapSlice(client.Request("textDocument/definition", params)["result"])
					comps := mapSlice(client.Request("textDocument/completion", params)["result"])
					wantCount := 0
					if is35 {
						wantCount = 1
					}
					if len(defs) != wantCount || len(comps) != wantCount {
						t.Fatalf("LSP %s sole-source-ref-version: defs=%d comps=%d want=%d", target, len(defs), len(comps), wantCount)
					}
				}
			}
		}
		if code := client.Close(); code != 0 {
			t.Fatalf("close exit=%d", code)
		}
	})
}
