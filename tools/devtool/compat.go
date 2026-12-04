package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

func parseSemverTuple(v string) ([3]int, error) {
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return [3]int{}, fmt.Errorf("invalid semver %q", v)
	}
	var res [3]int
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			return [3]int{}, err
		}
		res[i] = n
	}
	return res, nil
}

func semverLess(a, b [3]int) bool {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

func semverLE(a, b [3]int) bool {
	return !semverLess(b, a)
}

func orderedObjectKeys(raw json.RawMessage) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, fmt.Errorf("expected JSON object")
	}
	var keys []string
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, ok := kTok.(string)
		if !ok {
			return nil, fmt.Errorf("expected object key string")
		}
		keys = append(keys, k)
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

func buildCompatibilitySchema(variants []map[string]any) (map[string]any, error) {
	definitions := map[string]any{}
	var intern func(any) (any, error)
	intern = func(node any) (any, error) {
		m, ok := node.(map[string]any)
		if !ok {
			return node, nil
		}
		result := make(map[string]any, len(m))
		for k, v := range m {
			result[k] = v
		}
		if _, hasRef := result["$ref"]; hasRef {
			return nil, fmt.Errorf("upstream references require an explicit base-preserving conversion")
		}
		if props, ok := result["properties"].(map[string]any); ok {
			nextProps := make(map[string]any, len(props))
			for name, child := range props {
				inChild, err := intern(child)
				if err != nil {
					return nil, err
				}
				nextProps[name] = inChild
			}
			result["properties"] = nextProps
		}
		for _, kw := range []string{"items", "additionalProperties"} {
			if sub, ok := result[kw].(map[string]any); ok {
				inSub, err := intern(sub)
				if err != nil {
					return nil, err
				}
				result[kw] = inSub
			}
		}
		for _, kw := range []string{"anyOf", "allOf", "oneOf"} {
			if arr, ok := result[kw].([]any); ok {
				nextArr := make([]any, len(arr))
				for i, child := range arr {
					inChild, err := intern(child)
					if err != nil {
						return nil, err
					}
					nextArr[i] = inChild
				}
				result[kw] = nextArr
			}
		}
		if preserve, ok := result["x-kubernetes-preserve-unknown-fields"].(bool); ok && preserve {
			if _, exists := result["additionalProperties"]; !exists {
				result["additionalProperties"] = true
			}
		} else if props, ok := result["properties"].(map[string]any); ok && len(props) > 0 {
			if _, exists := result["additionalProperties"]; !exists {
				result["additionalProperties"] = false
			}
		}
		raw, err := canonicalCompactJSON(result)
		if err != nil {
			return nil, err
		}
		digest := sha256Hex(raw)
		definitions[digest] = result
		return map[string]any{"$ref": "#/$defs/" + digest}, nil
	}

	branches := []any{}
	seenBranch := map[string]bool{}
	for _, src := range variants {
		branch, err := intern(src)
		if err != nil {
			return nil, err
		}
		bMap := branch.(map[string]any)
		ref := bMap["$ref"].(string)
		if !seenBranch[ref] {
			seenBranch[ref] = true
			branches = append(branches, branch)
		}
	}
	return map[string]any{"anyOf": branches, "$defs": definitions}, nil
}

func splitLinesKeepEnds(data []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			lines = append(lines, data[start:i+1])
			start = i + 1
		}
	}
	if start < len(data) {
		lines = append(lines, data[start:])
	}
	return lines
}

func generateCompatibilityMetadata(root string) (map[string]any, error) {
	catalogPath := filepath.Join(root, "internal", "assets", "catalog.json")
	evidencePath := filepath.Join(root, "compat", "rule-evolution.json")
	historicalPath := filepath.Join(root, "compat", "local-rules-sources.json")

	catalogBytes, err := readBoundedRegular(catalogPath, 32*1024*1024)
	if err != nil {
		return nil, err
	}
	evidenceBytes, err := readBoundedRegular(evidencePath, 32*1024*1024)
	if err != nil {
		return nil, err
	}
	historicalBytes, err := readBoundedRegular(historicalPath, 32*1024*1024)
	if err != nil {
		return nil, err
	}

	var catalog map[string]any
	if err := json.Unmarshal(catalogBytes, &catalog); err != nil {
		return nil, err
	}
	var evidence map[string]any
	if err := json.Unmarshal(evidenceBytes, &evidence); err != nil {
		return nil, err
	}
	var historicalRaw struct {
		Versions json.RawMessage `json:"versions"`
	}
	if err := json.Unmarshal(historicalBytes, &historicalRaw); err != nil {
		return nil, err
	}
	histKeys, err := orderedObjectKeys(historicalRaw.Versions)
	if err != nil {
		return nil, err
	}
	var historicalVersions map[string]map[string]any
	if err := json.Unmarshal(historicalRaw.Versions, &historicalVersions); err != nil {
		return nil, err
	}

	// Audit sources independently of schemas.
	catVersions := catalog["versions"].([]any)
	invPairs := make([]any, 0, len(catVersions))
	targets := map[string]map[string]any{}
	versionsList := make([]any, 0, len(catVersions))
	for _, rawRow := range catVersions {
		row := rawRow.(map[string]any)
		ver := row["version"].(string)
		commit := row["upstreamCommit"].(string)
		invPairs = append(invPairs, []any{ver, commit})
		targets[ver] = row
		versionsList = append(versionsList, ver)
	}
	invBytes, err := canonicalCompactJSON(invPairs)
	if err != nil {
		return nil, err
	}
	inventorySHA := sha256Hex(invBytes)
	coverage := evidence["coverage"].(map[string]any)
	if coverage["modeledInventorySHA256"] != inventorySHA {
		return nil, fmt.Errorf("semantic model inventory pins changed; review rule evolution metadata before generating candidate sets")
	}
	historicalSHA := sha256Hex(historicalBytes)
	for ver, hRow := range historicalVersions {
		tRow := targets[ver]
		if tRow == nil || tRow["upstreamCommit"] != hRow["upstreamCommit"] {
			return nil, fmt.Errorf("historical rule source commit differs for %s", ver)
		}
		lr := tRow["localRules"].(map[string]any)
		if lr["provenanceSHA256"] != historicalSHA {
			return nil, fmt.Errorf("historical source evidence identity differs for %s", ver)
		}
	}
	if coverage["historicalSemanticManifestSHA256"] != historicalSHA {
		return nil, fmt.Errorf("historical semantic manifest SHA256 mismatch")
	}

	srcByID := map[string]map[string]any{}
	rawFiles := map[string][]byte{}
	for _, rawSrc := range evidence["sources"].([]any) {
		src := rawSrc.(map[string]any)
		id := src["id"].(string)
		srcByID[id] = src
		ver := src["version"].(string)
		commit := src["commit"].(string)
		if targets[ver]["upstreamCommit"] != commit {
			return nil, fmt.Errorf("boundary source is not catalog-pinned: %s", id)
		}
		wantURL := fmt.Sprintf("https://github.com/argoproj/argo-cd/blob/%s/%s", commit, src["upstreamPath"].(string))
		if src["url"] != wantURL {
			return nil, fmt.Errorf("unexpected semantic source url for %s", id)
		}
		localPath := filepath.Join(root, filepath.FromSlash(src["localPath"].(string)))
		rel, err := filepath.Rel(root, localPath)
		if err != nil || strings.HasPrefix(rel, "..") {
			return nil, fmt.Errorf("semantic source escapes root: %s", id)
		}
		data, err := readBoundedRegular(localPath, 16*1024*1024)
		if err != nil {
			return nil, err
		}
		wantBytes := int(src["bytes"].(float64))
		if len(data) != wantBytes || sha256Hex(data) != src["sha256"] {
			return nil, fmt.Errorf("semantic source bytes changed: %s", id)
		}
		h := sha1.New()
		fmt.Fprintf(h, "blob %d\x00", len(data))
		h.Write(data)
		if hex.EncodeToString(h.Sum(nil)) != src["gitBlobSHA1"] {
			return nil, fmt.Errorf("semantic Git blob differs: %s", id)
		}
		rawFiles[id] = data
	}

	changes := []any{}
	var singleSourceRule map[string]any
	for _, rawRule := range evidence["rules"].([]any) {
		rule := rawRule.(map[string]any)
		if rule["id"] == "single-source-refs" {
			singleSourceRule = rule
		}
		type sampleRec struct {
			version      string
			semver       [3]int
			funcSHAs     []any
			callerSHAs   []any
			schemaSHA256 map[string]any
		}
		samples := map[string]sampleRec{}
		evList, _ := rule["evidence"].([]any)
		for _, rawEntry := range evList {
			entry := rawEntry.(map[string]any)
			srcID := entry["sourceID"].(string)
			src := srcByID[srcID]
			checkFuncs := func(list []any) ([]any, error) {
				out := make([]any, 0, len(list))
				for _, rawFn := range list {
					fn := rawFn.(map[string]any)
					fid := srcID
					if alt, ok := fn["sourceID"].(string); ok && alt != "" {
						fid = alt
					}
					lines := splitLinesKeepEnds(rawFiles[fid])
					startLine := int(fn["startLine"].(float64))
					endLine := int(fn["endLine"].(float64))
					if startLine < 1 || endLine > len(lines) || startLine > endLine {
						return nil, fmt.Errorf("invalid function line range for %s", fn["function"])
					}
					var frag bytes.Buffer
					for _, l := range lines[startLine-1 : endLine] {
						frag.Write(l)
					}
					trimmed := bytes.TrimRight(frag.Bytes(), "\r\n")
					if !bytes.HasPrefix(trimmed, []byte("func ")) || sha256Hex(trimmed) != fn["sha256"] {
						return nil, fmt.Errorf("semantic function/caller changed: %s", fn["function"])
					}
					out = append(out, fn["sha256"].(string))
				}
				return out, nil
			}
			fnList, _ := entry["functions"].([]any)
			callerList, _ := entry["callers"].([]any)
			fSHAs, err := checkFuncs(fnList)
			if err != nil {
				return nil, err
			}
			cSHAs, err := checkFuncs(callerList)
			if err != nil {
				return nil, err
			}
			ver := src["version"].(string)
			sv, err := parseSemverTuple(ver)
			if err != nil {
				return nil, err
			}
			schemaMap := map[string]any{}
			for _, s := range targets[ver]["schemas"].([]any) {
				sm := s.(map[string]any)
				schemaMap[sm["kind"].(string)] = sm["sha256"].(string)
			}
			samples[ver] = sampleRec{version: ver, semver: sv, funcSHAs: fSHAs, callerSHAs: cSHAs, schemaSHA256: schemaMap}
		}
		ordered := make([]sampleRec, 0, len(samples))
		for _, s := range samples {
			ordered = append(ordered, s)
		}
		sort.Slice(ordered, func(i, j int) bool { return semverLess(ordered[i].semver, ordered[j].semver) })
		for i := 0; i+1 < len(ordered); i++ {
			before, after := ordered[i], ordered[i+1]
			var callerChanged any
			if len(before.callerSHAs) > 0 && len(after.callerSHAs) > 0 {
				callerChanged = !reflect.DeepEqual(before.callerSHAs, after.callerSHAs)
			}
			changes = append(changes, map[string]any{
				"ruleId": rule["id"],
				"before": map[string]any{
					"version":        before.version,
					"functionSHA256": before.funcSHAs,
					"callerSHA256":   before.callerSHAs,
					"schemaSHA256":   before.schemaSHA256,
				},
				"after": map[string]any{
					"version":        after.version,
					"functionSHA256": after.funcSHAs,
					"callerSHA256":   after.callerSHAs,
					"schemaSHA256":   after.schemaSHA256,
				},
				"sameSchemas":     reflect.DeepEqual(before.schemaSHA256, after.schemaSHA256),
				"functionChanged": !reflect.DeepEqual(before.funcSHAs, after.funcSHAs),
				"callerChanged":   callerChanged,
			})
		}
	}

	sourceReview := map[string]any{
		"modeledInventorySHA256":            inventorySHA,
		"sourceFilesVerified":               len(srcByID),
		"historicalManifestVersionsBound":   len(historicalVersions),
		"scope":                             "declared boundary samples and historical manifest identity; not an exhaustive controller audit",
		"independentSourceAndSchemaChanges": changes,
	}

	kinds := map[string]any{}
	for _, rawAuto := range catalog["autoSchemas"].([]any) {
		auto := rawAuto.(map[string]any)
		kind := auto["kind"].(string)
		apiVer := auto["apiVersion"].(string)
		autoPath := filepath.Join(root, filepath.FromSlash(auto["path"].(string)))
		autoBytes, err := readBoundedRegular(autoPath, 32*1024*1024)
		if err != nil {
			return nil, err
		}
		if sha256Hex(autoBytes) != auto["sha256"] {
			return nil, fmt.Errorf("auto schema digest mismatch for %s", kind)
		}
		var autoData map[string]any
		if err := json.Unmarshal(autoBytes, &autoData); err != nil {
			return nil, err
		}
		autoDefs := autoData["$defs"].(map[string]any)
		anyOf := autoData["anyOf"].([]any)
		refs := make([]string, 0, len(anyOf))
		branchVersions := map[string][]any{}
		for _, item := range anyOf {
			ref := item.(map[string]any)["$ref"].(string)
			refs = append(refs, ref)
			branchVersions[ref] = []any{}
		}

		type normEntry struct {
			ref      string
			required []string
		}
		normalized := map[string]normEntry{}
		type profKey struct {
			flag     bool
			required string
		}
		profileIdx := map[profKey]int{}
		profiles := []map[string]any{}

		for index, rawTarget := range catVersions {
			target := rawTarget.(map[string]any)
			var exact map[string]any
			for _, rawS := range target["schemas"].([]any) {
				s := rawS.(map[string]any)
				if s["kind"] == kind && s["apiVersion"] == apiVer {
					exact = s
					break
				}
			}
			if exact == nil {
				continue
			}
			exactSHA := exact["sha256"].(string)
			entry, ok := normalized[exactSHA]
			if !ok {
				exactPath := filepath.Join(root, filepath.FromSlash(exact["path"].(string)))
				rawExact, err := readBoundedRegular(exactPath, 32*1024*1024)
				if err != nil {
					return nil, err
				}
				if sha256Hex(rawExact) != exactSHA {
					return nil, fmt.Errorf("exact schema digest mismatch: %s", exact["path"])
				}
				var srcSchema map[string]any
				if err := json.Unmarshal(rawExact, &srcSchema); err != nil {
					return nil, err
				}
				single, err := buildCompatibilitySchema([]map[string]any{srcSchema})
				if err != nil {
					return nil, err
				}
				ref := single["anyOf"].([]any)[0].(map[string]any)["$ref"].(string)
				if _, exists := branchVersions[ref]; !exists {
					return nil, fmt.Errorf("auto branch is not the normalized exact source for %s", kind)
				}
				for dk, dv := range single["$defs"].(map[string]any) {
					if !reflect.DeepEqual(autoDefs[dk], dv) {
						return nil, fmt.Errorf("auto branch $defs mismatch for %s", kind)
					}
				}
				reqList := []string{}
				if kind == "ApplicationSet" {
					node := srcSchema
					for _, seg := range []string{"spec", "template", "spec"} {
						node = node["properties"].(map[string]any)[seg].(map[string]any)
					}
					if rawReq, ok := node["required"].([]any); ok {
						for _, r := range rawReq {
							reqList = append(reqList, r.(string))
						}
						sort.Strings(reqList)
					}
				}
				entry = normEntry{ref: ref, required: reqList}
				normalized[exactSHA] = entry
			}
			branchVersions[entry.ref] = append(branchVersions[entry.ref], index)
			flagVal := false
			if kind != "AppProject" {
				flagVal = target["localRules"].(map[string]any)["singleSourceRefs"].(bool)
			}
			pk := profKey{flag: flagVal, required: strings.Join(entry.required, "\x00")}
			idx, exists := profileIdx[pk]
			if !exists {
				reqAny := make([]any, len(entry.required))
				for i, r := range entry.required {
					reqAny[i] = r
				}
				idx = len(profiles)
				profileIdx[pk] = idx
				profiles = append(profiles, map[string]any{
					"representative":   target["version"].(string),
					"singleSourceRefs": flagVal,
					"templateRequired": reqAny,
					"versions":         []any{},
				})
			}
			profiles[idx]["versions"] = append(profiles[idx]["versions"].([]any), index)
		}

		branchesOut := make([]any, 0, len(refs))
		for _, ref := range refs {
			if len(branchVersions[ref]) == 0 {
				return nil, fmt.Errorf("unmapped auto schema branch: %s", ref)
			}
			branchesOut = append(branchesOut, map[string]any{"ref": ref, "versions": branchVersions[ref]})
		}
		profilesOut := make([]any, len(profiles))
		for i, p := range profiles {
			profilesOut[i] = p
		}
		kinds[kind] = map[string]any{
			"apiVersion":   apiVer,
			"schemaSHA256": auto["sha256"],
			"branches":     branchesOut,
			"profiles":     profilesOut,
		}
	}

	if singleSourceRule == nil {
		return nil, fmt.Errorf("single-source-refs rule missing from compat/rule-evolution.json")
	}
	intervals := singleSourceRule["modeledActiveIntervals"].([]any)
	for _, rawTarget := range catVersions {
		target := rawTarget.(map[string]any)
		verStr := target["version"].(string)
		ver, err := parseSemverTuple(verStr)
		if err != nil {
			return nil, err
		}
		modeled := false
		for _, rawInt := range intervals {
			iv := rawInt.(map[string]any)
			fromV, err := parseSemverTuple(iv["from"].(string))
			if err != nil {
				return nil, err
			}
			thruV, err := parseSemverTuple(iv["through"].(string))
			if err != nil {
				return nil, err
			}
			if semverLE(fromV, ver) && semverLE(ver, thruV) {
				modeled = true
				break
			}
		}
		actualFlag := target["localRules"].(map[string]any)["singleSourceRefs"].(bool)
		if actualFlag != modeled {
			return nil, fmt.Errorf("rule interval/catalog flag differs: %s", verStr)
		}
	}

	histVersionsAny := make([]any, len(histKeys))
	for i, k := range histKeys {
		histVersionsAny[i] = k
	}
	return map[string]any{
		"schemaVersion":            1,
		"catalogSHA256":            sha256Hex(catalogBytes),
		"ruleEvidenceSHA256":       sha256Hex(evidenceBytes),
		"historicalEvidenceSHA256": historicalSHA,
		"evidenceCoverage": map[string]any{
			"historicalReleaseCount":     len(historicalVersions),
			"historicalVersions":         histVersionsAny,
			"boundarySampleVersions":     singleSourceRule["boundarySampleVersions"],
			"allCatalogSemanticsAudited": false,
			"modeledInventorySHA256":     coverage["modeledInventorySHA256"],
			"statement":                  "Profiles describe currently modeled local rule inputs. Historical source records and boundary samples do not prove controller semantics for every catalog release.",
		},
		"versions":     versionsList,
		"kinds":        kinds,
		"sourceReview": sourceReview,
	}, nil
}

func cmdCompatMetadata(args []string) error {
	fs := flag.NewFlagSet("compat-metadata", flag.ContinueOnError)
	checkFlag := fs.Bool("check", false, "verify internal/assets/compatibility.json is up to date")
	rootFlag := fs.String("root", "", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	metadata, err := generateCompatibilityMetadata(root)
	if err != nil {
		return err
	}
	result, err := canonicalCompactJSON(metadata)
	if err != nil {
		return err
	}
	outPath := filepath.Join(root, "internal", "assets", "compatibility.json")
	if *checkFlag {
		existing, err := os.ReadFile(outPath)
		if err != nil || !bytes.Equal(existing, result) {
			return fmt.Errorf("compatibility metadata is stale; run go run -mod=vendor ./tools/devtool compat-metadata")
		}
	} else {
		if err := os.WriteFile(outPath, result, 0o644); err != nil {
			return err
		}
	}
	branches := map[string]int{}
	for kind, rawVal := range metadata["kinds"].(map[string]any) {
		branches[kind] = len(rawVal.(map[string]any)["branches"].([]any))
	}
	out, _ := canonicalCompactJSON(map[string]any{
		"passed":             true,
		"catalogSHA256":      metadata["catalogSHA256"],
		"ruleEvidenceSHA256": metadata["ruleEvidenceSHA256"],
		"sourceReview":       metadata["sourceReview"],
		"schemaBranches":     branches,
	})
	_, _ = os.Stdout.Write(out)
	return nil
}

func cmdNormalizeSchemas(args []string) error {
	fs := flag.NewFlagSet("normalize-schemas", flag.ContinueOnError)
	acceptFlag := fs.String("accept-report", "", "passing bootstrap acceptance report")
	rootFlag := fs.String("root", "", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	lockPath := filepath.Join(root, "compat", "catalog.lock.json")
	lockBytes, err := readBoundedRegular(lockPath, 128*1024*1024)
	if err != nil {
		return err
	}
	var catalog map[string]any
	if err := json.Unmarshal(lockBytes, &catalog); err != nil {
		return err
	}
	catVersions := catalog["versions"].([]any)
	accepted := false
	if *acceptFlag != "" {
		repBytes, err := readBoundedRegular(*acceptFlag, 32*1024*1024)
		if err != nil {
			return err
		}
		var report map[string]any
		if err := json.Unmarshal(repBytes, &report); err != nil {
			return err
		}
		passed, _ := report["passed"].(bool)
		bootstrap, _ := report["bootstrap"].(bool)
		tested := map[string]bool{}
		for _, tv := range report["testedVersions"].([]any) {
			tested[tv.(string)] = true
		}
		want := map[string]bool{}
		for _, rawT := range catVersions {
			want[rawT.(map[string]any)["version"].(string)] = true
		}
		if !passed || !bootstrap || report["catalogSHA256"] != sha256Hex(lockBytes) || !reflect.DeepEqual(tested, want) {
			return fmt.Errorf("acceptance requires a passing, complete bootstrap report for this exact catalog")
		}
		accepted = true
	}

	outDir := filepath.Join(root, "internal", "assets", "schemas")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	writeSchema := func(val map[string]any, api, kind, form string) (map[string]any, error) {
		data, err := canonicalCompactJSON(val)
		if err != nil {
			return nil, err
		}
		digest := sha256Hex(data)
		if err := os.WriteFile(filepath.Join(outDir, digest+".json"), data, 0o644); err != nil {
			return nil, err
		}
		return map[string]any{
			"apiVersion": api,
			"kind":       kind,
			"sha256":     digest,
			"path":       "internal/assets/schemas/" + digest + ".json",
			"format":     form,
			"validated":  false,
		}, nil
	}

	type crdTuple struct {
		api    string
		kind   string
		schema map[string]any
	}
	canonicalSources := map[string][]crdTuple{}
	for _, rawT := range catVersions {
		target := rawT.(map[string]any)
		prev := map[string]bool{}
		if oldSchemas, ok := target["schemas"].([]any); ok {
			for _, rawS := range oldSchemas {
				s := rawS.(map[string]any)
				v, _ := s["validated"].(bool)
				prev[s["sha256"].(string)] = v
			}
		}
		nextSchemas := []any{}
		for _, rawSrc := range target["sources"].([]any) {
			src := rawSrc.(map[string]any)
			sp := src["path"].(string)
			if !strings.HasSuffix(sp, ".yaml") {
				continue
			}
			sHash := src["sha256"].(string)
			tuples, ok := canonicalSources[sHash]
			if !ok {
				rawYAML, err := readBoundedRegular(filepath.Join(root, filepath.FromSlash(src["localPath"].(string))), 64*1024*1024)
				if err != nil {
					return err
				}
				if sha256Hex(rawYAML) != sHash {
					return fmt.Errorf("source digest mismatch: %s", src["localPath"])
				}
				dec := yaml.NewDecoder(bytes.NewReader(rawYAML))
				for {
					var doc map[string]any
					err := dec.Decode(&doc)
					if err == io.EOF {
						break
					}
					if err != nil {
						return err
					}
					if doc == nil || doc["kind"] != "CustomResourceDefinition" {
						continue
					}
					spec := doc["spec"].(map[string]any)
					group := spec["group"].(string)
					if group != "argoproj.io" {
						return fmt.Errorf("unexpected CRD group %q", group)
					}
					kind := spec["names"].(map[string]any)["kind"].(string)
					for _, rawVer := range spec["versions"].([]any) {
						verObj := rawVer.(map[string]any)
						served, _ := verObj["served"].(bool)
						if !served {
							continue
						}
						openAPI := verObj["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
						tuples = append(tuples, crdTuple{
							api:    group + "/" + verObj["name"].(string),
							kind:   kind,
							schema: openAPI,
						})
					}
				}
				if len(tuples) == 0 {
					return fmt.Errorf("no Argo CD CRDs in %s", src["localPath"])
				}
				canonicalSources[sHash] = tuples
			}
			for _, t := range tuples {
				entry, err := writeSchema(t.schema, t.api, t.kind, "canonical-openapi-v3-source")
				if err != nil {
					return err
				}
				if src["origin"] != nil {
					entry["sourceURL"] = src["url"]
				}
				entry["validated"] = prev[entry["sha256"].(string)]
				nextSchemas = append(nextSchemas, entry)
			}
		}
		target["schemas"] = nextSchemas
	}

	type groupKey struct{ api, kind string }
	type orderedGroup struct {
		order []string
		items map[string]map[string]any
	}
	groups := map[groupKey]*orderedGroup{}
	for i := len(catVersions) - 1; i >= 0; i-- {
		target := catVersions[i].(map[string]any)
		for _, rawS := range target["schemas"].([]any) {
			s := rawS.(map[string]any)
			gk := groupKey{s["apiVersion"].(string), s["kind"].(string)}
			g := groups[gk]
			if g == nil {
				g = &orderedGroup{items: map[string]map[string]any{}}
				groups[gk] = g
			}
			h := s["sha256"].(string)
			if _, exists := g.items[h]; !exists {
				raw, err := readBoundedRegular(filepath.Join(root, filepath.FromSlash(s["path"].(string))), 32*1024*1024)
				if err != nil {
					return err
				}
				var decoded map[string]any
				if err := json.Unmarshal(raw, &decoded); err != nil {
					return err
				}
				g.order = append(g.order, h)
				g.items[h] = decoded
			}
		}
	}

	prevAuto := map[string]bool{}
	if oldAuto, ok := catalog["autoSchemas"].([]any); ok {
		for _, rawA := range oldAuto {
			a := rawA.(map[string]any)
			v, _ := a["validated"].(bool)
			prevAuto[a["sha256"].(string)] = v
		}
	}
	gKeys := make([]groupKey, 0, len(groups))
	for k := range groups {
		gKeys = append(gKeys, k)
	}
	sort.Slice(gKeys, func(i, j int) bool {
		if gKeys[i].api != gKeys[j].api {
			return gKeys[i].api < gKeys[j].api
		}
		return gKeys[i].kind < gKeys[j].kind
	})
	autoSchemas := make([]any, 0, len(gKeys))
	for _, gk := range gKeys {
		g := groups[gk]
		variants := make([]map[string]any, len(g.order))
		for i, h := range g.order {
			variants[i] = g.items[h]
		}
		compatSchema, err := buildCompatibilitySchema(variants)
		if err != nil {
			return err
		}
		entry, err := writeSchema(compatSchema, gk.api, gk.kind, "whole-release-anyof-shared-definitions")
		if err != nil {
			return err
		}
		entry["validated"] = prevAuto[entry["sha256"].(string)]
		autoSchemas = append(autoSchemas, entry)
	}
	catalog["autoSchemas"] = autoSchemas
	if accepted {
		for _, rawT := range catVersions {
			t := rawT.(map[string]any)
			t["semanticsVerified"] = true
			for _, rawS := range t["schemas"].([]any) {
				rawS.(map[string]any)["validated"] = true
			}
		}
		for _, rawA := range autoSchemas {
			rawA.(map[string]any)["validated"] = true
		}
	}
	ready := len(catVersions) > 0
	for _, rawT := range catVersions {
		t := rawT.(map[string]any)
		sv, _ := t["semanticsVerified"].(bool)
		if !sv {
			ready = false
		}
		for _, rawS := range t["schemas"].([]any) {
			if v, _ := rawS.(map[string]any)["validated"].(bool); !v {
				ready = false
			}
		}
	}
	for _, rawA := range autoSchemas {
		if v, _ := rawA.(map[string]any)["validated"].(bool); !v {
			ready = false
		}
	}
	catalog["ready"] = ready
	catalog["defaultVersion"] = "auto"

	prettyLock, err := canonicalPrettyJSON(catalog)
	if err != nil {
		return err
	}
	if err := os.WriteFile(lockPath, prettyLock, 0o644); err != nil {
		return err
	}
	runtimeVersions := make([]any, len(catVersions))
	for i, rawT := range catVersions {
		t := rawT.(map[string]any)
		rv := map[string]any{}
		for _, k := range []string{"version", "upstreamCommit", "schemas", "semanticsVerified", "localRules"} {
			if val, exists := t[k]; exists {
				rv[k] = val
			}
		}
		runtimeVersions[i] = rv
	}
	runtimeCatalog := map[string]any{
		"product":         catalog["product"],
		"defaultVersion":  catalog["defaultVersion"],
		"latestVersion":   catalog["latestVersion"],
		"supportedMajors": catalog["supportedMajors"],
		"autoSchemas":     catalog["autoSchemas"],
		"ready":           catalog["ready"],
		"versions":        runtimeVersions,
	}
	runtimeBytes, err := canonicalCompactJSON(runtimeCatalog)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "assets", "catalog.json"), runtimeBytes, 0o644); err != nil {
		return err
	}

	active := map[string]bool{}
	for _, rawT := range catVersions {
		for _, rawS := range rawT.(map[string]any)["schemas"].([]any) {
			active[rawS.(map[string]any)["path"].(string)] = true
		}
	}
	for _, rawA := range autoSchemas {
		active[rawA.(map[string]any)["path"].(string)] = true
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			rel := "internal/assets/schemas/" + e.Name()
			if !active[rel] {
				_ = os.Remove(filepath.Join(outDir, e.Name()))
			}
		}
	}
	return cmdCompatMetadata([]string{"--root", root})
}

func cmdVendorC(args []string) error {
	flags := flag.NewFlagSet("vendor-c", flag.ContinueOnError)
	rootFlag := flags.String("root", "", "repository root")
	if err := flags.Parse(args); err != nil {
		return err
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	specs := []struct {
		module string
		dirs   []string
	}{
		{"github.com/tree-sitter/go-tree-sitter", []string{"src", "include"}},
		{"github.com/lazysnail1024/k8s-crd-toolkit", []string{"yamlview/internal/parser/grammar/tree_sitter"}},
	}
	var records []map[string]any
	for _, spec := range specs {
		cmd := exec.Command("go", "list", "-mod=mod", "-m", "-json", spec.module)
		cmd.Dir = root
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("go list %s failed: %w", spec.module, err)
		}
		var info struct {
			Dir     string `json:"Dir"`
			Version string `json:"Version"`
		}
		if err := json.Unmarshal(out, &info); err != nil {
			return err
		}
		for _, relDir := range spec.dirs {
			srcDir := filepath.Join(info.Dir, filepath.FromSlash(relDir))
			dstDir := filepath.Join(root, "vendor", filepath.FromSlash(spec.module), filepath.FromSlash(relDir))
			var copied []string
			err := filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				rel, err := filepath.Rel(srcDir, p)
				if err != nil {
					return err
				}
				dst := filepath.Join(dstDir, rel)
				if d.IsDir() {
					return os.MkdirAll(dst, 0o755)
				}
				data, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(dst, data, 0o644); err != nil {
					return err
				}
				copied = append(copied, dst)
				return nil
			})
			if err != nil {
				return err
			}
			sort.Strings(copied)
			for _, p := range copied {
				rel, _ := filepath.Rel(root, p)
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				records = append(records, map[string]any{
					"module":  spec.module,
					"version": info.Version,
					"path":    filepath.ToSlash(rel),
					"sha256":  sha256Hex(b),
				})
			}
		}
	}
	recBytes, err := canonicalPrettyJSON(records)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "contracts", "vendor-c-sources.json"), recBytes, 0o644); err != nil {
		return err
	}

	snapBytes, err := readBoundedRegular(filepath.Join(root, "contracts", "toolkit-snapshot.json"), 16*1024*1024)
	if err != nil {
		return err
	}
	var snap struct {
		Module string            `json:"module"`
		Files  map[string]string `json:"files"`
	}
	if err := json.Unmarshal(snapBytes, &snap); err != nil {
		return err
	}
	snapKeys := make([]string, 0, len(snap.Files))
	for k := range snap.Files {
		snapKeys = append(snapKeys, k)
	}
	sort.Strings(snapKeys)
	var checked []map[string]any
	for _, rel := range snapKeys {
		p := filepath.Join(root, "vendor", filepath.FromSlash(snap.Module), filepath.FromSlash(rel))
		b, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) && (rel == "CONTRACT.md" || rel == "go.mod" || rel == "go.sum") {
				continue
			}
			return fmt.Errorf("vendor source missing: %s", rel)
		}
		actual := sha256Hex(b)
		if actual != snap.Files[rel] {
			return fmt.Errorf("vendor content mismatch: %s", rel)
		}
		checked = append(checked, map[string]any{"path": rel, "sha256": actual})
	}
	checkedBytes, err := canonicalPrettyJSON(checked)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "contracts", "vendor-toolkit-sources.json"), checkedBytes, 0o644); err != nil {
		return err
	}

	// Escape CJK runes in vendored golang.org/x/text to keep committed files ASCII.
	tablesPath := filepath.Join(root, "vendor", "golang.org", "x", "text", "internal", "number", "tables.go")
	if b, err := os.ReadFile(tablesPath); err == nil {
		var sb strings.Builder
		for _, r := range string(b) {
			if r >= 0x3400 && r <= 0x9fff {
				fmt.Fprintf(&sb, "\\u%04x", r)
			} else {
				sb.WriteRune(r)
			}
		}
		if err := os.WriteFile(tablesPath, []byte(sb.String()), 0o644); err != nil {
			return err
		}
	}
	numberPath := filepath.Join(root, "vendor", "golang.org", "x", "text", "internal", "number", "number.go")
	if b, err := os.ReadFile(numberPath); err == nil {
		updated := strings.ReplaceAll(string(b), "'\u4e09'", "'\\u4e09'")
		if err := os.WriteFile(numberPath, []byte(updated), 0o644); err != nil {
			return err
		}
	}
	out, _ := canonicalCompactJSON(map[string]any{"copiedFiles": len(records)})
	_, _ = os.Stdout.Write(out)
	return nil
}
