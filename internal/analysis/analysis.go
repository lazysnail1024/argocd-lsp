// Package analysis performs partial local validation without filesystem or LSP I/O.
package analysis

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template/parse"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlvalue"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	yamlv3 "gopkg.in/yaml.v3"
	"sigs.k8s.io/yaml"
)

const (
	maxProjectionNodes, maxApplicationSetExpansionBytes, DefaultSchemaCacheEntries = 100000, 64 << 20, 16
	argoAPIVersion, CompatibilityLabel                                             = "argoproj.io/v1alpha1", "candidates under modeled static constraints"
)

var (
	sourceRefName       = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	sshRepository       = regexp.MustCompile(`^(ssh://)?([^/:]*?)@[^@]+$`)
	fastTemplateMarker  = regexp.MustCompile(`.*{{.*}}.*`)
	projectResourceName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	refusalSteps        = map[string]string{
		"INDEX_INCOMPLETE": "Wait for indexing to finish; if it remains incomplete, correct unavailable or malformed files in this scope.", "AMBIGUOUS_BINDING": "Resolve duplicate or ambiguous definitions in the selected scope, then request the operation again.", "TARGET_UNKNOWN": "Review the intended control-plane namespace and configure it explicitly only when it is known.",
		"AFFECTED_FILE_NOT_OPEN": "Open each listed affected file in the editor, then request the operation again.", "DYNAMIC_REFERENCE": "Use a literal binding or inspect an explicitly rendered manifest; dynamic bindings cannot prove a safe rename.", "STALE_INPUT": "Request the operation again using the current buffer and configuration.",
		"REFERENCE_SCOPE_OPEN": "Review the scope's reference policy; only a scope intentionally declared closed can authorize a cross-resource rename.", "SOURCE_NOT_EDITABLE": "Select a directly editable literal; shared, derived or unmapped source locations cannot be edited safely.", "BINDING_NOT_FOUND": "Select a binding with a unique definition in the selected scope.",
		"NOT_RENAME_TARGET": "Select an Application source ref or an AppProject binding supported by Rename.", "NOT_REFERENCE_TARGET": "Select an Application source ref or an AppProject declaration or reference.", "REFERENCE_COVERAGE_UNKNOWN": "Inspect the reported shared, derived or unknown uses; the available static locations do not prove absence of other uses.",
		"CLIENT_CAPABILITY_MISSING": "Use a client supporting versioned documentChanges for safe edits.", "INPUT_UNAVAILABLE": "Correct the unavailable input or configuration, then request analysis again.", "OUTSIDE_WORKSPACE": "Open the containing folder explicitly in the editor; the server does not scan arbitrary parent folders.",
		"ISOLATED_DOCUMENT": "This file is excluded from the workspace index. Review the exclusion configuration if it should participate in this scope.", "INVALID_NAME": "Choose a valid unused name and request Rename again.", "SEMANTIC_CHANGE": "Resolve the reported semantic conflict before renaming.", "BUILTIN_BINDING": "The default Project has implicit uses; choose a separately declared Project.",
	}
	errAppSetBudget = &projectionError{Code: "INPUT_BUDGET_EXCEEDED", Message: "ApplicationSet template expansion exceeds the node, string, or depth budget (100,000 nodes; 64 MiB strings; depth 256)"}
)

type (
	M               = map[string]any
	valueOrigin     = yamlvalue.Origin
	projectionError = yamlvalue.Error
	Position        struct {
		Line      uint32 `json:"line"`
		Character uint32 `json:"character"`
	}
	Range struct {
		Start Position `json:"start"`
		End   Position `json:"end"`
	}
	Diagnostic struct {
		TargetID string `json:"targetId,omitempty"`
		URI      string `json:"uri"`
		Range    Range  `json:"range"`
		Code     string `json:"code"`
		Source   string `json:"source"`
		Severity int    `json:"severity"`
		Message  string `json:"message"`
	}
	Location struct {
		URI   string `json:"uri"`
		Range Range  `json:"range"`
	}
	Symbol struct {
		Name           string `json:"name"`
		Kind           int    `json:"kind"`
		Range          Range  `json:"range"`
		SelectionRange Range  `json:"selectionRange"`
	}
	TextEdit struct {
		Range   Range  `json:"range"`
		NewText string `json:"newText"`
	}
	Completion struct {
		Label    string   `json:"label"`
		Kind     int      `json:"kind"`
		Detail   string   `json:"detail"`
		TextEdit TextEdit `json:"textEdit"`
	}
	Refusal struct {
		ReasonCode       string     `json:"reasonCode"`
		Message          string     `json:"message"`
		RelatedLocations []Location `json:"relatedLocations"`
		NextStep         string     `json:"nextStep"`
	}
	ProjectCandidate struct {
		Kind      string   `json:"kind"`
		Name      string   `json:"name"`
		Namespace string   `json:"namespace"`
		Location  Location `json:"location"`
		*Refusal
	}
	ProjectRenameTarget struct {
		Range       Range    `json:"range"`
		Placeholder string   `json:"placeholder"`
		URIs        []string `json:"-"`
	}
	DocumentPlan struct {
		Document Document
		Plan     edit.Plan
	}
	Document struct {
		compact           *compactDocument
		appSetExpansion   applicationSetCost
		OverrideOrigins   map[string]yamlview.Node
		ProjectionNodes   int
		Origin            *valueOrigin
		UnknownPaths      map[string]bool
		SchemaData, Value M
		CompiledSchema    *schema.Schema
		Snapshot          source.Snapshot
		Root              yamlview.Node
		Kind, Target      string
	}
	Result struct {
		Documents   []Document
		Diagnostics []Diagnostic
		Incomplete  bool
	}
	preparedSchema struct {
		data     M
		compiled *schema.Schema
	}
	applicationSetIdentity struct {
		uri      source.URI
		revision source.Revision
		span     source.Span
	}
	Analyzer struct {
		cache                        *SchemaCache
		schemas                      map[string]preparedSchema
		projectionNodes, appSetBytes int
		projections                  map[*valueOrigin]bool
		appSetProjections            map[applicationSetIdentity]applicationSetCost
	}
	ParsedFile struct {
		snapshot source.Snapshot
		view     yamlview.View
	}
	projectedValue struct {
		Value                any
		Origin               *valueOrigin
		Nodes                int
		IdentityKnown, Owned bool
	}
	Field struct {
		Path, Candidates []string
		Key              yamlview.Node
	}
	Fix struct {
		Code, Title string
		Plan        edit.Plan
	}
	schemaFlight struct {
		done     chan struct{}
		prepared preparedSchema
		err      error
	}
	schemaCacheEntry struct {
		key      string
		prepared preparedSchema
	}
	SchemaCache struct {
		maxEntries int
		mu         sync.Mutex
		entries    []schemaCacheEntry
		inflight   map[string]*schemaFlight
	}
	CompatibilityAnalyzer struct {
		mu    sync.Mutex
		cache *SchemaCache
	}
	DomainOptions struct {
		Trace                                  io.Writer
		Context                                context.Context
		LocalPaths                             map[string]map[string]bool
		ControlPlaneNamespace, ReferencePolicy string
		Complete                               bool
	}
	RepositoryReference struct{ RepoURL, TargetRevision, Path string }
	applicationSetCost  struct{ nodes, bytes int }
	helmValuePath       struct {
		value any
		path  []string
	}
	Summary struct {
		Documents    []Document
		Facts        index.Facts
		Repositories []RepositoryReference
		Bytes        int
	}
	compactLocation struct {
		span     source.Span
		position Range
		kind     string
	}
	compactDocument struct {
		locations           map[string]compactLocation
		variants            []Document
		templateDiagnostics []Diagnostic
	}
	sourceOccurrence struct {
		path                []string
		value, name         string
		definition, precise bool
		span                source.Span
	}
	projectRenameSite struct {
		document           Document
		path               []string
		name               string
		declaration, exact bool
		span               source.Span
	}
	referenceRecovery struct {
		document Document
		span     source.Span
	}
)

func refuseIf(bad bool, code, msg string, locs ...Location) {
	wt.DoIf(bad, func() { wt.Bail(Refuse(code, msg, locs...)) })
}
func object(v any) M                              { m, _ := v.(M); return m }
func objectSlice(v any) []any                     { s, _ := v.([]any); return s }
func literal(v any) string                        { s, _ := v.(string); return s }
func docURI(d Document) string                    { return string(d.Snapshot.URI()) }
func metaStr(d Document, k string) string         { return literal(object(d.Value["metadata"])[k]) }
func specObj(d Document) M                        { return object(d.Value["spec"]) }
func inSpan(off int, sp source.Span) bool         { return off >= sp.Start && off <= sp.End }
func appendPath(p []string, s ...string) []string { return append(append([]string{}, p...), s...) }
func isOwnedKind(k string) bool {
	return k == "Application" || k == "AppProject" || k == "ApplicationSet"
}
func isOwned(api, k string) bool             { return api == argoAPIVersion && isOwnedKind(k) }
func decodeKey(r string) (k string, ok bool) { return k, yaml.UnmarshalStrict([]byte(r), &k) == nil }
func offsetOf(s source.Snapshot, p Position) (int, error) {
	return s.Offset(source.Position{Line: p.Line, UTF16Column: p.Character})
}
func lineStartOf(text string, off int) int { return strings.LastIndexByte(text[:off], '\n') + 1 }
func isIdentRune(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}
func spanRange(s source.Snapshot, sp source.Span) (Range, bool) {
	a, e1 := s.Position(sp.Start)
	b, e2 := s.Position(sp.End)
	return Range{Position{a.Line, a.UTF16Column}, Position{b.Line, b.UTF16Column}}, e1 == nil && e2 == nil
}
func nodeRange(doc Document, node yamlview.Node) Range {
	r, _ := spanRange(doc.Snapshot, node.Span())
	return r
}
func contains(doc Document, n yamlview.Node, p Position) bool {
	off, e := offsetOf(doc.Snapshot, p)
	return e == nil && inSpan(off, n.Span())
}
func unquoteSpan(raw string, sp source.Span) (string, source.Span, bool) {
	if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') && raw[len(raw)-1] == raw[0] {
		return raw[1 : len(raw)-1], source.Span{Start: sp.Start + 1, End: sp.End - 1}, true
	}
	return raw, sp, false
}
func isSimpleScalar(n yamlview.Node) bool {
	return n.Kind() == yamlview.Scalar && !n.Damaged() && !strings.ContainsAny(n.Raw(), "\r\n") && !strings.Contains(n.Raw(), "{{") && !strings.Contains(n.Raw(), "}}")
}
func (r *Refusal) Error() string { return r.Message }
func Refuse(code, message string, locations ...Location) *Refusal {
	return &Refusal{code, message, wt.Pick(locations != nil, locations, []Location{}), cmp.Or(refusalSteps[code], "Review the reported condition and request the operation again after correcting it.")}
}
func ExplainRefusal(err error) *Refusal {
	r := (*Refusal)(nil)
	return wt.Pick(err == nil, (*Refusal)(nil), wt.Pick(errors.As(err, &r), r, Refuse("INPUT_UNAVAILABLE", fmt.Sprint(err))))
}
func parseView(ctx context.Context, s source.Snapshot, purpose string) (yamlview.View, error) {
	if wt.From(ctx) != nil {
		defer wt.Measure(ctx, "parseCalls", "parseNs")()
		wt.Add(ctx, "parseBytes", int64(len(s.Text())))
		wt.Add(ctx, purpose+"ParseCalls", 1)
	}
	return yamlview.Parse(ctx, s)
}
func traceSq[T any](ctx context.Context, op string, fn func() (T, error)) (T, error) {
	if wt.From(ctx) != nil {
		wt.Add(ctx, "schemaQuery"+op, 1)
		defer wt.Measure(ctx, "schemaQueries", "schemaQueryNs")()
	}
	return fn()
}
func sqLookup(ctx context.Context, s *schema.Schema, p []string, v any) (schemaquery.Result, error) {
	return traceSq(ctx, "Lookup", func() (schemaquery.Result, error) { return schemaquery.Lookup(ctx, s, p, v, schemaquery.Limits{}) })
}
func sqType(ctx context.Context, s *schema.Schema, p []string, v any) (string, error) {
	return traceSq(ctx, "Type", func() (string, error) { return schemaquery.Type(ctx, s, p, v, schemaquery.Limits{}) })
}
func sqValues(ctx context.Context, s *schema.Schema, p []string, v any) ([]any, error) {
	return traceSq(ctx, "Values", func() ([]any, error) { return schemaquery.Values(ctx, s, p, v, schemaquery.Limits{}) })
}
func validateSchema(ctx context.Context, c *schema.Schema, v any) error {
	defer wt.Measure(ctx, "schemaValidations", "schemaValidationNs")()
	return c.Validate(v)
}
func projectValues(ctx context.Context, s source.Snapshot, doc yamlview.Document) (projectedValue, error) {
	return projectValuesWithin(ctx, s, doc, maxProjectionNodes)
}
func projectValuesWithin(ctx context.Context, s source.Snapshot, doc yamlview.Document, allowance int) (projectedValue, error) {
	defer wt.Measure(ctx, "projectionCalls", "projectionNs")()
	p, err := yamlvalue.Project(ctx, s, doc, yamlvalue.Options{MaxNodes: allowance, Fields: []string{"apiVersion", "kind"}})
	api, k := p.Fields["apiVersion"], p.Fields["kind"]
	owned := isOwned(api, k)
	return projectedValue{p.Value, p.Origin, p.Nodes, owned || (api != "" && api != argoAPIVersion) || (k != "" && !isOwnedKind(k)), owned}, err
}
func (doc Document) origin(parts []string) (o valueOrigin) {
	defer wt.CatchStop()
	loc, ok := doc.compactLocation(parts)
	wt.SetStop(&o, ok, valueOrigin{Kind: loc.kind})
	for n := len(parts); n >= 0; n-- {
		node, ok := doc.OverrideOrigins[strings.Join(parts[:n], "/")]
		wt.SetStop(&o, ok, valueOrigin{Node: node, Kind: "derived"})
	}
	prefix := strings.Join(parts, "/") + "/"
	for p, node := range doc.OverrideOrigins {
		wt.SetStop(&o, strings.HasPrefix(p, prefix), valueOrigin{Node: node, Kind: "derived"})
	}
	wt.SetStop(&o, doc.Origin == nil, valueOrigin{Node: locate(doc.Root, parts), Kind: "exact"})
	return doc.Origin.At(parts)
}
func (doc Document) exact(parts []string) bool             { return doc.origin(parts).Kind == "exact" }
func (doc Document) location(parts []string) yamlview.Node { return doc.origin(parts).Node }
func (doc Document) locationMessage(parts []string, msg string) string {
	k := doc.origin(parts).Kind
	return msg + wt.Pick(k == "derived", " (derived YAML value; shown at alias/merge use)", wt.Pick(k == "ambiguous", " (shared anchor value; not an independent edit target)", ""))
}
func (doc Document) originBelow(parts []string) *valueOrigin {
	o := doc.origin(parts)
	return wt.Pick(doc.Origin != nil, &o, nil)
}
func (a *Analyzer) SetSchemaCache(cache *SchemaCache) { a.cache = cache }
func (a *Analyzer) ProjectionNodes() int              { return a.projectionNodes }
func (a *Analyzer) BeginFile() {
	a.projectionNodes, a.projections, a.appSetBytes, a.appSetProjections = 0, nil, 0, nil
}
func (a *Analyzer) ReuseProjections(documents []Document) (ok bool) {
	ok = true
	defer wt.CatchOK(&ok)
	pending, expansions := map[*valueOrigin]int{}, map[applicationSetIdentity]applicationSetCost{}
	for _, doc := range documents {
		gn := doc.ProjectionNodes - doc.appSetExpansion.nodes
		wt.StopIf(gn < 0 || doc.appSetExpansion.nodes < 0 || doc.appSetExpansion.bytes < 0)
		wt.SetIf(doc.Origin != nil && !a.projections[doc.Origin], pending, doc.Origin, gn)
		if doc.appSetExpansion.nodes != 0 || doc.appSetExpansion.bytes != 0 {
			id := applicationSetIdentity{doc.Snapshot.URI(), doc.Snapshot.Revision(), doc.Root.Span()}
			_, seen := a.appSetProjections[id]
			wt.SetIf(!seen, expansions, id, doc.appSetExpansion)
		}
	}
	total, nBytes := a.projectionNodes, a.appSetBytes
	for _, n := range pending {
		wt.StopIf(n > maxProjectionNodes-total)
		total += n
	}
	for _, c := range expansions {
		wt.StopIf(c.nodes > maxProjectionNodes-total || c.bytes > maxApplicationSetExpansionBytes-nBytes)
		total, nBytes = total+c.nodes, nBytes+c.bytes
	}
	wt.Set(&a.projections, a.projections == nil, map[*valueOrigin]bool{})
	wt.Set(&a.appSetProjections, a.appSetProjections == nil, map[applicationSetIdentity]applicationSetCost{})
	for o := range pending {
		a.projections[o] = true
	}
	maps.Copy(a.appSetProjections, expansions)
	a.projectionNodes, a.appSetBytes = total, nBytes
	return true
}
func (a *Analyzer) ReuseSchemas(documents []Document) {
	wt.Set(&a.schemas, a.schemas == nil, map[string]preparedSchema{})
	for _, d := range documents {
		wt.SetIf(d.compact == nil, a.schemas, d.Target+"/"+d.Kind, preparedSchema{d.SchemaData, d.CompiledSchema})
	}
}
func (a *Analyzer) loadSchema(ctx context.Context, target, api, rk string) preparedSchema {
	key := target + "/" + rk
	if prepared, ok := a.schemas[key]; ok {
		wt.Add(ctx, "schemaReuseHits", 1)
		return prepared
	}
	wt.Set(&a.schemas, a.schemas == nil, map[string]preparedSchema{})
	a.schemas[key] = wt.Pick(a.cache != nil, func() preparedSchema { return wt.Must(a.cache.get(ctx, target, api, rk)) }, func() preparedSchema { return wt.Must(loadAndCompileSchema(ctx, target, api, rk)) })()
	return a.schemas[key]
}
func ParseFile(ctx context.Context, s source.Snapshot) (ParsedFile, error) {
	v, err := parseView(ctx, s, "source")
	return ParsedFile{s, v}, err
}
func (a *Analyzer) Analyze(ctx context.Context, s source.Snapshot, target string) (Result, error) {
	parsed, err := ParseFile(ctx, s)
	return wt.Pick(err != nil, func() (Result, error) { return Result{Diagnostics: []Diagnostic{}}, err }, func() (Result, error) { return a.AnalyzeParsed(ctx, parsed, target) })()
}
func (a *Analyzer) AnalyzeParsed(ctx context.Context, parsed ParsedFile, target string) (result Result, err error) {
	s, view := parsed.snapshot, parsed.view
	result = Result{Diagnostics: []Diagnostic{}, Incomplete: len(view.Issues()) > 0}
	defer wt.Catch(&err)
	emit := func(node yamlview.Node, code, msg string) {
		r, ok := spanRange(s, node.Span())
		wt.AppendIf(&result.Diagnostics, ok, Diagnostic{URI: string(s.URI()), Range: r, Code: code, Source: "argocd-ls", Severity: 1, Message: msg})
	}
	for _, doc := range view.Documents() {
		wt.Chk(ctx.Err())
		root, raw, api, rk := doc.Root(), wt.Must(s.Slice(doc.Span())), "", ""
		wt.DoIf(!strings.Contains(raw, "!"), func() { api, rk = ownershipHints(root) })
		hintOwned, foreign := isOwned(api, rk), (api != "" && api != argoAPIVersion) || (rk != "" && !isOwnedKind(rk))
		wt.Set(&result.Incomplete, !foreign && !doc.Complete(), true)
		if foreign || !doc.Complete() {
			continue
		}
		projected, pErr := projectValuesWithin(ctx, s, doc, maxProjectionNodes-a.projectionNodes)
		if pErr != nil {
			wt.Chk(ctx.Err())
			result.Incomplete = result.Incomplete || hintOwned || projected.Owned || !projected.IdentityKnown
			wt.DoIf(hintOwned || projected.Owned, func() { f := pErr.(*projectionError); emit(root, f.Code, f.Message) })
			continue
		}
		value := projected.Value
		if api, rk = literal(object(value)["apiVersion"]), literal(object(value)["kind"]); !isOwned(api, rk) {
			continue
		}
		wt.Chk(ctx.Err())
		expansion := applicationSetCost{}
		if rk == "ApplicationSet" {
			prev := a.appSetProjections[applicationSetIdentity{s.URI(), s.Revision(), root.Span()}]
			exp, eErr := applicationSetExpansion(ctx, object(value), maxProjectionNodes-a.projectionNodes-projected.Nodes+prev.nodes, maxApplicationSetExpansionBytes-a.appSetBytes+prev.bytes)
			if eErr != nil {
				wt.Chk(ctx.Err())
				f := eErr.(*projectionError)
				result.Incomplete = true
				emit(root, f.Code, f.Message)
				continue
			}
			expansion = exp
		}
		prepared, unknownPaths := a.loadSchema(ctx, target, api, rk), map[string]bool{}
		document := Document{ProjectionNodes: projected.Nodes + expansion.nodes, appSetExpansion: expansion, Snapshot: s, Root: root, Value: object(value), Origin: projected.Origin, Kind: rk, Target: target, SchemaData: prepared.data, CompiledSchema: prepared.compiled}
		a.ReuseProjections([]Document{document})
		if document.Value != nil {
			result.Documents = append(result.Documents, document)
			uf, qErr := UnknownFields(ctx, document)
			wt.Set(&result.Incomplete, qErr != nil, true)
			wt.Chk(qErr)
			for _, u := range uf {
				unknownPaths[strings.Join(u.Path, "/")] = true
				result.Diagnostics = append(result.Diagnostics, Diagnostic{URI: string(s.URI()), Range: nodeRange(document, u.Key), Code: "SCHEMA_UNKNOWN_FIELD", Source: "argocd-ls", Severity: 2, Message: document.locationMessage(u.Path, "Field is not declared by this target Schema")})
			}
		}
		if vErr := validateSchema(ctx, prepared.compiled, value); vErr != nil {
			val, ok := vErr.(*schema.ValidationError)
			wt.ChkIf(!ok, vErr)
			wt.DoIf(target == "auto", func() { val = closestVersionError(val, unknownPaths) })
			walkValidationLeaves(val, func(e *schema.ValidationError) {
				switch k := e.ErrorKind.(type) {
				case *kind.AdditionalProperties:
					if target == "auto" {
						wt.Each(k.Properties, func(name string) {
							parts := appendPath(e.InstanceLocation, name)
							wt.Call3(!unknownPaths[strings.Join(parts, "/")], emit, document.location(parts), "SCHEMA_VERSION_COMBINATION", "This field combination is not declared by any supported Argo CD release")
						})
						return
					}
				case *kind.Required:
					wt.Each(k.Missing, func(f string) {
						emit(document.location(e.InstanceLocation), "SCHEMA_REQUIRED", document.locationMessage(e.InstanceLocation, "Missing required field "+strings.Join(appendPath(e.InstanceLocation, f), ".")))
					})
					return
				}
				_, isType := e.ErrorKind.(*kind.Type)
				emit(document.location(e.InstanceLocation), wt.Pick(isType, "SCHEMA_TYPE", "SCHEMA_CONSTRAINT"), document.locationMessage(e.InstanceLocation, e.Error()))
			})
		}
		wt.Chk(ctx.Err())
	}
	return result, nil
}
func walkValidationLeaves(e *schema.ValidationError, fn func(*schema.ValidationError)) {
	wt.Call1(len(e.Causes) == 0, fn, e)
	wt.Each(e.Causes, func(c *schema.ValidationError) { walkValidationLeaves(c, fn) })
}
func closestVersionError(e *schema.ValidationError, unknown map[string]bool) *schema.ValidationError {
	if _, ok := e.ErrorKind.(*kind.AnyOf); ok && len(e.InstanceLocation) == 0 && len(e.Causes) > 0 {
		return slices.MinFunc(e.Causes, func(a, b *schema.ValidationError) int {
			return cmp.Compare(versionErrorScore(a, unknown), versionErrorScore(b, unknown))
		})
	}
	for i, c := range e.Causes {
		e.Causes[i] = closestVersionError(c, unknown)
	}
	return e
}
func versionErrorScore(e *schema.ValidationError, unknown map[string]bool) (total int) {
	walkValidationLeaves(e, func(leaf *schema.ValidationError) {
		switch k := leaf.ErrorKind.(type) {
		case *kind.AdditionalProperties:
			wt.Each(k.Properties, func(name string) {
				total += wt.Pick(unknown[strings.Join(appendPath(leaf.InstanceLocation, name), "/")], 0, 100)
			})
		case *kind.Required:
			total += len(k.Missing)
		default:
			total++
		}
	})
	return total
}
func ownershipHints(n yamlview.Node) (api, rk string) {
	defer wt.CatchStop()
	seen, dup := map[string]bool{}, map[string]bool{}
	for _, m := range n.Members() {
		wt.SetStop2(&api, &rk, m.Key.Kind() != yamlview.Scalar, "", "")
		key, ok := m.Key.Raw(), true
		wt.DoIf(key != "apiVersion" && key != "kind" && key != "metadata" && key != "spec" && key != "status", func() { key, ok = decodeKey(key) })
		wt.SetStop2(&api, &rk, !ok, "", "")
		if key == "apiVersion" || key == "kind" {
			wt.SetIf(seen[key], dup, key, true)
			if !seen[key] {
				v, _ := decodeKey(m.Value.Raw())
				seen[key], api, rk = true, wt.Pick(key == "apiVersion", v, api), wt.Pick(key == "kind", v, rk)
			}
		}
	}
	return wt.Pick(dup["apiVersion"], "", api), wt.Pick(dup["kind"], "", rk)
}
func locate(n yamlview.Node, parts []string) yamlview.Node {
	defer wt.CatchStop()
	for _, part := range parts {
		found := false
		if n.Kind() == yamlview.Mapping {
			for _, m := range n.Members() {
				if k := m.Key.Raw(); k == part || func() bool { dk, ok := decodeKey(k); return ok && dk == part }() {
					n, found = wt.Pick(m.Value.Kind() == yamlview.Empty, m.Key, m.Value), true
					break
				}
			}
		} else if n.Kind() == yamlview.Sequence {
			if i, err := strconv.Atoi(part); err == nil {
				xs := n.Elements()
				wt.DoIf(i >= 0 && i < len(xs), func() { n, found = xs[i], true })
			}
		}
		wt.StopIf(!found)
	}
	return n
}
func NewSchemaCache(maxEntries int) *SchemaCache {
	return &SchemaCache{maxEntries: wt.Pick(maxEntries <= 0, DefaultSchemaCacheEntries, maxEntries), inflight: map[string]*schemaFlight{}}
}
func (c *SchemaCache) moveFront(idx int) schemaCacheEntry {
	e := c.entries[idx]
	copy(c.entries[1:idx+1], c.entries[:idx])
	c.entries[0] = e
	return e
}
func (c *SchemaCache) get(ctx context.Context, target, api, k string) (p preparedSchema, err error) {
	defer wt.Catch(&err)
	wt.Chk(ctx.Err())
	key := cmp.Or(assets.SchemaHash(target, api, k), target+"\x00"+api+"\x00"+k)
	for {
		c.mu.Lock()
		if idx := slices.IndexFunc(c.entries, func(e schemaCacheEntry) bool { return e.key == key }); idx >= 0 {
			entry := c.moveFront(idx)
			c.mu.Unlock()
			wt.Add(ctx, "schemaReuseHits", 1)
			return entry.prepared, nil
		}
		if fl, ok := c.inflight[key]; ok {
			c.mu.Unlock()
			select {
			case <-fl.done:
				wt.Call3(fl.err == nil, wt.Add, ctx, "schemaReuseHits", int64(1))
				wt.SetStop(&p, fl.err == nil, fl.prepared)
				wt.Chk(ctx.Err())
				wt.ChkIf(!errors.Is(fl.err, context.Canceled) && !errors.Is(fl.err, context.DeadlineExceeded), fl.err)
				continue
			case <-ctx.Done():
				return p, ctx.Err()
			}
		}
		fl := &schemaFlight{done: make(chan struct{})}
		c.inflight[key] = fl
		c.mu.Unlock()
		prepared, e := loadAndCompileSchema(ctx, target, api, k)
		c.mu.Lock()
		fl.prepared, fl.err = prepared, e
		delete(c.inflight, key)
		wt.Call2(e == nil, c.insertLocked, key, prepared)
		close(fl.done)
		c.mu.Unlock()
		return prepared, cmp.Or(e, ctx.Err())
	}
}
func (c *SchemaCache) insertLocked(key string, p preparedSchema) {
	if idx := slices.IndexFunc(c.entries, func(e schemaCacheEntry) bool { return e.key == key }); idx >= 0 {
		c.moveFront(idx)
		return
	}
	c.entries = append([]schemaCacheEntry{{key, p}}, c.entries...)
	wt.DoIf(len(c.entries) > c.maxEntries, func() { c.entries = c.entries[:c.maxEntries] })
}
func loadAndCompileSchema(ctx context.Context, target, api, k string) (p preparedSchema, err error) {
	defer wt.Catch(&err)
	data := wt.Must(assets.SchemaDataContext(ctx, target, api, k))
	return preparedSchema{data, wt.Must(assets.CompileSchemaContext(ctx, data))}, nil
}
func UnknownFields(ctx context.Context, doc Document) (fields []Field, err error) {
	fields = []Field{}
	defer wt.Catch(&err)
	var visit func(any, []string)
	visit = func(value any, p []string) {
		defer wt.CatchStop()
		wt.Chk(ctx.Err())
		if items, ok := value.([]any); ok {
			for i, x := range items {
				visit(x, appendPath(p, strconv.Itoa(i)))
			}
			return
		}
		obj, ok := value.(M)
		wt.StopIf(!ok)
		q, props, additional, open := wt.Must(sqLookup(ctx, doc.CompiledSchema, p, doc.Value)), map[string]bool{}, false, false
		for _, node := range q.Nodes {
			wt.StopIf(preservesUnknown(doc.SchemaData, node.Location))
			for name := range node.Properties {
				props[name] = true
			}
			b, _ := node.AdditionalProperties.(bool)
			_, isSchema := node.AdditionalProperties.(*schema.Schema)
			open, additional = open || b || (node.Types != nil && len(node.Properties) == 0 && node.Ref == nil && len(node.AllOf)+len(node.AnyOf)+len(node.OneOf) == 0 && node.AdditionalProperties == nil && slices.Contains(node.Types.ToStrings(), "object")), additional || isSchema
		}
		for key, x := range obj {
			child := appendPath(p, key)
			if props[key] || additional {
				visit(x, child)
			} else if !open && len(props) > 0 {
				origin := doc.origin(child)
				keyNode := wt.Pick(origin.Kind == "derived", origin.Node, origin.Key)
				if origin.Kind != "derived" && doc.Origin == nil {
					wt.Each(locate(doc.Root, p).Members(), func(m yamlview.Member) {
						name, ok := decodeKey(m.Key.Raw())
						wt.Set(&keyNode, ok && name == key && keyNode.Kind() == yamlview.Empty, m.Key)
					})
				}
				cands := []string{}
				if origin.Kind == "exact" && keyNode.Kind() == yamlview.Scalar {
					for name := range props {
						_, exists := obj[name]
						wt.AppendIf(&cands, !exists && (distance(key, name) <= 2 || len(key) >= 3 && strings.HasPrefix(name, key)), name)
					}
				}
				slices.Sort(cands)
				fields = append(fields, Field{child, cands, keyNode})
			}
		}
	}
	visit(doc.Value, nil)
	slices.SortStableFunc(fields, func(a, b Field) int { return cmp.Compare(strings.Join(a.Path, "/"), strings.Join(b.Path, "/")) })
	return fields, nil
}
func preservesUnknown(data M, location string) (ok bool) {
	defer wt.CatchOK(&ok)
	_, frag, _ := strings.Cut(location, "#")
	ptr := wt.ErrStop(url.PathUnescape(frag))
	wt.StopIf(ptr != "" && !strings.HasPrefix(ptr, "/"))
	value := any(data)
	wt.Each(wt.Pick(ptr != "", strings.Split(strings.TrimPrefix(ptr, "/"), "/"), nil), func(part string) {
		value = valueAt(value, []string{strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")})
	})
	preserve, _ := object(value)["x-kubernetes-preserve-unknown-fields"].(bool)
	return preserve
}
func distance(a, b string) int {
	left, right := []rune(a), []rune(b)
	row := make([]int, len(right)+1)
	for j := range row {
		row[j] = j
	}
	for i, x := range left {
		last := row[0]
		row[0] = i + 1
		for j, y := range right {
			row[j+1], last = min(row[j]+1, row[j+1]+1, last+wt.B2i(x != y)), row[j+1]
		}
	}
	return row[len(right)]
}
func (a *CompatibilityAnalyzer) SetSchemaCache(cache *SchemaCache) { a.cache = cache }
func (a *CompatibilityAnalyzer) getCache() *SchemaCache {
	a.mu.Lock()
	defer a.mu.Unlock()
	wt.DoIf(a.cache == nil, func() { a.cache = NewSchemaCache(DefaultSchemaCacheEntries) })
	return a.cache
}
func (a *CompatibilityAnalyzer) Analyze(ctx context.Context, s source.Snapshot) (Result, error) {
	return (&Analyzer{cache: a.getCache()}).Analyze(ctx, s, "auto")
}
func (a *CompatibilityAnalyzer) prepared(ctx context.Context, ver, k string, docs []Document) (p preparedSchema, err error) {
	defer wt.Catch(&err)
	wt.Chk(ctx.Err())
	cache := a.getCache()
	for _, doc := range docs {
		if doc.compact == nil && doc.Target == ver && doc.Kind == k && doc.CompiledSchema != nil {
			wt.Add(ctx, "schemaReuseHits", 1)
			p = preparedSchema{doc.SchemaData, doc.CompiledSchema}
			cache.mu.Lock()
			cache.insertLocked(cmp.Or(assets.SchemaHash(ver, argoAPIVersion, k), ver+"\x00"+argoAPIVersion+"\x00"+k), p)
			cache.mu.Unlock()
			return p, nil
		}
	}
	return cache.get(ctx, ver, argoAPIVersion, k)
}
func (a *CompatibilityAnalyzer) Explain(ctx context.Context, input Result, target, root, scope string, identity M, skipped bool, trace io.Writer) (report M, complete bool, message string, err error) {
	defer wt.Catch(&err)
	meta := wt.Must(assets.CompatibilityIndex())
	complete, resources, unknowns, msgParts := !input.Incomplete, []M{}, []M{}, []string{"Argo CD: " + CompatibilityLabel}
	wt.AppendIf(&unknowns, input.Incomplete, M{"code": "INPUT_INCOMPLETE", "message": "Damaged or bounded input prevented explanation of every resource; any returned resources are independent partial results"})
	wt.AppendIf(&unknowns, skipped, M{"code": "UNRENDERED_HELM_TEMPLATE", "message": "Render this Helm template explicitly before explaining the generated resources"})
	for _, doc := range input.Documents {
		wt.Chk(ctx.Err())
		if len(resources) == 32 {
			complete, unknowns = false, append(unknowns, M{"code": "RESOURCE_LIMIT", "message": "Explanation is limited to 32 resources per request; select a smaller YAML input to explain the remaining resources"})
			break
		}
		res, lines, ce := a.compatResource(ctx, doc, input.Documents, target, meta, trace)
		wt.Chk(ce)
		wt.AppendIf(&msgParts, len(resources) < 5, lines...)
		wt.AppendIf(&msgParts, len(resources) == 5, "Additional resources are available in the structured explanation.")
		resources = append(resources, res)
	}
	wt.AppendIf(&unknowns, len(input.Documents) == 0 && !input.Incomplete, M{"code": "NO_ARGOCD_RESOURCE", "message": "No complete Application, ApplicationSet or AppProject resource was found in this input"})
	wt.AppendIf(&msgParts, !complete, "Input explanation is incomplete; inspect the reported unknowns.")
	msgParts = append(msgParts, fmt.Sprintf("Controller/admission behavior, cross-resource policy and dynamic effects remain unproved. Source evidence covers %d historical releases plus sampled boundaries, not all catalog semantics. Pin an intended target for its ordinary validation results.", meta.EvidenceCoverage.HistoricalReleaseCount))
	return M{"schemaVersion": 1, "label": CompatibilityLabel, "root": root, "scope": scope, "scopeSemantics": "independent-resources", "inputIdentity": identity, "catalog": M{"sha256": meta.CatalogHash, "releaseCount": len(meta.Versions), "compatibilitySHA256": assets.CompatibilityHash(), "ruleEvidenceSHA256": meta.RuleEvidenceHash, "historicalEvidenceSHA256": meta.HistoricalEvidenceHash, "evidenceCoverage": meta.EvidenceCoverage}, "complete": complete, "resources": resources, "unknowns": unknowns, "notEvaluated": []string{"controller-admission-and-runtime", "cross-resource-project-policy", "local-repository-path-existence", "source-hydration", "helm-value-file-expansion", "template-function-availability", "generator-expansion", "dynamic-templatePatch-effects", "unmodeled-release-specific-rules", "CEL"}}, complete, strings.Join(msgParts, "\n"), nil
}
func (a *CompatibilityAnalyzer) compatResource(ctx context.Context, doc Document, docs []Document, target string, meta *assets.CompatibilityMetadata, trace io.Writer) (r M, lines []string, err error) {
	defer wt.Catch(&err)
	wt.Reqf(doc.compact == nil, "compatibility explanation requires an acquired full document")
	idx, ok := meta.Kinds[doc.Kind]
	wt.Reqf(ok, "compatibility kind is absent from metadata")
	auto := wt.Must(a.prepared(ctx, "auto", doc.Kind, docs))
	branches, _ := auto.data["anyOf"].([]any)
	wt.Reqf(len(branches) == len(idx.Branches) && len(auto.compiled.AnyOf) == len(idx.Branches), "whole-schema branch count differs from compatibility metadata")
	relNames := func(ids []int) []string { return wt.Map(ids, func(id int) string { return meta.Versions[id] }) }
	schemaSet, semanticSet, schemaEx, semEx, unknowns, unknownSeen := make([]bool, len(meta.Versions)), make([]bool, len(meta.Versions)), []M{}, []M{}, []M{}, map[Diagnostic]bool{}
	for i, br := range idx.Branches {
		wt.Chk(ctx.Err())
		wt.Reqf(object(branches[i])["$ref"] == br.Ref, "whole-schema branch identity differs from compatibility metadata")
		if e := validateSchema(ctx, auto.compiled.AnyOf[i], doc.Value); e == nil {
			wt.Each(br.Versions, func(id int) { schemaSet[id] = true })
		} else if val, ok := e.(*schema.ValidationError); ok {
			ds, trunc := []Diagnostic{}, false
			walkValidationLeaves(val, func(p *schema.ValidationError) {
				trunc = trunc || len(ds) == 8
				if len(ds) < 8 {
					msg := p.Error()
					wt.DoIf(len(msg) > 1024, func() { msg, trunc = msg[:1024]+"\u2026", true })
					ds = append(ds, diagnostic(doc, p.InstanceLocation, "SCHEMA_CONSTRAINT", 1, msg))
				}
			})
			ex := M{"versions": relNames(br.Versions), "diagnostics": ds}
			wt.SetIf(trunc, ex, "diagnosticsTruncated", any(true))
			schemaEx = append(schemaEx, ex)
		} else {
			wt.Chk(e)
		}
	}
	covered, covMode := []string{"whole-resource-normalized-schema"}, "schema-only"
	wt.Set2(&covMode, &covered, doc.Kind != "AppProject", "current-document-local-static-rules", append(covered, "current-document-local-static-rules", "single-source-refs"))
	wt.AppendIf(&unknowns, doc.Kind == "AppProject", M{"code": "NO_DOCUMENT_LOCAL_RULES", "message": "AppProject policy requires referencing resources; this explanation applies its whole schema without claiming controller or cross-resource policy validation"})
	wt.AppendIf(&covered, doc.Kind == "ApplicationSet", "static-template-patch-required-fields")
	_, hasPatch := specObj(doc)["templatePatch"].(string)
	for _, prof := range idx.Profiles {
		wt.Chk(ctx.Err())
		cand := doc
		cand.Target = prof.Representative
		if doc.Kind == "ApplicationSet" && hasPatch {
			p := wt.Must(a.prepared(ctx, prof.Representative, doc.Kind, docs))
			cand.SchemaData, cand.CompiledSchema = p.data, p.compiled
		}
		errs := []Diagnostic{}
		for _, d := range Domain([]Document{cand}, DomainOptions{Context: ctx}) {
			wt.AppendIf(&errs, d.Severity == 1, d)
			if d.Code == "CD_APPSET_DYNAMIC_FIELD" && !unknownSeen[d] {
				unknownSeen[d] = true
				wt.AppendIf(&unknowns, len(unknowns) < 32, M{"code": d.Code, "message": d.Message, "range": d.Range})
			}
		}
		wt.Each(wt.Pick(len(errs) == 0, prof.Versions, nil), func(id int) { semanticSet[id] = true })
		if len(errs) > 0 {
			ex := M{"versions": relNames(prof.Versions), "diagnostics": errs[:min(len(errs), 16)]}
			wt.SetIf(len(errs) > 16, ex, "diagnosticsTruncated", any(true))
			semEx = append(semEx, ex)
		}
	}
	wt.AppendIf(&unknowns, len(unknownSeen) > 32, M{"code": "UNKNOWN_DETAILS_TRUNCATED", "message": "Only the first 32 dynamic locations are listed; additional dynamic values remain unproved"})
	sc, semc, both := []string{}, []string{}, []string{}
	for i, v := range meta.Versions {
		wt.AppendIf(&sc, schemaSet[i], v)
		wt.AppendIf(&semc, semanticSet[i], v)
		wt.AppendIf(&both, schemaSet[i] && semanticSet[i], v)
	}
	selTarget, name := M{"version": target}, metaStr(doc, "name")
	sumVer := func(v []string) string {
		if len(v) <= 6 {
			return cmp.Or(strings.Join(v, ", "), "none")
		}
		return fmt.Sprintf("%s, \u2026, %s (%d collected releases)", strings.Join(v[:3], ", "), v[len(v)-1], len(v))
	}
	lines = []string{fmt.Sprintf("%s %s: %d schema candidates; %d after modeled local rules. Candidates: %s. Unknown areas: %d.", doc.Kind, name, len(sc), len(both), sumVer(both), len(unknowns))}
	if target != "auto" {
		sOK, mOK := slices.Contains(sc, target), slices.Contains(both, target)
		selTarget["schemaCandidate"], selTarget["modeledCandidate"], lines = sOK, mOK, append(lines, fmt.Sprintf("Selected target %s is a modeled candidate: %t.", target, mOK))
	}
	if len(semEx) > 0 && len(semEx[0]["diagnostics"].([]Diagnostic)) > 0 {
		d := semEx[0]["diagnostics"].([]Diagnostic)[0]
		lines = append(lines, "Excluded at "+sumVer(semEx[0]["versions"].([]string))+": "+d.Code+": "+d.Message)
	} else if len(both) == 0 && len(schemaEx) > 0 && len(schemaEx[0]["diagnostics"].([]Diagnostic)) > 0 {
		lines = append(lines, schemaEx[0]["diagnostics"].([]Diagnostic)[0].Message)
	}
	wt.DoIf(trace != nil, func() {
		fmt.Fprintf(trace, "argocd-compatibility kind=%s schemaBranches=%d semanticProfiles=%d\n", doc.Kind, len(idx.Branches), len(idx.Profiles))
	})
	return M{"kind": doc.Kind, "name": name, "range": nodeRange(doc, doc.Root), "schemaCandidates": sc, "semanticCandidates": semc, "candidates": both, "schemaExclusions": schemaEx, "semanticExclusions": semEx, "coveredRuleIds": covered, "modeledRuleCoverage": covMode, "unknowns": unknowns, "selectedTarget": selTarget}, lines, ctx.Err()
}
func sourceRefsActive(t string, n int) bool { return n > 1 || n == 1 && assets.SingleSourceRefs(t) }
func isDynamicTemplate(v string, g bool) bool {
	return g && strings.Contains(v, "{{") || !g && fastTemplateMarker.MatchString(v)
}
func parseGoTemplate(name, text string) (*parse.Tree, error) {
	t := parse.New(name)
	t.Mode = parse.SkipFuncCheck
	_, err := t.Parse(text, "{{", "}}", map[string]*parse.Tree{})
	return t, err
}
func diagnostic(doc Document, parts []string, code string, sev int, msg string) Diagnostic {
	return Diagnostic{URI: docURI(doc), Range: doc.rangeAt(parts), Code: code, Source: "argocd-ls", Severity: sev, Message: doc.locationMessage(parts, msg)}
}
func eachGenTemplate(spec M, sorted bool, fn func(i int, kind string, tpl M)) {
	for i, gen := range objectSlice(spec["generators"]) {
		m := object(gen)
		keys := slices.Collect(maps.Keys(m))
		wt.Call1(sorted, slices.Sort[[]string], keys)
		wt.Each(keys, func(k string) { wt.Call3(k != "selector", fn, i, k, object(object(m[k])["template"])) })
	}
}
func helmValuePaths(helm M) (out []helmValuePath) {
	for i, v := range objectSlice(helm["valueFiles"]) {
		out = append(out, helmValuePath{v, []string{"valueFiles", strconv.Itoa(i)}})
	}
	for i, v := range objectSlice(helm["fileParameters"]) {
		out = append(out, helmValuePath{object(v)["path"], []string{"fileParameters", strconv.Itoa(i), "path"}})
	}
	return out
}
func effectiveSources(spec M) []any {
	s, one := objectSlice(spec["sources"]), object(spec["source"])
	return wt.Pick(len(s) > 0, s, wt.Pick(one != nil, []any{one}, nil))
}
func effectiveSourcePath(spec M, i int) []string {
	return wt.Pick(len(objectSlice(spec["sources"])) > 0, []string{"spec", "sources", strconv.Itoa(i)}, []string{"spec", "source"})
}
func normalizedRepository(repo string) string {
	repo = strings.ToLower(strings.TrimSpace(repo))
	wt.DoIf(sshRepository.MatchString(repo) && !strings.HasPrefix(repo, "ssh://"), func() { repo = "ssh://" + strings.Replace(repo, ":", "/", 1) })
	p, err := url.Parse(strings.TrimSuffix(repo, ".git"))
	return wt.Pick(err == nil, func() string { return strings.TrimPrefix(p.String(), "ssh://") }, func() string { return "" })()
}
func Domain(documents []Document, options DomainOptions) (diags []Diagnostic) {
	diags, ctx := []Diagnostic{}, cmp.Or(options.Context, context.Background())
	defer wt.Measure(ctx, "domainPasses", "domainNs")()
	defer wt.CatchStop()
	projects, projDocs := map[string][]Document{}, []Document{}
	for _, doc := range documents {
		wt.StopIf(ctx.Err() != nil)
		wt.Add(ctx, "domainResources", 1)
		if doc.Kind == "AppProject" {
			projDocs = append(projDocs, doc)
			wt.DoIf(options.ControlPlaneNamespace == "" || metaStr(doc, "namespace") == options.ControlPlaneNamespace, func() { n := metaStr(doc, "name"); projects[n] = append(projects[n], doc) })
		}
	}
	for _, doc := range documents {
		wt.StopIf(ctx.Err() != nil)
		if doc.Kind == "ApplicationSet" {
			variants, tplDiags := appSetVariants(doc)
			diags = append(diags, tplDiags...)
			for _, d := range Domain(append(slices.Clone(variants), projDocs...), options) {
				d.Message, d.Code = d.Code+": "+d.Message, "CD_APPSET_STATIC_FIELD"
				diags = append(diags, d)
			}
		} else if doc.Kind == "Application" {
			spec, emit := specObj(doc), func(p []string, code string, sev int, msg string) {
				diags = append(diags, diagnostic(doc, p, code, sev, msg))
			}
			if project := literal(spec["project"]); project != "" && options.Complete {
				cands := projects[project]
				switch {
				case options.ControlPlaneNamespace == "":
					emit([]string{"spec", "project"}, "CD_PROJECT_NAMESPACE_UNBOUND", 3, "Local project candidates are available for navigation; project policy and reverse references require an explicit controlPlaneNamespace in .argocd-ls.yaml")
				case len(cands) > 1:
					emit([]string{"spec", "project"}, "CD_PROJECT_AMBIGUOUS", 2, "Multiple AppProject declarations with this name exist in the configured control-plane namespace. Resolve duplicate declarations within this scope before project policy or reverse references can be established.")
				case len(cands) == 0:
					emit([]string{"spec", "project"}, "CD_PROJECT_UNRESOLVED", wt.Pick(options.ReferencePolicy == "closed", 1, 3), "Project is not resolved in this local control-plane scope")
				default:
					diags = append(diags, projectPolicy(doc, cands[0])...)
				}
			}
			dest := object(spec["destination"])
			wt.Call4(literal(dest["name"]) != "" && literal(dest["server"]) != "", emit, []string{"spec", "destination"}, "CD_DESTINATION_CONFLICT", 1, "destination.name and destination.server cannot both identify the target")
			sources, hasSources := spec["sources"].([]any)
			_, hasSrc := spec["source"]
			wt.Call4(hasSources && len(sources) > 0 && hasSrc, emit, []string{"spec", "source"}, "CD_SOURCE_IGNORED", 2, "source is ignored when nonempty sources is supplied")
			wt.Set(&sources, (!hasSources || len(sources) == 0) && object(spec["source"]) != nil, []any{object(spec["source"])})
			refs, unknownRef, srcListCount := map[string]int{}, false, len(objectSlice(spec["sources"]))
			for p := range doc.UnknownPaths {
				unknownRef = unknownRef || (strings.HasPrefix(p, "spec/sources/") && strings.HasSuffix(p, "/ref"))
			}
			wt.Each(sources, func(v any) { wt.IncIf(literal(object(v)["ref"]) != "", refs, literal(object(v)["ref"]), 1) })
			for i, v := range sources {
				wt.StopIf(ctx.Err() != nil)
				src, parts := object(v), effectiveSourcePath(spec, i)
				if lr, known := staticRepositoryReference(doc, src, parts); known && options.Complete {
					cleaned := path.Clean(lr.Path)
					exists, checked := options.LocalPaths[lr.RepoURL+"\x00"+lr.TargetRevision][cleaned]
					wt.Call4(cleaned != ".." && !strings.HasPrefix(cleaned, "../") && !strings.HasPrefix(cleaned, "/") && checked && !exists, emit, appendPath(parts, "path"), "CD_LOCAL_PATH_MISSING", 2, "Path is absent from the explicitly mapped local repository")
				}
				if ref := literal(src["ref"]); ref != "" {
					wt.Call4(refs[ref] > 1, emit, appendPath(parts, "ref"), "CD_SOURCE_REF_DUPLICATE", 1, "Source ref is duplicated within this Application")
					wt.Call4(sourceRefsActive(doc.Target, srcListCount) && (literal(src["chart"]) != "" || !sourceRefName.MatchString(ref)), emit, appendPath(parts, "ref"), "CD_VALUES_REF_INVALID", 1, "Source ref cannot contain a path or be combined with chart")
				}
				wt.Call4(wt.B2i(src["helm"] != nil)+wt.B2i(src["kustomize"] != nil)+wt.B2i(src["ksonnet"] != nil)+wt.B2i(src["directory"] != nil)+wt.B2i(src["plugin"] != nil) > 1, emit, parts, "CD_SOURCE_OPTIONS_CONFLICT", 1, "Only one source generation option may be selected")
				for _, vf := range helmValuePaths(object(src["helm"])) {
					if file := literal(vf.value); file != "" && hasSources && srcListCount > 0 && strings.HasPrefix(file, "$") {
						field, key := appendPath(parts, append([]string{"helm"}, vf.path...)...), strings.SplitN(file[1:], "/", 2)[0]
						soleErr := len(sources) == 1 && refs[key] > 0 && !assets.SingleSourceRefs(doc.Target)
						wt.Call4(soleErr, emit, field, "CD_VERSION_FEATURE", 1, "This target cannot resolve a ref from a sole sources entry; support starts in Argo CD 3.5")
						wt.Call4(!soleErr && refs[key] == 0 && !unknownRef, emit, field, "CD_VALUES_REF_MISSING", 1, "Values path references an undeclared source ref")
					}
				}
			}
		}
	}
	return diags
}
func projectPolicy(app, project Document) []Diagnostic {
	policy, spec, out := specObj(project), specObj(app), []Diagnostic{}
	for _, v := range effectiveSources(spec) {
		if repo := literal(object(v)["repoURL"]); repo != "" {
			match, known := false, true
			for _, a := range objectSlice(policy["sourceRepos"]) {
				s := literal(a)
				match, known = match || s == "*" || normalizedRepository(s) == normalizedRepository(repo), known && s != "" && !strings.HasPrefix(s, "!") && (s == "*" || !strings.ContainsAny(s, "*?[]{}\\"))
			}
			if known && !match {
				out = append(out, diagnostic(app, []string{"spec"}, "CD_PROJECT_POLICY_CONTRADICTION", 2, "Static repository URL is absent from the local Project allow list"))
				break
			}
		}
	}
	dest := object(spec["destination"])
	if server, ns := literal(dest["server"]), literal(dest["namespace"]); server != "" && ns != "" {
		allowed, known := false, true
		for _, e := range objectSlice(policy["destinations"]) {
			item := object(e)
			s, n := literal(item["server"]), literal(item["namespace"])
			known, allowed = known && literal(item["name"]) == "" && s != "" && n != "" && (s == "*" || !strings.ContainsAny(s, "*?[]{}!\\")) && (n == "*" || !strings.ContainsAny(n, "*?[]{}!\\")), allowed || (s == "*" || s == server) && (n == "*" || n == ns)
		}
		wt.AppendIf(&out, known && !allowed, diagnostic(app, []string{"spec", "destination"}, "CD_PROJECT_POLICY_CONTRADICTION", 2, "Static destination is absent from the local Project allow list"))
	}
	return out
}
func RepositoryReferences(ctx context.Context, snapshot source.Snapshot, value M) (refs []RepositoryReference, err error) {
	defer wt.Catch(&err)
	wt.Chk(ctx.Err())
	wt.StopIf(literal(value["apiVersion"]) != argoAPIVersion)
	doc := Document{Snapshot: snapshot, Value: value, Kind: literal(value["kind"])}
	docs := []Document{doc}
	if doc.Kind == "ApplicationSet" {
		wt.Must(applicationSetExpansion(ctx, value, maxProjectionNodes, maxApplicationSetExpansionBytes))
		docs, _ = appSetVariants(doc)
	}
	refs = []RepositoryReference{}
	for _, eff := range docs {
		wt.Chk(ctx.Err())
		if eff.Kind == "Application" {
			spec := specObj(eff)
			for i, v := range effectiveSources(spec) {
				ref, ok := staticRepositoryReference(eff, object(v), effectiveSourcePath(spec, i))
				wt.AppendIf(&refs, ok, ref)
			}
		}
	}
	return refs, ctx.Err()
}
func staticRepositoryReference(doc Document, src M, parts []string) (RepositoryReference, bool) {
	for _, field := range []string{"repoURL", "targetRevision", "path"} {
		if v, present := src[field]; present && v == nil {
			fp := strings.Join(appendPath(parts, field), "/")
			if slices.ContainsFunc(slices.Collect(maps.Keys(doc.UnknownPaths)), func(u string) bool { return fp == u || strings.HasPrefix(fp, u+"/") }) {
				return RepositoryReference{}, false
			}
		}
	}
	ref := RepositoryReference{literal(src["repoURL"]), literal(src["targetRevision"]), literal(src["path"])}
	return ref, ref.RepoURL != "" && ref.Path != "" && !strings.Contains(ref.Path, "{{") && !strings.Contains(ref.RepoURL, "{{") && !strings.Contains(ref.TargetRevision, "{{")
}
func appSet(doc Document) (Document, []Diagnostic) {
	spec := specObj(doc)
	goTemplate, _ := spec["goTemplate"].(bool)
	diags, unknown := []Diagnostic{}, map[string]bool{}
	var walk func(any, []string) any
	walk = func(value any, p []string) any {
		switch v := value.(type) {
		case string:
			if !isDynamicTemplate(v, goTemplate) {
				return v
			}
			wt.SetIf(len(p) > 2 && p[0] == "spec" && p[1] == "template", unknown, strings.Join(p[min(2, len(p)):], "/"), true)
			diags = append(diags, diagnostic(doc, p, "CD_APPSET_DYNAMIC_FIELD", 3, "Template value is dynamic; dependent value checks are not evaluated"))
			var err error
			if goTemplate {
				_, err = parseGoTemplate("field", v)
			} else {
				for _, after, ok := strings.Cut(v, "{{"); ok; _, after, ok = strings.Cut(after, "{{") {
					if _, after, ok = strings.Cut(after, "}}"); !ok {
						err = fmt.Errorf("unclosed template tag")
						break
					}
				}
			}
			wt.AppendIf(&diags, err != nil, diagnostic(doc, p, "CD_APPSET_TEMPLATE_SYNTAX", 1, "Invalid template syntax: "+fmt.Sprint(err)))
			return nil
		case M:
			cp := make(M, len(v))
			for k, x := range v {
				cp[k] = walk(x, appendPath(p, k))
			}
			return cp
		case []any:
			cp := make([]any, len(v))
			for i, x := range v {
				cp[i] = walk(x, appendPath(p, strconv.Itoa(i)))
			}
			return cp
		default:
			return v
		}
	}
	transformed, origins := object(walk(object(spec["template"]), []string{"spec", "template"})), map[string]yamlview.Node{}
	if patch, ok := spec["templatePatch"].(string); ok {
		if _, static := walk(patch, []string{"spec", "templatePatch"}).(string); static {
			var value any
			if err := yaml.UnmarshalStrict([]byte(patch), &value); err != nil || object(value) == nil {
				diags = append(diags, diagnostic(doc, []string{"spec", "templatePatch"}, "CD_APPSET_TEMPLATE_SYNTAX", 1, "Static templatePatch must be a valid YAML object"))
			} else {
				diags = append(diags, applyStaticTemplatePatch(doc, transformed, object(value), origins, unknown)...)
			}
		} else {
			transformed["spec"], unknown["spec"] = M{"project": object(transformed["spec"])["project"]}, true
		}
	}
	return Document{OverrideOrigins: origins, Origin: doc.originBelow([]string{"spec", "template"}), UnknownPaths: unknown, Snapshot: doc.Snapshot, Root: locate(doc.Root, []string{"spec", "template"}), Value: transformed, Kind: "Application", Target: doc.Target}, diags
}
func applyStaticTemplatePatch(doc Document, transformed, patch M, origins map[string]yamlview.Node, unknown map[string]bool) (diags []Diagnostic) {
	defer wt.CatchStop()
	parts, project := []string{"spec", "templatePatch"}, object(transformed["spec"])["project"]
	badSpec := func() bool { ps, ex := patch["spec"]; return ex && ps != nil && object(ps) == nil }()
	if badSpec || patchUnsupported(patch) {
		transformed["spec"], unknown["spec"] = M{"project": project}, true
		return []Diagnostic{diagnostic(doc, parts, wt.Pick(badSpec, "CD_APPSET_TEMPLATE_SYNTAX", "CD_APPSET_DYNAMIC_FIELD"), wt.Pick(badSpec, 1, 3), wt.Pick(badSpec, "Static templatePatch spec must be a YAML object or null", "Patch directives or merged list effects are not evaluated"))}
	}
	mergeTemplate(transformed, patch, nil, origins, locate(doc.Root, parts), true)
	effSpec := wt.Pick(object(transformed["spec"]) != nil, object(transformed["spec"]), M{})
	effSpec["project"], transformed["spec"] = project, effSpec
	delete(origins, "spec/project")
	for field := range unknown {
		if field == "spec/project" {
			continue
		}
		wt.DelIf(valueAt(transformed, strings.Split(field, "/")) != nil, unknown, field)
		for anc := field; unknown[field]; anc = anc[:strings.LastIndexByte(anc, '/')] {
			_, changed := origins[anc]
			wt.DelIf(changed, unknown, field)
			if changed || !strings.Contains(anc, "/") {
				break
			}
		}
	}
	specSchema := doc.CompiledSchema
	wt.Each([]string{"spec", "template", "spec"}, func(name string) { wt.DoIf(specSchema != nil, func() { specSchema = specSchema.Properties[name] }) })
	wt.StopIf(specSchema == nil)
	for _, name := range specSchema.Required {
		_, ok := effSpec[name]
		wt.AppendIf(&diags, !ok, diagnostic(doc, parts, "CD_APPSET_STATIC_FIELD", 1, "SCHEMA_REQUIRED: Static templatePatch removes required Application spec field "+name))
	}
	return diags
}
func mergeTemplate(dst, patch M, prefix []string, origins map[string]yamlview.Node, site yamlview.Node, deletion bool) {
	for key, val := range patch {
		parts := appendPath(prefix, key)
		if items, ok := val.([]any); (!deletion && (ok && len(items) == 0 || val == nil || val == "" || val == false)) || strings.HasPrefix(key, "$") {
			continue
		} else if val == nil && deletion {
			delete(dst, key)
			origins[strings.Join(parts, "/")] = site
		} else if nested, ok := val.(M); ok {
			prior, ok := dst[key].(M)
			wt.DoIf(!ok, func() { prior = M{}; dst[key] = prior })
			mergeTemplate(prior, nested, parts, origins, site, deletion)
		} else {
			dst[key], origins[strings.Join(parts, "/")] = val, site
		}
	}
}
func appSetVariants(doc Document) ([]Document, []Diagnostic) {
	if variants, ds, ok := doc.compactVariants(); ok {
		return variants, ds
	}
	variants, diags := []Document{}, []Diagnostic{}
	eachGenTemplate(specObj(doc), false, func(i int, k string, override M) {
		cand, origins := doc, map[string]yamlview.Node{}
		if len(override) != 0 {
			clone := cloneObject(doc.Value)
			cSpec := object(clone["spec"])
			tpl := object(cSpec["template"])
			wt.DoIf(tpl == nil, func() { tpl = M{}; cSpec["template"] = tpl })
			mergeTemplate(tpl, override, nil, origins, locate(doc.Root, []string{"spec", "generators", strconv.Itoa(i), k, "template"}), false)
			cand.Value = clone
		}
		emb, ds := appSet(cand)
		for p, node := range origins {
			_, replaced := emb.OverrideOrigins[p]
			wt.SetIf(!replaced, emb.OverrideOrigins, p, node)
		}
		variants, diags = append(variants, emb), append(diags, ds...)
	})
	if len(variants) == 0 {
		emb, ds := appSet(doc)
		return []Document{emb}, ds
	}
	return variants, diags
}
func cloneObject(v M) M {
	out := make(M, len(v))
	for k, x := range v {
		m, ok := x.(M)
		out[k] = wt.Pick(ok, func() any { return cloneObject(m) }, func() any { return x })()
	}
	return out
}
func patchUnsupported(v any) bool {
	switch x := v.(type) {
	case M:
		for k, child := range x {
			if strings.HasPrefix(k, "$") || patchUnsupported(child) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(x, func(c any) bool { _, ok := c.(M); return ok })
	}
	return false
}
func checkAppSetCost(cost applicationSetCost, depth, remaining int) {
	wt.ChkIf(depth > 256 || cost.nodes > remaining || cost.bytes > maxApplicationSetExpansionBytes, errAppSetBudget)
}
func applicationSetExpansion(ctx context.Context, value M, remaining, remainingBytes int) (total applicationSetCost, err error) {
	defer wt.Catch(&err)
	wt.Chk(ctx.Err())
	spec := object(value["spec"])
	goTemplate, _ := spec["goTemplate"].(bool)
	base, patchCost := wt.Must(applicationSetValueCost(ctx, spec["template"], false, goTemplate, false, remaining)), applicationSetCost{}
	if patch, ok := spec["templatePatch"].(string); ok {
		patchCost.bytes = len(patch)
		if !isDynamicTemplate(patch, goTemplate) {
			c := wt.Must(applicationSetPatchCost(ctx, patch, remaining))
			patchCost.nodes, patchCost.bytes = patchCost.nodes+c.nodes, patchCost.bytes+c.bytes
		}
	}
	variants, cloned := 0, (*applicationSetCost)(nil)
	admit := func(override M) {
		cost := applicationSetCost{base.nodes + patchCost.nodes, base.bytes + patchCost.bytes}
		if len(override) != 0 {
			if cloned == nil {
				cc := wt.Must(applicationSetValueCost(ctx, value, true, goTemplate, false, remaining))
				cloned = &cc
			}
			rep := wt.Must(applicationSetValueCost(ctx, override, false, goTemplate, true, remaining))
			cost.nodes, cost.bytes = cost.nodes+cloned.nodes+rep.nodes, cost.bytes+rep.bytes
		}
		wt.ChkIf(cost.nodes > remaining-total.nodes || cost.bytes > remainingBytes-total.bytes, errAppSetBudget)
		total.nodes, total.bytes, variants = total.nodes+cost.nodes, total.bytes+cost.bytes, variants+1
		wt.Chk(ctx.Err())
	}
	eachGenTemplate(spec, false, func(_ int, _ string, tpl M) { admit(tpl) })
	wt.Call1(variants == 0, admit, M(nil))
	return total, nil
}
func applicationSetValueCost(ctx context.Context, value any, mapsOnly, goTemplate, originPaths bool, remaining int) (cost applicationSetCost, err error) {
	defer wt.Catch(&err)
	var visit func(any, int, int, bool)
	visit = func(v any, depth, pathBytes int, origin bool) {
		cost.nodes++
		checkAppSetCost(cost, depth, remaining)
		wt.ChkIf(cost.nodes%256 == 0, ctx.Err())
		switch v := v.(type) {
		case M:
			for k, child := range v {
				cost.nodes, cost.bytes = cost.nodes+1, cost.bytes+wt.Pick(mapsOnly, 0, len(k))
				visit(child, depth+1, pathBytes+len(k)+wt.B2i(pathBytes != 0), origin)
			}
		case []any:
			if !mapsOnly {
				cost.bytes += wt.Pick(origin, pathBytes, 0)
				for i, child := range v {
					visit(child, depth+1, pathBytes+1+len(strconv.Itoa(i)), false)
				}
			}
		case string:
			if !mapsOnly {
				cost.bytes += len(v) + wt.Pick(origin, pathBytes, 0)
				wt.Set2(&cost.bytes, &cost.nodes, isDynamicTemplate(v, goTemplate), cost.bytes+2*pathBytes, cost.nodes+depth)
			}
		default:
			cost.bytes += wt.Pick(!mapsOnly && origin, pathBytes, 0)
		}
		checkAppSetCost(cost, depth, remaining)
	}
	visit(value, 0, 0, originPaths)
	return cost, ctx.Err()
}
func applicationSetPatchCost(ctx context.Context, patch string, remaining int) (cost applicationSetCost, err error) {
	defer wt.Catch(&err)
	tree, active := yamlv3.Node{}, map[*yamlv3.Node]bool{}
	wt.SetStop(&err, yamlv3.Unmarshal([]byte(patch), &tree) != nil, ctx.Err())
	var visit func(*yamlv3.Node, int, int, bool)
	visit = func(node *yamlv3.Node, depth, pathBytes int, origin bool) {
		wt.Chk(ctx.Err())
		cost.nodes++
		wt.ChkIf(node == nil || active[node], errAppSetBudget)
		checkAppSetCost(cost, depth, remaining)
		active[node] = true
		defer delete(active, node)
		switch node.Kind {
		case yamlv3.DocumentNode:
			wt.Each(node.Content, func(c *yamlv3.Node) { visit(c, depth+1, pathBytes, origin) })
		case yamlv3.AliasNode:
			visit(node.Alias, depth+1, pathBytes, origin)
		case yamlv3.MappingNode:
			for i := 0; i+1 < len(node.Content); i += 2 {
				before := cost.bytes
				visit(node.Content[i], depth+1, 0, false)
				visit(node.Content[i+1], depth+1, pathBytes+cost.bytes-before+wt.B2i(pathBytes != 0), origin)
			}
		case yamlv3.SequenceNode:
			cost.bytes += wt.Pick(origin, pathBytes, 0)
			for i, c := range node.Content {
				visit(c, depth+1, pathBytes+1+len(strconv.Itoa(i)), false)
			}
		case yamlv3.ScalarNode:
			cost.bytes += len(node.Value) + wt.Pick(origin, pathBytes, 0)
		}
		checkAppSetCost(cost, depth, remaining)
	}
	visit(&tree, 0, 0, true)
	return cost, nil
}
func ProjectKey(ns, n string) index.Key {
	return index.Key("project:" + strconv.Itoa(len(ns)) + ":" + ns + n)
}
func (doc Document) compactLocation(parts []string) (loc compactLocation, ok bool) {
	if doc.compact == nil {
		return loc, false
	}
	for p := strings.Join(parts, "/"); ; p = p[:strings.LastIndexByte(p, '/')] {
		if loc, ok = doc.compact.locations[p]; ok || !strings.Contains(p, "/") {
			return wt.Pick(ok, loc, doc.compact.locations[""]), true
		}
	}
}
func (doc Document) rangeAt(parts []string) Range {
	if loc, ok := doc.compactLocation(parts); ok {
		return loc.position
	}
	return nodeRange(doc, doc.location(parts))
}
func (doc Document) compactVariants() ([]Document, []Diagnostic, bool) {
	if doc.compact == nil || doc.Kind != "ApplicationSet" {
		return nil, nil, false
	}
	return doc.compact.variants, doc.compact.templateDiagnostics, true
}
func Summarize(documents []Document, controlPlaneNamespace string) Summary {
	out, digest, deps, uses, repos := Summary{Bytes: 128}, sha256.New(), map[index.Key]bool{}, map[index.Reference]bool{}, map[RepositoryReference]bool{}
	_ = json.NewEncoder(digest).Encode([]any{controlPlaneNamespace, len(documents)})
	for i, orig := range documents {
		doc := detachDocument(orig)
		out.Documents, out.Bytes = append(out.Documents, doc), out.Bytes+documentSummaryBytes(doc)
		writeDocumentMeaning(digest, doc)
		if name, ns := metaStr(doc, "name"), metaStr(doc, "namespace"); name != "" {
			sel, _ := doc.compactLocation([]string{"metadata", "name"})
			root, _ := doc.compactLocation(nil)
			key := wt.Pick(doc.Kind == "AppProject", ProjectKey(ns, name), index.Key("resource:"+strconv.Itoa(len(doc.Kind))+":"+doc.Kind+string(ProjectKey(ns, name))))
			sym := index.Symbol{ID: index.SymbolID("document:" + strconv.Itoa(i)), Key: key, Name: name, Kind: doc.Kind, Span: root.span, Selection: sel.span}
			out.Facts.Symbols = append(out.Facts.Symbols, sym)
			wt.AppendIf(&out.Facts.Symbols, doc.Kind == "AppProject" && ns != "", index.Symbol{ID: sym.ID + ":any-namespace", Key: ProjectKey("", name), Name: name, Kind: doc.Kind, Span: root.span, Selection: sel.span})
		}
		effective := []Document{doc}
		wt.DoIf(doc.Kind == "ApplicationSet", func() { effective, _, _ = doc.compactVariants() })
		for _, app := range effective {
			if app.Kind != "Application" {
				continue
			}
			spec := specObj(app)
			if project := literal(spec["project"]); project != "" {
				key, exact := ProjectKey(controlPlaneNamespace, project), app.exact([]string{"spec", "project"})
				loc, _ := app.compactLocation([]string{"spec", "project"})
				wt.SetIf(exact, uses, index.Reference{Target: key, Span: loc.span}, true)
				wt.SetIf(!exact, deps, key, true)
			}
			for j, v := range effectiveSources(spec) {
				ref, ok := staticRepositoryReference(app, object(v), effectiveSourcePath(spec, j))
				wt.SetIf(ok, repos, ref, true)
			}
		}
	}
	for u := range uses {
		out.Facts.References = append(out.Facts.References, u)
		delete(deps, u.Target)
	}
	slices.SortFunc(out.Facts.References, func(a, b index.Reference) int {
		return cmp.Or(cmp.Compare(a.Target, b.Target), cmp.Compare(a.Span.Start, b.Span.Start), cmp.Compare(a.Span.End, b.Span.End))
	})
	out.Facts.Dependencies, out.Repositories = slices.Sorted(maps.Keys(deps)), slices.Collect(maps.Keys(repos))
	slices.SortFunc(out.Repositories, func(a, b RepositoryReference) int {
		return cmp.Or(cmp.Compare(a.RepoURL, b.RepoURL), cmp.Compare(a.TargetRevision, b.TargetRevision), cmp.Compare(a.Path, b.Path))
	})
	copy(out.Facts.SemanticDigest[:], digest.Sum(nil))
	wt.Each(out.Facts.Symbols, func(s index.Symbol) { out.Bytes += 192 + len(s.ID) + len(s.Key) + len(s.Name) + len(s.Kind) })
	wt.Each(out.Facts.References, func(u index.Reference) { out.Bytes += 64 + len(u.Target) })
	wt.Each(out.Facts.Dependencies, func(k index.Key) { out.Bytes += 32 + len(k) })
	wt.Each(out.Repositories, func(r RepositoryReference) { out.Bytes += 96 + len(r.RepoURL) + len(r.TargetRevision) + len(r.Path) })
	return out
}
func detachDocument(orig Document) Document {
	if orig.compact != nil {
		return orig
	}
	snap, _ := source.New(source.URI(strings.Clone(docURI(orig))), orig.Snapshot.Revision(), "")
	doc := Document{Snapshot: snap, Kind: strings.Clone(orig.Kind), Target: strings.Clone(orig.Target), Value: summaryFields(orig.Value, "apiVersion", "kind"), compact: &compactDocument{locations: map[string]compactLocation{}}}
	wt.SetIf(object(orig.Value["metadata"]) != nil, doc.Value, "metadata", any(summaryFields(object(orig.Value["metadata"]), "name", "namespace")))
	if len(orig.UnknownPaths) > 0 {
		doc.UnknownPaths = make(map[string]bool, len(orig.UnknownPaths))
		for p, u := range orig.UnknownPaths {
			doc.UnknownPaths[strings.Clone(p)] = u
		}
	}
	remember := func(parts ...string) {
		o := orig.origin(parts)
		doc.compact.locations[strings.Join(parts, "/")] = compactLocation{o.Node.Span(), orig.rangeAt(parts), strings.Clone(o.Kind)}
	}
	wt.Each([][]string{nil, {"metadata", "name"}, {"metadata", "namespace"}}, func(p []string) { remember(p...) })
	spec := specObj(orig)
	switch orig.Kind {
	case "AppProject":
		policy := M{}
		sr, ok1 := spec["sourceRepos"].([]any)
		wt.SetIf(ok1, policy, "sourceRepos", any(wt.Map(sr, summaryScalar)))
		if xs, ok := spec["destinations"].([]any); ok {
			policy["destinations"] = wt.Map(xs, func(e any) any {
				return wt.Pick[any](object(e) != nil, summaryFields(object(e), "name", "server", "namespace"), nil)
			})
		}
		doc.Value["spec"] = policy
	case "Application":
		val := summaryFields(spec, "project")
		wt.SetIf(object(spec["destination"]) != nil, val, "destination", any(summaryFields(object(spec["destination"]), "name", "server", "namespace")))
		raw, ok1 := spec["source"]
		wt.SetIf(ok1, val, "source", compactSource(raw))
		xs, ok2 := spec["sources"].([]any)
		wt.SetIf(ok2, val, "sources", any(wt.Map(xs, compactSource)))
		doc.Value["spec"] = val
		wt.Each([][]string{{"spec"}, {"spec", "project"}, {"spec", "destination"}, {"spec", "source"}}, func(p []string) { remember(p...) })
		for i, raw := range effectiveSources(val) {
			parts := effectiveSourcePath(val, i)
			wt.Each([][]string{parts, appendPath(parts, "ref"), appendPath(parts, "path")}, func(p []string) { remember(p...) })
			wt.Each(helmValuePaths(object(object(raw)["helm"])), func(f helmValuePath) { remember(appendPath(parts, append([]string{"helm"}, f.path...)...)...) })
		}
	case "ApplicationSet":
		variants, ds := appSetVariants(orig)
		doc.compact.variants = wt.Map(variants, detachDocument)
		doc.compact.templateDiagnostics = wt.Map(ds, func(d Diagnostic) Diagnostic {
			d.URI, d.TargetID, d.Code, d.Source, d.Message = strings.Clone(d.URI), strings.Clone(d.TargetID), strings.Clone(d.Code), strings.Clone(d.Source), strings.Clone(d.Message)
			return d
		})
	}
	return doc
}
func compactSource(value any) any {
	src := object(value)
	if src == nil {
		return summaryScalar(value)
	}
	out := summaryFields(src, "repoURL", "targetRevision", "path", "chart", "ref", "helm", "kustomize", "ksonnet", "directory", "plugin")
	if helm := object(src["helm"]); helm != nil {
		val := M{}
		vf, ok1 := helm["valueFiles"].([]any)
		wt.SetIf(ok1, val, "valueFiles", any(wt.Map(vf, summaryScalar)))
		fp, ok2 := helm["fileParameters"].([]any)
		wt.SetIf(ok2, val, "fileParameters", any(wt.Map(fp, func(f any) any { return summaryFields(object(f), "path") })))
		out["helm"] = val
	}
	return out
}
func summaryFields(v M, names ...string) M {
	out := M{}
	wt.Each(names, func(n string) { x, ok := v[n]; wt.SetIf(ok, out, n, summaryScalar(x)) })
	return out
}
func summaryScalar(v any) any {
	s, ok := v.(string)
	return wt.Pick[any](ok, strings.Clone(s), wt.Pick[any](v == nil, nil, true))
}
func writeDocumentMeaning(digest hash.Hash, doc Document) {
	enc := json.NewEncoder(digest)
	_ = enc.Encode([]any{doc.Kind, doc.Target, doc.Value, doc.UnknownPaths})
	_ = enc.Encode([]int{len(doc.compact.locations), len(doc.compact.variants), len(doc.compact.templateDiagnostics)})
	wt.Each(slices.Sorted(maps.Keys(doc.compact.locations)), func(p string) { _ = enc.Encode([]string{p, doc.compact.locations[p].kind}) })
	variants := wt.Map(doc.compact.variants, func(v Document) [32]byte { c := sha256.New(); writeDocumentMeaning(c, v); return [32]byte(c.Sum(nil)) })
	slices.SortFunc(variants, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
	_ = enc.Encode(variants)
	ds := wt.Map(doc.compact.templateDiagnostics, func(d Diagnostic) string {
		b, _ := json.Marshal([]any{d.TargetID, d.Code, d.Severity, d.Message})
		return string(b)
	})
	slices.Sort(ds)
	_ = enc.Encode(ds)
}
func documentSummaryBytes(doc Document) int {
	n := 768 + len(doc.Snapshot.URI()) + len(doc.Kind) + len(doc.Target) + summaryValueBytes(doc.Value)
	for p := range doc.UnknownPaths {
		n += 64 + len(p)
	}
	for p, loc := range doc.compact.locations {
		n += 128 + len(p) + len(loc.kind)
	}
	wt.Each(doc.compact.variants, func(v Document) { n += documentSummaryBytes(v) })
	wt.Each(doc.compact.templateDiagnostics, func(d Diagnostic) {
		n += 192 + len(d.URI) + len(d.TargetID) + len(d.Code) + len(d.Source) + len(d.Message)
	})
	return n
}
func summaryValueBytes(v any) (n int) {
	switch x := v.(type) {
	case M:
		n = 64
		for k, c := range x {
			n += 96 + len(k) + summaryValueBytes(c)
		}
	case []any:
		n = 32 + len(x)*24
		wt.Each(x, func(c any) { n += summaryValueBytes(c) })
	case string:
		return 16 + len(x)
	default:
		return 16
	}
	return n
}
func eachSourceRef(doc Document, fn func(p []string, val string, def bool)) {
	for i, v := range objectSlice(specObj(doc)["sources"]) {
		src, prefix := object(v), []string{"spec", "sources", strconv.Itoa(i)}
		fn(appendPath(prefix, "ref"), literal(src["ref"]), true)
		wt.Each(helmValuePaths(object(src["helm"])), func(u helmValuePath) {
			fn(appendPath(prefix, append([]string{"helm"}, u.path...)...), literal(u.value), false)
		})
	}
}
func Symbols(documents []Document, uri string) (out []Symbol) {
	out = []Symbol{}
	for _, doc := range documents {
		name := metaStr(doc, "name")
		wt.AppendIf(&out, docURI(doc) == uri && name != "" && doc.exact([]string{"metadata", "name"}), Symbol{name, 19, doc.rangeAt(nil), doc.rangeAt([]string{"metadata", "name"})})
	}
	return out
}
func Definition(documents []Document, options DomainOptions, uri string, p Position) []Location {
	out, docs := []Location{}, queryDocuments(documents)
	for _, doc := range documents {
		if doc.Kind == "ApplicationSet" {
			eachGenTemplate(specObj(doc), false, func(i int, k string, val M) {
				parts := []string{"spec", "generators", strconv.Itoa(i), k, "template"}
				wt.AppendIf(&docs, val != nil, Document{Snapshot: doc.Snapshot, Root: locate(doc.Root, parts), Value: val, Origin: doc.originBelow(parts), Kind: "Application", Target: doc.Target})
			})
		}
	}
	for _, doc := range docs {
		if docURI(doc) == uri {
			if name, defs, _, ok := sourceReferences(doc, p); ok {
				return defs[name]
			}
		}
	}
	for _, doc := range docs {
		if project := literal(specObj(doc)["project"]); docURI(doc) == uri && doc.Kind == "Application" && project != "" && doc.exact([]string{"spec", "project"}) && contains(doc, doc.location([]string{"spec", "project"}), p) {
			for _, cand := range docs {
				wt.AppendIf(&out, cand.Kind == "AppProject" && cand.exact([]string{"metadata", "name"}) && metaStr(cand, "name") == project && (options.ControlPlaneNamespace == "" || metaStr(cand, "namespace") == options.ControlPlaneNamespace), Location{docURI(cand), cand.rangeAt([]string{"metadata", "name"})})
			}
		}
	}
	return out
}
func References(documents []Document, options DomainOptions, uri string, p Position, includeDecl bool) []Location {
	locs, _ := referenceQuery(documents, options, uri, p, includeDecl, false)
	return locs
}
func ReferencesExplained(documents []Document, options DomainOptions, uri string, p Position, includeDecl bool) ([]Location, *Refusal) {
	return referenceQuery(documents, options, uri, p, includeDecl, true)
}
func referenceQuery(documents []Document, options DomainOptions, uri string, p Position, includeDecl, explain bool) (out []Location, ref *Refusal) {
	defer wt.CatchStop()
	out, orig, docs, ctx := []Location{}, documents, queryDocuments(documents), cmp.Or(options.Context, context.Background())
	for _, doc := range docs {
		if docURI(doc) == uri {
			if name, defs, uses, ok := sourceReferences(doc, p); ok {
				wt.SetStop(&ref, len(defs[name]) != 1, Refuse(wt.Pick(len(defs[name]) == 0, "BINDING_NOT_FOUND", "AMBIGUOUS_BINDING"), "source reference has no unique mapped definition"))
				out = append(out, uses[name]...)
				wt.AppendIf(&out, includeDecl, defs[name]...)
				wt.StopIf(!explain)
				for k, unknown := range doc.UnknownPaths {
					parts := strings.Split(k, "/")
					wt.SetStop(&ref, unknown && (k == "" || k == "spec" || len(parts) >= 2 && parts[0] == "spec" && parts[1] == "sources" && (len(parts) <= 3 || parts[3] == "ref" || parts[3] == "helm" && (len(parts) == 4 || parts[4] == "valueFiles" || parts[4] == "fileParameters"))), Refuse("DYNAMIC_REFERENCE", "dynamic or replaced source references prevent a complete location count"))
				}
				items, err := sourceOccurrences(ctx, doc)
				return out, cmp.Or(wt.Pick(err != nil, ExplainRefusal(err), wt.Pick(slices.ContainsFunc(items, func(it sourceOccurrence) bool { return !it.precise }), Refuse("REFERENCE_COVERAGE_UNKNOWN", "shared or derived source references prevent a complete location count"), nil)), projectionReferenceLimit(orig, uri))
			}
		}
	}
	project := ""
	for _, doc := range docs {
		if docURI(doc) == uri {
			wt.Set(&project, doc.Kind == "AppProject" && doc.exact([]string{"metadata", "name"}) && contains(doc, locate(doc.Root, []string{"metadata", "name"}), p) && metaStr(doc, "namespace") == options.ControlPlaneNamespace, metaStr(doc, "name"))
			wt.Set(&project, doc.Kind == "Application" && doc.exact([]string{"spec", "project"}) && contains(doc, locate(doc.Root, []string{"spec", "project"}), p), literal(specObj(doc)["project"]))
		}
	}
	wt.SetStop(&ref, options.ControlPlaneNamespace == "", Refuse("TARGET_UNKNOWN", "Project references require a known controlPlaneNamespace"))
	wt.SetStop(&ref, project == "", Refuse("NOT_REFERENCE_TARGET", "position is not a supported literal reference binding"))
	wt.SetStop(&ref, explain && strings.ContainsAny(project, "${}"), Refuse("DYNAMIC_REFERENCE", "the selected Project reference is dynamic"))
	wt.SetStop(&ref, explain && project == "default", Refuse("BUILTIN_BINDING", "the default Project has implicit uses; an explicit location list cannot prove their absence"))
	matches := 0
	wt.Each(docs, func(doc Document) {
		matches += wt.B2i(doc.Kind == "AppProject" && metaStr(doc, "name") == project && metaStr(doc, "namespace") == options.ControlPlaneNamespace)
	})
	wt.SetStop(&ref, matches != 1, Refuse(wt.Pick(matches == 0, "BINDING_NOT_FOUND", "AMBIGUOUS_BINDING"), "Project references require one declaration in the control-plane namespace"))
	for _, doc := range docs {
		wt.AppendIf(&out, doc.Kind == "Application" && literal(specObj(doc)["project"]) == project && doc.exact([]string{"spec", "project"}), Location{docURI(doc), doc.rangeAt([]string{"spec", "project"})})
		wt.AppendIf(&out, includeDecl && doc.Kind == "AppProject" && metaStr(doc, "name") == project && metaStr(doc, "namespace") == options.ControlPlaneNamespace && doc.exact([]string{"metadata", "name"}), Location{docURI(doc), doc.rangeAt([]string{"metadata", "name"})})
	}
	wt.StopIf(!explain)
	for _, doc := range docs {
		wt.SetStop(&ref, ctx.Err() != nil, ExplainRefusal(ctx.Err()))
		wt.SetStop(&ref, doc.Kind == "AppProject" && strings.ContainsAny(metaStr(doc, "namespace"), "${}"), Refuse("TARGET_UNKNOWN", "an unknown Project namespace prevents proving reference uniqueness"))
		if doc.Kind == "Application" {
			v, present := specObj(doc)["project"]
			unknown := doc.UnknownPaths[""] || doc.UnknownPaths["spec"] || doc.UnknownPaths["spec/project"]
			if present || unknown {
				proj, ok := v.(string)
				wt.SetStop(&ref, !ok || unknown || strings.ContainsAny(proj, "${}"), Refuse("DYNAMIC_REFERENCE", "unknown or dynamic Project uses prevent a complete reference count"))
				wt.SetStop(&ref, !doc.exact([]string{"spec", "project"}), Refuse("REFERENCE_COVERAGE_UNKNOWN", "a Project use has no independent source location"))
			}
		}
	}
	return out, projectionReferenceLimit(orig, "")
}
func SchemaHover(ctx context.Context, doc Document, p Position) (h M) {
	defer wt.CatchStop()
	parts, node, isKey, ok := at(doc.Root, wt.ErrStop(offsetOf(doc.Snapshot, p)), nil)
	wt.StopIf(!ok || (!isKey && node.Kind() != yamlview.Scalar && node.Kind() != yamlview.Alias))
	doc = wt.ErrStop(automaticQueryDocument(ctx, doc, parts))
	q := wt.ErrStop(sqLookup(ctx, doc.CompiledSchema, parts, doc.Value))
	wt.StopIf(len(q.Nodes) == 0)
	k, descs, seen := wt.ErrStop(sqType(ctx, doc.CompiledSchema, parts, doc.Value)), []string{}, map[string]bool{}
	for _, n := range q.Nodes {
		wt.AppendIf(&descs, n.Description != "" && !seen[n.Description], n.Description)
		wt.SetIf(n.Description != "", seen, n.Description, true)
	}
	text := strings.Join(descs, "\n\n") + fmt.Sprintf("\n\nType: %s\n\nTarget: %s\n\nSource: embedded Argo CD CRD\n\n%s", k, doc.Target, assets.SchemaSource(doc.Target, doc.Kind))
	if i := slices.IndexFunc(q.Nodes, func(n *schema.Schema) bool { return n.Default != nil }); i >= 0 {
		b, _ := json.Marshal(*q.Nodes[i].Default)
		text += "\n\nDefault: " + string(b)
	}
	o := doc.origin(parts)
	wt.Set(&text, o.Kind != "exact", text+"\n\nValue source: "+o.Kind)
	return M{"contents": M{"kind": "markdown", "value": text}, "range": nodeRange(doc, node)}
}
func Complete(ctx context.Context, doc Document, p Position) (out []Completion) {
	out = []Completion{}
	defer wt.CatchStop()
	off := wt.ErrStop(offsetOf(doc.Snapshot, p))
	parts, node, isKey, ok := at(doc.Root, off, nil)
	editRange, sep, suffix := nodeRange(doc, node), "", ""
	if empty, found := emptyValueAt(doc, doc.Root, off, nil); found {
		parts, isKey, ok, editRange, suffix, sep = empty, false, true, Range{p, p}, wt.Pick(off < len(doc.Snapshot.Text()) && doc.Snapshot.Text()[off] == '#', " ", ""), wt.Pick(off > 0 && doc.Snapshot.Text()[off-1] == ':', " ", "")
	}
	wt.StopIf(!ok || !doc.exact(parts))
	if isKey && len(parts) > 0 {
		raw, sp, quoted := unquoteSpan(node.Raw(), node.Span())
		wt.StopIf((len(node.Raw()) >= 2 && (node.Raw()[0] == '"' || node.Raw()[0] == '\'') && !quoted) || (quoted && strings.ContainsAny(raw, "\\\"'")) || off != sp.End)
		return fieldCompletions(ctx, doc, parts[:len(parts)-1], doc.Snapshot.Text()[sp.Start:sp.End], wt.OkStop(spanRange(doc.Snapshot, sp)), "", parts[len(parts)-1])
	}
	doc = wt.ErrStop(automaticQueryDocument(ctx, doc, parts))
	for _, v := range wt.ErrStop(sqValues(ctx, doc.CompiledSchema, parts, doc.Value)) {
		b, e := json.Marshal(v)
		wt.AppendIf(&out, e == nil, Completion{fmt.Sprint(v), 20, "Argo CD " + doc.Target, TextEdit{editRange, sep + string(b) + suffix}})
	}
	slices.SortFunc(out, func(a, b Completion) int { return cmp.Compare(a.Label, b.Label) })
	return out
}
func at(node yamlview.Node, off int, parts []string) ([]string, yamlview.Node, bool, bool) {
	if !inSpan(off, node.Span()) {
		return nil, node, false, false
	}
	for _, m := range node.Members() {
		if key, ok := decodeKey(m.Key.Raw()); ok {
			p := appendPath(parts, key)
			if inSpan(off, m.Key.Span()) {
				return p, m.Key, true, true
			}
			if pp, n, k, ok := at(m.Value, off, p); ok {
				return pp, n, k, ok
			}
		}
	}
	for i, child := range node.Elements() {
		if pp, n, k, ok := at(child, off, appendPath(parts, strconv.Itoa(i))); ok {
			return pp, n, k, ok
		}
	}
	return parts, node, false, true
}
func valueAt(value any, parts []string) (out any) {
	defer wt.CatchStop()
	for _, p := range parts {
		switch v := value.(type) {
		case M:
			value = v[p]
		case []any:
			i := wt.ErrStop(strconv.Atoi(p))
			wt.StopIf(i < 0 || i >= len(v))
			value = v[i]
		default:
			return nil
		}
	}
	return value
}
func queryDocuments(docs []Document) (out []Document) {
	for _, doc := range docs {
		v := []Document{doc}
		wt.DoIf(doc.Kind == "ApplicationSet", func() { v, _ = appSetVariants(doc) })
		out = append(out, v...)
	}
	return out
}
func sourceReferences(doc Document, p Position) (string, map[string][]Location, map[string][]Location, bool) {
	defs, uses, decls, selected := map[string][]Location{}, map[string][]Location{}, map[string]int{}, ""
	if doc.Kind != "Application" || !sourceRefsActive(doc.Target, len(objectSlice(specObj(doc)["sources"]))) {
		return "", defs, uses, false
	}
	eachSourceRef(doc, func(parts []string, val string, def bool) {
		name := val
		if !def {
			rest, ok := strings.CutPrefix(val, "$")
			if !ok {
				return
			}
			name, _, _ = strings.Cut(rest, "/")
		} else if name == "" {
			return
		} else {
			decls[name]++
		}
		if doc.exact(parts) {
			node, m := locate(doc.Root, parts), wt.Pick(def, defs, uses)
			m[name], selected = append(m[name], Location{docURI(doc), nodeRange(doc, node)}), wt.Pick(contains(doc, node, p), name, selected)
		}
	})
	for name, count := range decls {
		wt.SetIf(count != len(defs[name]), defs, name, []Location{})
	}
	return selected, defs, uses, selected != ""
}
func RecoverProjectUse(ctx context.Context, s source.Snapshot, target string, p Position) *Document {
	defer wt.CatchStop()
	rec, parts := recoverReferencePrefix(ctx, s, target, wt.ErrStop(offsetOf(s, p))), []string{"spec", "project"}
	wt.StopIf(rec == nil || rec.document.Kind != "Application" || !rec.permits(ctx, parts))
	doc := rec.document
	_, ok := referenceLiteral(doc.location(parts))
	wt.StopIf(!ok || !contains(doc, doc.location(parts), p))
	return &doc
}
func automaticQueryDocument(ctx context.Context, doc Document, active []string) (Document, error) {
	if doc.Target != "auto" || doc.CompiledSchema == nil || len(doc.CompiledSchema.AnyOf) < 2 {
		return doc, nil
	}
	possible, err := traceSq(ctx, "SelectShapes", func() ([]*schema.Schema, error) {
		return schemaquery.SelectShapes(ctx, doc.CompiledSchema.AnyOf, doc.Value, active, schemaquery.Limits{})
	})
	if err != nil || len(possible) == 0 || len(possible) == len(doc.CompiledSchema.AnyOf) {
		return doc, err
	}
	sel := *doc.CompiledSchema
	sel.AnyOf, doc.CompiledSchema = possible, &sel
	return doc, nil
}
func fieldCompletions(ctx context.Context, doc Document, parent []string, prefix string, r Range, suffix, current string) (out []Completion) {
	defer wt.CatchStop()
	doc = wt.ErrStop(automaticQueryDocument(ctx, doc, appendPath(parent, current)))
	q, fields, existing := wt.ErrStop(sqLookup(ctx, doc.CompiledSchema, parent, doc.Value)), map[string]bool{}, object(valueAt(doc.Value, parent))
	for _, node := range q.Nodes {
		for name := range node.Properties {
			_, exists := existing[name]
			wt.SetIf(strings.HasPrefix(name, prefix) && (!exists || name == current), fields, name, true)
		}
	}
	out = []Completion{}
	for name := range fields {
		if p := appendPath(parent, name); wt.ErrStop(traceSq(ctx, "AllowsKey", func() (bool, error) {
			return schemaquery.AllowsKey(ctx, doc.CompiledSchema, p, doc.Value, schemaquery.Limits{})
		})) {
			k := wt.ErrStop(sqType(ctx, doc.CompiledSchema, p, doc.Value))
			out = append(out, Completion{name, 10, k + "; Argo CD " + doc.Target + wt.Pick(q.Ambiguous, "; candidate (branch unresolved)", ""), TextEdit{r, name + suffix}})
		}
	}
	slices.SortFunc(out, func(a, b Completion) int { return cmp.Compare(a.Label, b.Label) })
	return out
}
func FieldCompletions(ctx context.Context, s source.Snapshot, target string, documents []Document, p Position, caches ...*SchemaCache) []Completion {
	for _, doc := range documents {
		if doc.Snapshot.URI() == s.URI() {
			if items := Complete(ctx, doc, p); len(items) > 0 {
				return items
			}
		}
	}
	defer wt.CatchStop()
	off, text := wt.ErrStop(offsetOf(s, p)), s.Text()
	start, nl := lineStartOf(text, off), strings.IndexByte(text[off:], '\n')
	end := wt.Pick(nl < 0, len(text), off+nl)
	before := text[start:off]
	prefix := strings.TrimLeft(before, " ")
	wt.DoIf(strings.HasPrefix(prefix, "- "), func() { prefix = strings.TrimLeft(prefix[2:], " ") })
	indent := len(before) - len(prefix)
	wt.StopIf(indent == 0 || strings.TrimSpace(text[off:end]) != "" || strings.ContainsFunc(prefix, func(r rune) bool { return !isIdentRune(r) }))
	const marker = "argocdQueryFieldPlaceholder"
	patched := text[:start+indent] + marker + ": null" + text[off:]
	snap := wt.ErrStop(source.New(s.URI(), s.Revision(), patched))
	view := wt.ErrStop(parseView(ctx, snap, "recovery"))
	for _, d := range view.Documents() {
		if inSpan(start+indent, d.Span()) && !d.Complete() {
			if cut := strings.IndexByte(patched[start+indent:], '\n'); cut >= 0 {
				snap = wt.ErrStop(source.New(s.URI(), s.Revision(), patched[:start+indent+cut+1]))
				view = wt.ErrStop(parseView(ctx, snap, "recovery"))
			}
			break
		}
	}
	for _, d := range view.Documents() {
		if !d.Complete() || !inSpan(start+indent, d.Span()) {
			continue
		}
		if proj, e := projectValues(ctx, snap, d); e == nil {
			val, root := object(proj.Value), d.Root()
			api, k := literal(val["apiVersion"]), literal(val["kind"])
			parts, node, isKey, ok := at(root, start+indent+len(marker), nil)
			if !isOwned(api, k) || !ok || !isKey || node.Raw() != marker || len(parts) == 0 {
				continue
			}
			wt.StopIf(ctx.Err() != nil)
			compiled := (*schema.Schema)(nil)
			if i := slices.IndexFunc(documents, func(o Document) bool { return o.Target == target && o.Kind == k }); i >= 0 {
				compiled = documents[i].CompiledSchema
				wt.Call3(compiled != nil, wt.Add, ctx, "schemaReuseHits", int64(1))
			}
			if compiled == nil {
				compiled = wt.Pick(len(caches) > 0 && caches[0] != nil, func() *schema.Schema { return wt.ErrStop(caches[0].get(ctx, target, api, k)).compiled }, func() *schema.Schema { return wt.ErrStop(loadAndCompileSchema(ctx, target, api, k)).compiled })()
			}
			doc := Document{Snapshot: snap, Root: root, Value: val, Origin: proj.Origin, Kind: k, Target: target, CompiledSchema: compiled}
			if begin, e := s.Position(start + indent); e == nil && doc.exact(parts) {
				return fieldCompletions(ctx, doc, parts[:len(parts)-1], prefix, Range{Position{begin.Line, begin.UTF16Column}, p}, ": ", marker)
			}
		}
	}
	return nil
}
func emptyValueAt(doc Document, node yamlview.Node, off int, parts []string) ([]string, bool) {
	for _, m := range node.Members() {
		if key, ok := decodeKey(m.Key.Raw()); ok {
			p := appendPath(parts, key)
			if end := m.Key.Span().End; m.Value.Kind() == yamlview.Empty && off > end && strings.HasPrefix(doc.Snapshot.Text()[end:off], ":") && strings.Trim(doc.Snapshot.Text()[end+1:off], " \t") == "" {
				return p, true
			}
			if found, ok := emptyValueAt(doc, m.Value, off, p); ok {
				return found, true
			}
		}
	}
	for i, c := range node.Elements() {
		if found, ok := emptyValueAt(doc, c, off, appendPath(parts, strconv.Itoa(i))); ok {
			return found, true
		}
	}
	return nil, false
}
func ReferenceCandidates(ctx context.Context, s source.Snapshot, target string, documents []Document, options DomainOptions, p Position) (out []Completion) {
	out = []Completion{}
	defer wt.CatchStop()
	off := wt.ErrStop(offsetOf(s, p))
	selected, rec := wt.Filter(documents, func(d Document) bool { return d.Snapshot.URI() == s.URI() && inSpan(off, d.Root.Span()) }), (*referenceRecovery)(nil)
	if len(selected) == 0 {
		rec = recoverReferencePrefix(ctx, s, target, off)
		wt.StopIf(rec == nil)
		selected = append(selected, rec.document)
	}
	for _, doc := range selected {
		wt.StopIf(ctx.Err() != nil)
		tplPath := []string(nil)
		if doc.Kind == "ApplicationSet" {
			tplPath = []string{"spec", "template"}
			doc.Origin, doc.Value, doc.Root, doc.Kind = doc.originBelow(tplPath), object(specObj(doc)["template"]), locate(doc.Root, tplPath), "Application"
		}
		if doc.Kind != "Application" {
			continue
		}
		parts, node, key, ok := at(doc.Root, off, nil)
		empty := emptyProjectAt(doc.Root, s, off)
		wt.Set3(&parts, &key, &ok, empty, []string{"spec", "project"}, false, true)
		if !ok || key || !doc.exact(parts) || !exactReferencePath(doc.Root, parts) || (!empty && !isSimpleScalar(node)) || (rec != nil && !rec.permits(ctx, appendPath(tplPath, parts...))) {
			continue
		}
		raw, sp, quoted := unquoteSpan(wt.Pick(empty, "", node.Raw()), wt.Pick(empty, source.Span{Start: off, End: off}, node.Span()))
		if strings.ContainsAny(raw, "\\") || strings.Contains(raw, "''") || off < sp.Start || off > sp.Start+len(raw) {
			continue
		}
		prefix := raw[:off-sp.Start]
		add := func(name, detail string, span source.Span) {
			text := name
			if quoted {
				text = wt.Pick(node.Raw()[0] == '\'', func() string { return strings.ReplaceAll(name, "'", "''") }, func() string { b, _ := json.Marshal(name); return string(b[1 : len(b)-1]) })()
			} else if len(parts) > 1 && parts[1] == "sources" {
				if strings.ContainsAny(name, " \t\r\n\"'\\:{}[],#") {
					return
				}
			} else {
				var v any
				wt.DoIf(yaml.UnmarshalStrict([]byte(name), &v) != nil || v != name, func() { b, _ := json.Marshal(name); text = string(b) })
			}
			wt.Set(&text, empty, wt.Pick(span.Start > 0 && s.Text()[span.Start-1] == ':', " ", "")+text+wt.Pick(span.End < len(s.Text()) && s.Text()[span.End] == '#', " ", ""))
			r, ok := spanRange(s, span)
			wt.AppendIf(&out, ok, Completion{name, 18, detail + wt.Pick(rec != nil, "; reliable prefix only", ""), TextEdit{r, text}})
		}
		if strings.Join(parts, "/") == "spec/project" {
			for _, cand := range documents {
				wt.StopIf(ctx.Err() != nil)
				name, ns := metaStr(cand, "name"), metaStr(cand, "namespace")
				if cand.Kind == "AppProject" && name != "" && !strings.Contains(name, "{{") && strings.HasPrefix(name, prefix) && (options.ControlPlaneNamespace == "" || ns == options.ControlPlaneNamespace) {
					o := cand.origin([]string{"metadata", "name"})
					detail := wt.Pick(o.Kind == "exact", fmt.Sprintf("AppProject %s/%s; %s:%d", ns, name, docURI(cand), cand.rangeAt([]string{"metadata", "name"}).Start.Line+1), fmt.Sprintf("AppProject %s/%s; %s; %s location", ns, name, docURI(cand), o.Kind))
					add(name, detail+wt.Pick(options.ControlPlaneNamespace == "", "; navigation candidate; policy and reverse references require controlPlaneNamespace", ""), source.Span{Start: sp.Start, End: sp.Start + len(raw)})
				}
			}
		} else if len(parts) >= 6 && parts[0] == "spec" && parts[1] == "sources" && parts[3] == "helm" && ((len(parts) == 6 && parts[4] == "valueFiles") || (len(parts) == 7 && parts[4] == "fileParameters" && parts[6] == "path")) && strings.HasPrefix(prefix, "$") {
			slash, sources := strings.IndexByte(raw, '/'), locate(doc.Root, []string{"spec", "sources"})
			slash = wt.Pick(slash < 0, len(raw), slash)
			if off <= sp.Start+slash && sourceRefsActive(doc.Target, len(sources.Elements())) {
				for i, item := range sources.Elements() {
					rp := []string{"spec", "sources", strconv.Itoa(i), "ref"}
					if ref := locate(item, []string{"ref"}); doc.exact(rp) && exactReferencePath(doc.Root, rp) {
						if name, ok := referenceLiteral(ref); ok && strings.HasPrefix(name, prefix[1:]) {
							pos, _ := s.Position(ref.Span().Start)
							add(name, fmt.Sprintf("source ref; %s:%d:%d", s.URI(), pos.Line+1, pos.UTF16Column+1), source.Span{Start: sp.Start + 1, End: sp.Start + slash})
						}
					}
				}
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Completion) int {
		return cmp.Or(cmp.Compare(a.Label, b.Label), cmp.Compare(a.Detail, b.Detail))
	})
	return out
}
func referenceLiteral(node yamlview.Node) (name string, ok bool) {
	var v any
	wt.DoIf(isSimpleScalar(node) && yaml.UnmarshalStrict([]byte(node.Raw()), &v) == nil, func() { name, ok = v.(string) })
	return name, ok && name != ""
}
func exactReferencePath(root yamlview.Node, parts []string) (ok bool) {
	ok = true
	defer wt.CatchOK(&ok)
	node := root
	for _, part := range parts {
		if node.Kind() == yamlview.Sequence {
			i, xs := wt.ErrStop(strconv.Atoi(part)), node.Elements()
			wt.StopIf(i < 0 || i >= len(xs))
			node = xs[i]
			continue
		}
		matches, next := 0, yamlview.Node{}
		for _, m := range node.Members() {
			k, kOK := decodeKey(m.Key.Raw())
			wt.StopIf(!kOK || k == "<<")
			wt.Set2(&matches, &next, k == part, matches+1, m.Value)
		}
		wt.StopIf(matches != 1)
		node = next
	}
	return true
}
func emptyProjectAt(root yamlview.Node, s source.Snapshot, off int) bool {
	return exactReferencePath(root, []string{"spec", "project"}) && slices.ContainsFunc(locate(root, []string{"spec"}).Members(), func(m yamlview.Member) bool {
		k, ok := decodeKey(m.Key.Raw())
		start := m.Key.Span().End
		return ok && k == "project" && m.Value.Kind() == yamlview.Empty && off >= start && off <= len(s.Text()) && !strings.ContainsAny(s.Text()[start:off], "\r\n") && strings.TrimSpace(s.Text()[start:off]) == ":"
	})
}
func scanLines(text string, start, end int, fn func(at int, line, body string, col int) bool) {
	for at, n := start, 0; at < end; at += n + 1 {
		n = strings.IndexByte(text[at:end], '\n')
		n = wt.Pick(n < 0, end-at, n)
		line := text[at : at+n]
		body := strings.TrimLeft(line, " \t")
		if !fn(at, line, body, len(line)-len(body)) {
			return
		}
	}
}
func recoverReferencePrefix(ctx context.Context, s source.Snapshot, target string, off int) *referenceRecovery {
	defer wt.CatchStop()
	docs := wt.ErrStop(parseView(ctx, s, "recovery")).Documents()
	di := slices.IndexFunc(docs, func(d yamlview.Document) bool { return !d.Complete() && inSpan(off, d.Span()) })
	wt.StopIf(di < 0)
	damaged, end, nl := docs[di], len(s.Text()), strings.IndexByte(s.Text()[off:], '\n')
	wt.Set(&end, nl >= 0, off+nl+1)
	prefix := wt.ErrStop(source.New(s.URI(), s.Revision(), s.Text()[:end]))
	for _, d := range wt.ErrStop(parseView(ctx, prefix, "recovery")).Documents() {
		if root := d.Root(); d.Complete() && inSpan(off, root.Span()) && root.Span().Start >= damaged.Span().Start && root.Span().End <= damaged.Span().End {
			if proj, err := projectValues(ctx, prefix, d); err == nil {
				val := object(proj.Value)
				if k := literal(val["kind"]); literal(val["apiVersion"]) == argoAPIVersion && (k == "Application" || k == "ApplicationSet") {
					return &referenceRecovery{Document{Snapshot: s, Root: root, Kind: k, Target: target, Value: val, Origin: proj.Origin}, damaged.Span()}
				}
			}
		}
	}
	return nil
}
func (r referenceRecovery) permits(ctx context.Context, parts []string) (ok bool) {
	defer wt.CatchOK(&ok)
	doc := r.document
	wt.StopIf(!doc.exact(parts) || !exactReferencePath(doc.Root, parts))
	text := doc.Snapshot.Text()
	for i := r.span.Start; i < r.span.End; i++ {
		wt.StopIf((i%4096 == 0 && ctx.Err() != nil) || (strings.ContainsRune("*&!", rune(text[i])) && (i == r.span.Start || strings.ContainsRune(" \t\r\n[{,:?-", rune(text[i-1])))))
	}
	return r.identityKnown(ctx) && r.permitsPath(ctx, parts)
}
func (r referenceRecovery) permitsPath(ctx context.Context, parts []string) (ok bool) {
	ok = true
	defer wt.CatchOK(&ok)
	doc, node, parentIndent := r.document, r.document.Root, -1
	for i, part := range parts {
		if node.Kind() == yamlview.Sequence {
			text := doc.Snapshot.Text()
			end := recoveryBlockEnd(text, lineStartOf(text, node.Span().Start), r.span.End, parentIndent)
			return node.Span().End <= end && !slices.ContainsFunc(strings.Split(text[node.Span().End:end], "\n"), func(l string) bool { rest := strings.TrimSpace(l); return rest != "" && !strings.HasPrefix(rest, "#") }) && exactReferencePath(node, parts[i:])
		}
		keys, indent, kOK := r.mappingKeys(ctx, node, parentIndent)
		wt.StopIf(!kOK)
		found := false
		for _, m := range node.Members() {
			if k, dOK := decodeKey(m.Key.Raw()); dOK && k == part {
				at, exists := keys[k]
				wt.StopIf(!exists || at != m.Key.Span().Start)
				if i == len(parts)-1 {
					return r.scalarComplete(ctx, m, k, indent, valueAt(doc.Value, parts))
				}
				node, parentIndent, found = m.Value, indent, true
				break
			}
		}
		wt.StopIf(!found)
	}
	return ctx.Err() == nil
}
func (r referenceRecovery) scalarComplete(ctx context.Context, m yamlview.Member, key string, indent int, expected any) (ok bool) {
	defer wt.CatchOK(&ok)
	wt.StopIf(m.Value.Kind() != yamlview.Scalar && m.Value.Kind() != yamlview.Empty)
	text := r.document.Snapshot.Text()
	start, end := lineStartOf(text, m.Key.Span().Start), r.span.End
	scanLines(text, start, r.span.End, func(at int, _, body string, col int) bool {
		_, frag, kOK := recoveryLineKey(body)
		wt.Set(&end, ctx.Err() == nil && at > start && col <= indent && kOK && !frag, at)
		return ctx.Err() == nil && !(at > start && col <= indent && kOK && !frag)
	})
	decoded := M{}
	wt.StopIf(yaml.UnmarshalStrict([]byte(text[start:end]), &decoded) != nil || len(decoded) != 1 || ctx.Err() != nil)
	actual, present := decoded[key]
	a, okA := actual.(string)
	b, okB := expected.(string)
	return present && wt.Pick(expected == nil, actual == nil, okA && okB && a == b)
}
func (r referenceRecovery) mappingKeys(ctx context.Context, node yamlview.Node, parentIndent int) (keys map[string]int, indent int, okAll bool) {
	defer wt.CatchOK(&okAll)
	members := node.Members()
	wt.StopIf(node.Kind() != yamlview.Mapping || strings.HasPrefix(strings.TrimSpace(node.Raw()), "{") || len(members) == 0)
	text, start := r.document.Snapshot.Text(), members[0].Key.Span().Start
	lineStart := lineStartOf(text, start)
	indent = start - lineStart
	wt.StopIf(strings.Trim(text[lineStart:start], " ") != "" || indent <= parentIndent)
	keys, okAll = map[string]int{}, true
	scanLines(text, lineStart, r.span.End, func(ls int, line, body string, col int) bool {
		if strings.TrimSpace(body) == "" || strings.HasPrefix(body, "#") {
			return ctx.Err() == nil
		}
		if ctx.Err() != nil || strings.Contains(line[:col], "\t") || (col > parentIndent && col < indent) {
			okAll = false
			return false
		}
		if col <= parentIndent || col > indent {
			return col > indent
		}
		key, frag, kOK := recoveryLineKey(body)
		_, dup := keys[key]
		if !kOK || key == "<<" || (!frag && dup) || (frag && (parentIndent < 0 || slices.ContainsFunc(members, func(m yamlview.Member) bool {
			mk, ok := decodeKey(m.Key.Raw())
			return !ok || strings.HasPrefix(mk, key)
		}))) {
			okAll = false
			return false
		}
		wt.SetIf(!frag, keys, key, ls+col)
		return true
	})
	return keys, indent, okAll
}
func (r referenceRecovery) identityKnown(ctx context.Context) (ok bool) {
	ok = true
	defer wt.CatchOK(&ok)
	doc := r.document
	keys, indent, kOK := r.mappingKeys(ctx, doc.Root, -1)
	wt.StopIf(!kOK || !doc.exact([]string{"apiVersion"}) || !doc.exact([]string{"kind"}))
	start, exists := keys["metadata"]
	if !exists {
		return true
	}
	text := doc.Snapshot.Text()
	ls, id := lineStartOf(text, start), M{}
	wt.StopIf(yaml.UnmarshalStrict([]byte(text[ls:recoveryBlockEnd(text, ls, r.span.End, indent)]), &id) != nil)
	meta, ok := id["metadata"].(M)
	wt.StopIf(!ok)
	wt.Each([]string{"name", "namespace"}, func(f string) { v, has := meta[f]; _, isStr := v.(string); wt.StopIf(has && !isStr) })
	return ctx.Err() == nil
}
func recoveryBlockEnd(text string, start, end, parentIndent int) int {
	out := end
	scanLines(text, start, end, func(at int, _, body string, col int) bool {
		stop := at > start && strings.TrimSpace(body) != "" && !strings.HasPrefix(body, "#") && col <= parentIndent
		wt.Set(&out, stop, at)
		return !stop
	})
	return out
}
func recoveryLineKey(line string) (string, bool, bool) {
	quote := byte(0)
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if quote != 0 {
			if quote == '"' && ch == '\\' {
				i++
			} else if ch == quote {
				if quote == '\'' && i+1 < len(line) && line[i+1] == quote {
					i++
				} else {
					quote = 0
				}
			}
		} else if ch == '\'' || ch == '"' {
			quote = ch
		} else if ch == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			line = line[:i]
			break
		} else if ch == ':' && (i+1 == len(line) || strings.ContainsRune(" \t\r", rune(line[i+1]))) {
			v := any(nil)
			err := yaml.UnmarshalStrict([]byte(line[:i]), &v)
			k, ok := v.(string)
			return k, false, err == nil && ok && k != ""
		}
	}
	frag := strings.TrimSpace(line)
	return frag, true, quote == 0 && frag != "" && !strings.ContainsFunc(frag, func(r rune) bool { return !isIdentRune(r) })
}
func candidateScalar(doc Document, parts []string) (val string, r Range, ok bool) {
	defer wt.CatchOK(&ok)
	wt.StopIf(doc.compact != nil || !doc.exact(parts) || !exactReferencePath(doc.Root, parts))
	node := doc.location(parts)
	val = wt.OkStop(referenceLiteral(node))
	raw, sp, _ := unquoteSpan(node.Raw(), node.Span())
	wt.StopIf(strings.ContainsAny(val, "${}\r\n") || raw != val || sp.Start < 0 || sp.End > len(doc.Snapshot.Text()) || sp.End < sp.Start)
	r, ok = spanRange(doc.Snapshot, sp)
	return val, r, ok
}
func ProjectCandidateSelection(documents []Document, uri string, pos Position) (string, Location, bool) {
	for _, doc := range documents {
		if docURI(doc) != uri {
			continue
		}
		paths := wt.Pick(doc.Kind == "Application", [][]string{{"spec", "project"}}, nil)
		if doc.Kind == "ApplicationSet" {
			paths = [][]string{{"spec", "template", "spec", "project"}}
			eachGenTemplate(specObj(doc), true, func(i int, k string, _ M) {
				paths = append(paths, []string{"spec", "generators", strconv.Itoa(i), k, "template", "spec", "project"})
			})
		}
		for _, parts := range paths {
			if name, sel, ok := candidateScalar(doc, parts); ok && len(name) <= 253 && projectResourceName.MatchString(name) && pos.Line == sel.Start.Line && pos.Character >= sel.Start.Character && pos.Character <= sel.End.Character {
				return name, Location{uri, sel}, true
			}
		}
	}
	return "", Location{}, false
}
func ProjectCandidateDeclarations(documents []Document, name string, limit int) ([]ProjectCandidate, bool) {
	items, complete := []ProjectCandidate{}, true
	for _, doc := range documents {
		if doc.Kind != "AppProject" || doc.Snapshot.URI() == source.URI("") || metaStr(doc, "name") != name {
			continue
		}
		decl, sel, exact := candidateScalar(doc, []string{"metadata", "name"})
		ns, valid := "", true
		if val, exists := object(doc.Value["metadata"])["namespace"]; exists {
			parts := []string{"metadata", "namespace"}
			if val == "" && doc.exact(parts) && exactReferencePath(doc.Root, parts) {
				raw := doc.location(parts).Raw()
				valid = raw == `""` || raw == "''"
			} else {
				var ok bool
				ns, _, ok = candidateScalar(doc, parts)
				valid = ok && len(ns) <= 63 && !strings.Contains(ns, ".") && projectResourceName.MatchString(ns)
			}
		}
		if !exact || decl != name || !valid {
			complete = false
			continue
		}
		items = append(items, ProjectCandidate{"AppProject", name, ns, Location{docURI(doc), sel}, Refuse("TARGET_UNKNOWN", "The name matches, but an unknown control-plane namespace does not establish a binding.")})
		if len(items) >= limit {
			break
		}
	}
	return items, complete
}
func HelmSourceDocuments(ctx context.Context, s source.Snapshot, target string) []Document {
	defer wt.CatchStop()
	text := s.Text()
	for _, node := range wt.ErrStop(parseGoTemplate("source", text)).Root.Nodes {
		switch n := node.(type) {
		case *parse.TextNode:
		case *parse.ActionNode:
			wt.StopIf(len(n.Pipe.Decl) != 0 || len(n.Pipe.Cmds) != 1 || len(n.Pipe.Cmds[0].Args) != 1)
			switch n.Pipe.Cmds[0].Args[0].(type) {
			case *parse.FieldNode, *parse.StringNode, *parse.NumberNode, *parse.BoolNode:
			default:
				wt.StopIf(true)
			}
		default:
			wt.StopIf(true)
		}
	}
	masked, spans := []byte(text), []source.Span{}
	for cursor := 0; cursor < len(text); {
		rel := strings.Index(text[cursor:], "{{")
		if rel < 0 {
			break
		}
		start, quote, end := cursor+rel, byte(0), -1
		for i := start + 2; i < len(text) && end < 0; i++ {
			ch := text[i]
			wt.StopIf(ch == '\n' || ch == '\r')
			if quote != 0 {
				wt.Set(&i, ch == '\\' && quote != '`', i+1)
				wt.Set(&quote, (ch != '\\' || quote == '`') && ch == quote, 0)
			} else if ch == '"' || ch == '\'' || ch == '`' {
				quote = ch
			} else {
				wt.Set(&end, ch == '}' && i+1 < len(text) && text[i+1] == '}', i+2)
			}
		}
		wt.StopIf(end < 0 || strings.HasPrefix(text[start:], "{{-") || strings.HasSuffix(text[start:end], "-}}"))
		copy(masked[start:end], bytes.Repeat([]byte{'x'}, end-start))
		spans, cursor = append(spans, source.Span{Start: start, End: end}), end
	}
	projSnap := wt.ErrStop(source.New(s.URI(), s.Revision(), string(masked)))
	view := wt.ErrStop(parseView(ctx, projSnap, "helm"))
	wt.StopIf(len(view.Issues()) != 0)
	out := []Document{}
	for _, syntax := range view.Documents() {
		val := wt.ErrStop(projectValues(ctx, projSnap, syntax))
		doc := Document{Snapshot: s, Root: syntax.Root(), Value: object(val.Value), Origin: val.Origin, Target: target, UnknownPaths: map[string]bool{}}
		for _, sp := range spans {
			if sp.Start >= syntax.Span().Start && sp.Start < syntax.Span().End {
				parts, node, key, ok := at(syntax.Root(), sp.Start, nil)
				wt.StopIf(!ok || len(parts) == 0 || key || node.Kind() != yamlview.Scalar || sp.End > node.Span().End || !doc.exact(parts))
				switch p := valueAt(doc.Value, parts[:len(parts)-1]).(type) {
				case M:
					p[parts[len(parts)-1]] = nil
				case []any:
					i := wt.ErrStop(strconv.Atoi(parts[len(parts)-1]))
					wt.StopIf(i < 0 || i >= len(p))
					p[i] = nil
				default:
					wt.StopIf(true)
				}
				doc.UnknownPaths[strings.Join(parts, "/")] = true
			}
		}
		doc.Kind = literal(doc.Value["kind"])
		wt.AppendIf(&out, isOwned(literal(doc.Value["apiVersion"]), doc.Kind), doc)
	}
	return out
}
func HelmSourceOwned(ctx context.Context, s source.Snapshot) bool {
	tree, err := parseGoTemplate("ownership", s.Text())
	if err != nil {
		return false
	}
	var owned func(parse.Node) bool
	owned = func(node parse.Node) bool {
		if ctx.Err() != nil || node == nil {
			return false
		}
		switch n := node.(type) {
		case *parse.ListNode:
			return n != nil && slices.ContainsFunc(n.Nodes, owned)
		case *parse.IfNode:
			return owned(n.List) || owned(n.ElseList)
		case *parse.RangeNode:
			return owned(n.List) || owned(n.ElseList)
		case *parse.WithNode:
			return owned(n.List) || owned(n.ElseList)
		case *parse.TextNode:
			text := string(n.Text)
			end := strings.LastIndexByte(text, '\n')
			if end < 0 || (n.Pos != 0 && !strings.HasPrefix(text, "\n") && !strings.HasPrefix(text, "\r\n")) {
				return false
			}
			part, e1 := source.New(s.URI(), s.Revision(), text[:end+1])
			view, e2 := parseView(ctx, part, "helm")
			return e1 == nil && e2 == nil && slices.ContainsFunc(view.Documents(), func(doc yamlview.Document) bool {
				fields, counts := map[string]string{}, map[string]int{}
				for _, m := range doc.Root().Members() {
					if key, ok := decodeKey(m.Key.Raw()); ok && (key == "apiVersion" || key == "kind") {
						counts[key]++
						v, vOK := decodeKey(m.Value.Raw())
						wt.SetIf(m.Value.Kind() == yamlview.Scalar && vOK, fields, key, v)
					}
				}
				return counts["apiVersion"] == 1 && counts["kind"] == 1 && isOwned(fields["apiVersion"], fields["kind"])
			})
		}
		return false
	}
	return owned(tree.Root)
}
func projectionReferenceLimit(documents []Document, uri string) *Refusal {
	for _, doc := range documents {
		if doc.Kind == "ApplicationSet" && (uri == "" || docURI(doc) == uri) {
			if _, ds := appSetVariants(doc); slices.ContainsFunc(ds, func(d Diagnostic) bool { return d.Severity == 1 }) {
				return Refuse("REFERENCE_COVERAGE_UNKNOWN", "ApplicationSet projection errors prevent a complete reference count")
			}
		}
	}
	return nil
}
func FixCandidatesInRange(ctx context.Context, doc Document, scope []Document, options DomainOptions, span source.Span) []Fix {
	return fixesInRange(ctx, doc, scope, options, span, nil)
}
func ResolveFix(ctx context.Context, doc Document, scope []Document, options DomainOptions, span source.Span, code, text string) []Fix {
	return fixesInRange(ctx, doc, scope, options, span, &Fix{Code: code, Plan: edit.Plan{Replacements: []edit.Replacement{{NewText: text}}}})
}
func fixesInRange(ctx context.Context, doc Document, scope []Document, options DomainOptions, span source.Span, selected *Fix) (out []Fix) {
	defer wt.CatchStop()
	options.Context, out = ctx, []Fix{}
	wt.StopIf(ctx.Err() != nil || doc.Root.Span().Start > span.End || doc.Root.Span().End < span.Start)
	localScope, localOpts := wt.Filter(scope, func(c Document) bool { return c.Snapshot.URI() == doc.Snapshot.URI() }), options
	localOpts.Complete = false
	add := func(code, title string, p []string, value any) {
		node := doc.location(p)
		b, err := json.Marshal(value)
		if !doc.exact(p) || ctx.Err() != nil || node.Span().Start > span.End || node.Span().End < span.Start || strings.ContainsAny(node.Raw(), "\r\n") || strings.Contains(node.Raw(), "{{") || err != nil || (selected != nil && (selected.Code != code || selected.Plan.Replacements[0].NewText != string(b))) {
			return
		}
		plan, isRef := edit.Plan{BaseRevision: doc.Snapshot.Revision(), Replacements: []edit.Replacement{{Span: node.Span(), ExpectedText: node.Raw(), NewText: string(b)}}}, code == "FIX_REFERENCE_CANDIDATE"
		wt.AppendIf(&out, (selected == nil && isRef) || verifySafePlans(ctx, wt.Pick(isRef, scope, localScope), wt.Pick(isRef, options, localOpts), []DocumentPlan{{doc, plan}}, wt.Pick(isRef, "CD_PROJECT_UNRESOLVED", "SCHEMA_CONSTRAINT"), false, true) == nil, Fix{code, title, plan})
	}
	if fields, err := UnknownFields(ctx, doc); err == nil {
		for _, f := range fields {
			for _, c := range f.Candidates {
				plan := edit.Plan{BaseRevision: doc.Snapshot.Revision(), Replacements: []edit.Replacement{{Span: f.Key.Span(), ExpectedText: f.Key.Raw(), NewText: c}}}
				wt.AppendIf(&out, ctx.Err() == nil && f.Key.Span().Start <= span.End && f.Key.Span().End >= span.Start && (selected == nil || (selected.Code == "FIX_FIELD_NAME" && selected.Plan.Replacements[0].NewText == c)) && verifySafePlans(ctx, localScope, localOpts, []DocumentPlan{{doc, plan}}, "SCHEMA_UNKNOWN_FIELD", false, true) == nil, Fix{"FIX_FIELD_NAME", "Rename field to " + c, plan})
			}
		}
	}
	if options.Complete && doc.Kind == "Application" && options.ControlPlaneNamespace != "" {
		project, unresolved, names := literal(specObj(doc)["project"]), true, map[string]int{}
		for _, c := range scope {
			if c.Kind == "AppProject" && metaStr(c, "namespace") == options.ControlPlaneNamespace {
				n := metaStr(c, "name")
				names[n], unresolved = names[n]+1, unresolved && n != project
			}
		}
		if project != "" && unresolved {
			for _, n := range slices.Sorted(maps.Keys(names)) {
				wt.Call4(n != "" && names[n] == 1, add, "FIX_REFERENCE_CANDIDATE", "Use Project "+n, []string{"spec", "project"}, any(n))
			}
		}
	}
	var walk func(any, []string) error
	walk = func(value any, p []string) (err error) {
		defer wt.Catch(&err)
		wt.Chk(ctx.Err())
		if node := doc.location(p); node.Span().Start > span.End || node.Span().End < span.Start {
			return nil
		} else if doc.exact(p) && node.Kind() == yamlview.Scalar {
			selDoc := wt.Must(automaticQueryDocument(ctx, doc, p))
			cands := wt.Must(sqValues(ctx, selDoc.CompiledSchema, p, doc.Value))
			cur, _ := json.Marshal(value)
			wt.Each(wt.Pick(slices.ContainsFunc(cands, func(c any) bool { raw, _ := json.Marshal(c); return string(raw) == string(cur) }), nil, cands), func(c any) { add("FIX_ENUM_VALUE", fmt.Sprintf("Use %v", c), p, c) })
		}
		for k, x := range object(value) {
			wt.Chk(walk(x, appendPath(p, k)))
		}
		for i, x := range objectSlice(value) {
			wt.Chk(walk(x, appendPath(p, strconv.Itoa(i))))
		}
		return nil
	}
	return wt.Pick(walk(doc.Value, nil) == nil, out, nil)
}
func verifySafePlans(ctx context.Context, documents []Document, options DomainOptions, plans []DocumentPlan, targetCode string, requireBeforeComplete, traceFix bool) (err error) {
	options.Context = wt.Carry(options.Context, ctx)
	docsStarted, domainsStarted := 0, 0
	defer func() {
		if traceFix && options.Trace != nil {
			b, _ := json.Marshal(M{"scope": "selected-fix-invocations", "safePlans": 1, "documentAnalyses": docsStarted, "scopeDomainAnalyses": domainsStarted})
			fmt.Fprintln(options.Trace, "argocd-fix", string(b))
		}
	}()
	defer wt.Catch(&err)
	wt.Chk(ctx.Err())
	next := map[source.URI]source.Snapshot{}
	for _, p := range plans {
		snap := wt.Must(edit.Apply(p.Document.Snapshot, p.Document.Snapshot.Revision()+1, p.Plan))
		next[snap.URI()] = snap
	}
	a1, a2 := new(Analyzer), new(Analyzer)
	a1.ReuseSchemas(documents)
	a2.ReuseSchemas(documents)
	beforeDiags, afterDiags, beforeDocs, afterDocs := []Diagnostic{}, []Diagnostic{}, []Document{}, []Document{}
	for _, doc := range documents {
		_, changed := next[doc.Snapshot.URI()]
		wt.AppendIf(&beforeDocs, !changed, doc)
		wt.AppendIf(&afterDocs, !changed, doc)
	}
	for _, p := range plans {
		docsStarted += 2
		before := wt.Must(a1.Analyze(ctx, p.Document.Snapshot, p.Document.Target))
		refuseIf(requireBeforeComplete && before.Incomplete, "INDEX_INCOMPLETE", "Project rename input analysis is incomplete")
		after := wt.Must(a2.Analyze(ctx, next[p.Document.Snapshot.URI()], p.Document.Target))
		refuseIf(after.Incomplete, "INDEX_INCOMPLETE", "result analysis is incomplete")
		beforeDiags, afterDiags, beforeDocs, afterDocs = append(beforeDiags, before.Diagnostics...), append(afterDiags, after.Diagnostics...), append(beforeDocs, before.Documents...), append(afterDocs, after.Documents...)
	}
	domainsStarted += 2
	beforeDiags, afterDiags = append(beforeDiags, Domain(wt.Pick(requireBeforeComplete, documents, beforeDocs), options)...), append(afterDiags, Domain(afterDocs, options)...)
	targetURI, targetStart := "", (*Position)(nil)
	if len(plans) == 1 && targetCode != "" {
		pos, _ := plans[0].Document.Snapshot.Position(plans[0].Plan.Replacements[0].Span.Start)
		targetURI, targetStart = docURI(plans[0].Document), &Position{pos.Line, pos.UTF16Column}
	}
	counts := map[string]int{}
	wt.Each(beforeDiags, func(d Diagnostic) { wt.IncIf(d.Severity == 1, counts, d.URI+"\n"+d.Code+"\n"+d.Message, 1) })
	for _, d := range afterDiags {
		refuseIf(targetStart != nil && d.URI == targetURI && d.Code == targetCode && d.Range.Start == *targetStart, "SEMANTIC_CHANGE", "rename introduces a schema or scope error")
		k := d.URI + "\n" + d.Code + "\n" + d.Message
		wt.IncIf(d.Severity == 1, counts, k, -1)
		refuseIf(d.Severity == 1 && counts[k] < 0, "SEMANTIC_CHANGE", "rename introduces a schema or scope error")
	}
	return ctx.Err()
}
func SourceRefRenamePosition(doc Document, pos Position) (hit bool) {
	off, err := offsetOf(doc.Snapshot, pos)
	wt.DoIf(doc.Kind == "Application" && err == nil, func() {
		eachSourceRef(doc, func(p []string, _ string, _ bool) {
			sp := doc.location(p).Span()
			hit = hit || (sp.End > sp.Start && inSpan(off, sp))
		})
	})
	return hit
}
func sourceOccurrences(ctx context.Context, doc Document) (out []sourceOccurrence, err error) {
	defer wt.Catch(&err)
	refuseIf(doc.Kind != "Application" || !sourceRefsActive(doc.Target, len(objectSlice(specObj(doc)["sources"]))), "NOT_RENAME_TARGET", "rename is available for Application source ref names")
	out = []sourceOccurrence{}
	eachSourceRef(doc, func(p []string, value string, def bool) {
		wt.Chk(ctx.Err())
		name := value
		if !def {
			if !strings.HasPrefix(value, "$") {
				return
			}
			name, _, _ = strings.Cut(value[1:], "/")
		}
		refuseIf(strings.ContainsAny(name, "${}"), "DYNAMIC_REFERENCE", "dynamic source names prevent a complete rename")
		if name != "" {
			node := doc.location(p)
			raw, sp, _ := unquoteSpan(node.Raw(), node.Span())
			sp.Start += wt.B2i(!def)
			sp.End = sp.Start + len(name)
			out = append(out, sourceOccurrence{p, value, name, def, doc.exact(p) && !node.Damaged() && raw == value && !strings.ContainsAny(raw, "\r\n\\"), sp})
		}
	})
	return out, nil
}
func sourceRenameSelection(ctx context.Context, doc Document, pos Position) (r Range, placeholder string, items []sourceOccurrence, err error) {
	defer wt.Catch(&err)
	items, off := wt.Must(sourceOccurrences(ctx, doc)), wt.Must(offsetOf(doc.Snapshot, pos))
	si := slices.IndexFunc(items, func(it sourceOccurrence) bool { return it.precise && inSpan(off, it.span) })
	refuseIf(si < 0, "NOT_RENAME_TARGET", "position is not an independently editable source ref name")
	sel, defs := &items[si], 0
	for _, it := range items {
		if it.name == sel.name {
			refuseIf(!it.precise, "SOURCE_NOT_EDITABLE", "a source reference has a shared or derived location")
			defs += wt.B2i(it.definition)
		}
	}
	refuseIf(defs != 1, "AMBIGUOUS_BINDING", "source ref definition is missing or ambiguous")
	r, ok := spanRange(doc.Snapshot, sel.span)
	wt.Reqf(ok, "invalid rename span")
	return r, sel.name, items, nil
}
func PrepareSourceRefRename(ctx context.Context, doc Document, pos Position) (M, error) {
	r, name, _, err := sourceRenameSelection(ctx, doc, pos)
	return wt.Pick(err == nil, M{"range": r, "placeholder": name}, nil), err
}
func RenameSourceRef(ctx context.Context, doc Document, pos Position, newName string) (plan edit.Plan, err error) {
	defer wt.Catch(&err)
	_, placeholder, items, e := sourceRenameSelection(ctx, doc, pos)
	wt.Chk(e)
	refuseIf(!sourceRefName.MatchString(newName), "INVALID_NAME", "source ref names contain only letters, digits, underscores and hyphens")
	plan = edit.Plan{BaseRevision: doc.Snapshot.Revision()}
	wt.StopIf(newName == placeholder)
	for _, it := range items {
		refuseIf(it.name == newName, "AMBIGUOUS_BINDING", "new source ref name is already declared or referenced")
		if it.name == placeholder {
			node, val := doc.location(it.path), wt.Pick(it.definition, newName, "$"+newName+it.value[min(len(placeholder)+1, len(it.value)):])
			plan.Replacements = append(plan.Replacements, edit.Replacement{Span: node.Span(), ExpectedText: node.Raw(), NewText: string(wt.Must(json.Marshal(val)))})
		}
	}
	refuseIf(verifySafePlans(ctx, []Document{doc}, DomainOptions{}, []DocumentPlan{{doc, plan}}, "", false, false) != nil, "SEMANTIC_CHANGE", "rename introduces a schema or local semantic error")
	return plan, nil
}
func projectSite(doc Document, p []string, name string, decl bool) projectRenameSite {
	site := projectRenameSite{document: doc, path: p, name: name, declaration: decl}
	if c, ok := doc.compactLocation(p); ok {
		site.span, site.exact = c.span, c.kind == "exact"
		return site
	}
	node := doc.location(p)
	decoded, ok := decodeKey(node.Raw())
	site.span, site.exact = node.Span(), doc.exact(p) && node.Kind() == yamlview.Scalar && !node.Damaged() && !strings.ContainsAny(node.Raw(), "\r\n") && ok && decoded == name && literal(valueAt(doc.Value, p)) == name
	return site
}
func projectRenameSites(ctx context.Context, documents []Document, options DomainOptions) (sites []projectRenameSite, err error) {
	defer wt.Catch(&err)
	refuseIf(!options.Complete, "INDEX_INCOMPLETE", "Project rename requires a completely analyzed scope")
	refuseIf(options.ControlPlaneNamespace == "", "TARGET_UNKNOWN", "Project rename requires an explicit controlPlaneNamespace")
	refuseIf(options.ReferencePolicy != "closed", "REFERENCE_SCOPE_OPEN", "Project rename requires an intentionally closed reference scope")
	projName := func(v any) string {
		s, ok := v.(string)
		refuseIf(!ok || s == "" || strings.ContainsAny(s, "${}"), "DYNAMIC_REFERENCE", "an unknown or dynamic Project binding prevents a complete rename")
		return s
	}
	sites = []projectRenameSite{}
	for _, doc := range documents {
		wt.Chk(ctx.Err())
		if doc.Kind == "AppProject" {
			meta := object(doc.Value["metadata"])
			ns := literal(meta["namespace"])
			refuseIf(strings.ContainsAny(ns, "${}"), "TARGET_UNKNOWN", "an unknown Project namespace prevents a complete rename")
			wt.AppendIf(&sites, ns == options.ControlPlaneNamespace, projectSite(doc, []string{"metadata", "name"}, wt.Pick(ns == options.ControlPlaneNamespace, func() string { return projName(meta["name"]) }, func() string { return "" })(), true))
			continue
		}
		variants := []Document{doc}
		if doc.Kind == "ApplicationSet" {
			var ds []Diagnostic
			variants, ds = appSetVariants(doc)
			refuseIf(slices.ContainsFunc(ds, func(d Diagnostic) bool { return d.Severity == 1 }), "INPUT_UNAVAILABLE", "ApplicationSet projection errors prevent a complete Project rename")
		}
		for _, v := range variants {
			wt.Chk(ctx.Err())
			if v.Kind != "Application" {
				continue
			}
			spec, ok := v.Value["spec"].(M)
			if !ok {
				refuseIf(doc.Kind == "ApplicationSet", "DYNAMIC_REFERENCE", "an unknown ApplicationSet template prevents a complete Project rename")
				_, present := v.Value["spec"]
				refuseIf(present, "INPUT_UNAVAILABLE", "an unknown Application spec prevents a complete Project rename")
				continue
			}
			val, present := spec["project"]
			if !present && !v.UnknownPaths["spec/project"] {
				continue
			}
			name := projName(val)
			refuseIf(v.UnknownPaths["spec/project"], "DYNAMIC_REFERENCE", "an unknown Project field prevents a complete rename")
			if doc.Kind != "ApplicationSet" {
				sites = append(sites, projectSite(doc, []string{"spec", "project"}, name, false))
			} else if doc.compact != nil {
				loc, _ := v.compactLocation([]string{"spec", "project"})
				sites = append(sites, projectRenameSite{document: doc, name: name, span: loc.span, exact: loc.kind == "exact"})
			} else {
				p := []string{"spec", "template", "spec", "project"}
				if ov, ok := v.OverrideOrigins["spec/project"]; ok {
					matches := [][]string{}
					eachGenTemplate(specObj(doc), false, func(i int, k string, tpl M) {
						prefix := []string{"spec", "generators", strconv.Itoa(i), k, "template"}
						wt.AppendIf(&matches, len(tpl) > 0 && locate(doc.Root, prefix).Span() == ov.Span(), appendPath(prefix, "spec", "project"))
					})
					if len(matches) != 1 {
						sites = append(sites, projectRenameSite{document: doc, name: name})
						continue
					}
					p = matches[0]
				}
				sites = append(sites, projectSite(doc, p, name, false))
			}
		}
	}
	return sites, nil
}
func projectRenameSelection(ctx context.Context, documents []Document, options DomainOptions, uri string, pos Position, requireFull bool) (target *ProjectRenameTarget, sites []projectRenameSite, err error) {
	defer wt.Catch(&err)
	sites, sel := wt.Must(projectRenameSites(ctx, documents, options)), (*projectRenameSite)(nil)
	for i := range sites {
		if s := &sites[i]; docURI(s.document) == uri && s.document.compact == nil && s.exact && inSpan(wt.Must(offsetOf(s.document.Snapshot, pos)), s.span) {
			refuseIf(sel != nil && sel.name != s.name, "AMBIGUOUS_BINDING", "Project selection is ambiguous")
			sel = s
		}
	}
	refuseIf(sel == nil, "NOT_RENAME_TARGET", "position is not an independently editable Project binding")
	refuseIf(sel.name == "default", "BUILTIN_BINDING", "the built-in default Project has implicit bindings and cannot be renamed")
	decls, uris := 0, map[string]bool{}
	for _, s := range sites {
		if s.name == sel.name {
			decls += wt.B2i(s.declaration)
			refuseIf(s.document.compact != nil && requireFull, "STALE_INPUT", "every affected Project document must be reacquired before rename")
			refuseIf(s.document.compact == nil && !s.exact, "SOURCE_NOT_EDITABLE", "a Project binding has a shared, derived or unmapped source")
			uris[docURI(s.document)] = true
		}
	}
	refuseIf(decls == 0, "BINDING_NOT_FOUND", "Project declaration is missing in the control-plane namespace")
	refuseIf(decls != 1, "AMBIGUOUS_BINDING", "Project declaration is missing or ambiguous in the control-plane namespace")
	raw, _ := sel.document.Snapshot.Slice(sel.span)
	unq, sp, quoted := unquoteSpan(raw, sel.span)
	r, ok := spanRange(sel.document.Snapshot, wt.Pick(quoted && unq == sel.name, sp, sel.span))
	wt.Reqf(ok, "invalid project rename span")
	return &ProjectRenameTarget{r, sel.name, slices.Sorted(maps.Keys(uris))}, sites, nil
}
func PrepareProjectRename(ctx context.Context, documents []Document, options DomainOptions, uri string, pos Position) (*ProjectRenameTarget, error) {
	t, _, err := projectRenameSelection(ctx, documents, options, uri, pos, false)
	return t, err
}
func RenameProject(ctx context.Context, documents []Document, options DomainOptions, uri string, pos Position, newName string) (plans []DocumentPlan, err error) {
	defer wt.Catch(&err)
	target, sites, e := projectRenameSelection(ctx, documents, options, uri, pos, true)
	wt.Chk(e)
	refuseIf(newName == "default", "BUILTIN_BINDING", "the built-in default Project name has implicit bindings")
	refuseIf(len(newName) > 253 || !projectResourceName.MatchString(newName), "INVALID_NAME", "Project name must be a DNS subdomain of at most 253 characters")
	wt.SetStop(&plans, newName == target.Placeholder, []DocumentPlan{})
	refuseIf(slices.ContainsFunc(sites, func(s projectRenameSite) bool { return s.name == newName }), "AMBIGUOUS_BINDING", "new Project name is already declared or used by another binding")
	encoded, _ := json.Marshal(newName)
	byURI, seen := map[source.URI]*DocumentPlan{}, map[string]bool{}
	for _, s := range sites {
		snap := s.document.Snapshot
		key := fmt.Sprintf("%s\x00%d:%d", snap.URI(), s.span.Start, s.span.End)
		if s.name == target.Placeholder && !seen[key] {
			seen[key] = true
			wt.DoIf(byURI[snap.URI()] == nil, func() { byURI[snap.URI()] = &DocumentPlan{s.document, edit.Plan{BaseRevision: snap.Revision()}} })
			plan := byURI[snap.URI()]
			refuseIf(plan.Document.Target != s.document.Target || plan.Document.Snapshot.Revision() != snap.Revision() || plan.Document.Snapshot.Text() != snap.Text(), "STALE_INPUT", "affected document has inconsistent snapshot or target identity")
			plan.Plan.Replacements = append(plan.Plan.Replacements, edit.Replacement{Span: s.span, ExpectedText: wt.Must(snap.Slice(s.span)), NewText: string(encoded)})
		}
	}
	plans = wt.Map(target.URIs, func(u string) DocumentPlan {
		plan := byURI[source.URI(u)]
		refuseIf(plan == nil, "SOURCE_NOT_EDITABLE", "affected Project document has no proved replacement")
		slices.SortFunc(plan.Plan.Replacements, func(a, b edit.Replacement) int { return cmp.Compare(a.Span.Start, b.Span.Start) })
		return *plan
	})
	wt.Chk(verifySafePlans(ctx, documents, options, plans, "", true, false))
	return plans, nil
}
