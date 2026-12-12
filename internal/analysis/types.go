// Package analysis performs partial local validation without filesystem or LSP I/O.
package analysis

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlvalue"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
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
		"INDEX_INCOMPLETE":           "Wait for indexing to finish; if it remains incomplete, correct unavailable or malformed files in this scope.",
		"AMBIGUOUS_BINDING":          "Resolve duplicate or ambiguous definitions in the selected scope, then request the operation again.",
		"TARGET_UNKNOWN":             "Review the intended control-plane namespace and configure it explicitly only when it is known.",
		"AFFECTED_FILE_NOT_OPEN":     "Open each listed affected file in the editor, then request the operation again.",
		"DYNAMIC_REFERENCE":          "Use a literal binding or inspect an explicitly rendered manifest; dynamic bindings cannot prove a safe rename.",
		"STALE_INPUT":                "Request the operation again using the current buffer and configuration.",
		"REFERENCE_SCOPE_OPEN":       "Review the scope's reference policy; only a scope intentionally declared closed can authorize a cross-resource rename.",
		"SOURCE_NOT_EDITABLE":        "Select a directly editable literal; shared, derived or unmapped source locations cannot be edited safely.",
		"BINDING_NOT_FOUND":          "Select a binding with a unique definition in the selected scope.",
		"NOT_RENAME_TARGET":          "Select an Application source ref or an AppProject binding supported by Rename.",
		"NOT_REFERENCE_TARGET":       "Select an Application source ref or an AppProject declaration or reference.",
		"REFERENCE_COVERAGE_UNKNOWN": "Inspect the reported shared, derived or unknown uses; the available static locations do not prove absence of other uses.",
		"CLIENT_CAPABILITY_MISSING":  "Use a client supporting versioned documentChanges for safe edits.",
		"INPUT_UNAVAILABLE":          "Correct the unavailable input or configuration, then request analysis again.",
		"OUTSIDE_WORKSPACE":          "Open the containing folder explicitly in the editor; the server does not scan arbitrary parent folders.",
		"ISOLATED_DOCUMENT":          "This file is excluded from the workspace index. Review the exclusion configuration if it should participate in this scope.",
		"INVALID_NAME":               "Choose a valid unused name and request Rename again.",
		"SEMANTIC_CHANGE":            "Resolve the reported semantic conflict before renaming.",
		"BUILTIN_BINDING":            "The default Project has implicit uses; choose a separately declared Project.",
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
	MarkupContent struct {
		Kind  string `json:"kind"`
		Value string `json:"value"`
	}
	Hover struct {
		Contents MarkupContent `json:"contents"`
		Range    Range         `json:"range"`
	}
	RenamePrepareResult struct {
		Range       Range  `json:"range"`
		Placeholder string `json:"placeholder"`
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
	CompatibilityUnknown struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Range   *Range `json:"range,omitempty"`
	}
	CompatibilityExclusion struct {
		Versions             []string     `json:"versions"`
		Diagnostics          []Diagnostic `json:"diagnostics"`
		DiagnosticsTruncated bool         `json:"diagnosticsTruncated,omitempty"`
	}
	CompatibilitySelectedTarget struct {
		Version          string `json:"version"`
		SchemaCandidate  *bool  `json:"schemaCandidate,omitempty"`
		ModeledCandidate *bool  `json:"modeledCandidate,omitempty"`
	}
	CompatibilityResource struct {
		Kind                string                      `json:"kind"`
		Name                string                      `json:"name"`
		Range               Range                       `json:"range"`
		SchemaCandidates    []string                    `json:"schemaCandidates"`
		SemanticCandidates  []string                    `json:"semanticCandidates"`
		Candidates          []string                    `json:"candidates"`
		SchemaExclusions    []CompatibilityExclusion    `json:"schemaExclusions"`
		SemanticExclusions  []CompatibilityExclusion    `json:"semanticExclusions"`
		CoveredRuleIDs      []string                    `json:"coveredRuleIds"`
		ModeledRuleCoverage string                      `json:"modeledRuleCoverage"`
		Unknowns            []CompatibilityUnknown      `json:"unknowns"`
		SelectedTarget      CompatibilitySelectedTarget `json:"selectedTarget"`
	}
	CompatibilityCatalog struct {
		SHA256                   string                  `json:"sha256"`
		ReleaseCount             int                     `json:"releaseCount"`
		CompatibilitySHA256      string                  `json:"compatibilitySHA256"`
		RuleEvidenceSHA256       string                  `json:"ruleEvidenceSHA256"`
		HistoricalEvidenceSHA256 string                  `json:"historicalEvidenceSHA256"`
		EvidenceCoverage         assets.EvidenceCoverage `json:"evidenceCoverage"`
	}
	CompatibilityReport struct {
		SchemaVersion  int                     `json:"schemaVersion"`
		Label          string                  `json:"label"`
		Root           string                  `json:"root"`
		Scope          string                  `json:"scope"`
		ScopeSemantics string                  `json:"scopeSemantics"`
		InputIdentity  any                     `json:"inputIdentity"`
		Catalog        CompatibilityCatalog    `json:"catalog"`
		Complete       bool                    `json:"complete"`
		Resources      []CompatibilityResource `json:"resources"`
		Unknowns       []CompatibilityUnknown  `json:"unknowns"`
		NotEvaluated   []string                `json:"notEvaluated"`
	}
	DocumentPlan struct {
		Document Document
		Plan     edit.Plan
	}
	Document struct {
		compact           *compactDocument
		meta              *lazySchemaMeta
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
		meta     *lazySchemaMeta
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
		ResolveLocalFile                       func(ctx context.Context, repoURL, targetRevision, sourcePath, relPath string) (string, bool)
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
		span        source.Span
		position    Range
		kind        string
		exactScalar bool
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
func decodeKey(r string) (k string, ok bool) { return decodeKeyFast(r) }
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
	locs := locations
	if locs == nil {
		locs = []Location{}
	}
	return &Refusal{
		ReasonCode:       code,
		Message:          message,
		RelatedLocations: locs,
		NextStep:         cmp.Or(refusalSteps[code], "Review the reported condition and request the operation again after correcting it."),
	}
}
func ExplainRefusal(err error) *Refusal {
	if err == nil {
		return nil
	}
	var r *Refusal
	if errors.As(err, &r) {
		return r
	}
	return Refuse("INPUT_UNAVAILABLE", fmt.Sprint(err))
}
func (doc Document) origin(parts []string) valueOrigin {
	if doc.compact != nil {
		loc, _ := doc.compactLocation(parts)
		return valueOrigin{Kind: loc.kind}
	}
	if len(doc.OverrideOrigins) > 0 {
		for n := len(parts); n >= 0; n-- {
			if node, ok := doc.OverrideOrigins[strings.Join(parts[:n], "/")]; ok {
				return valueOrigin{Node: node, Kind: "derived"}
			}
		}
		prefix := strings.Join(parts, "/") + "/"
		var bestKey string
		var bestNode yamlview.Node
		found := false
		for p, node := range doc.OverrideOrigins {
			if strings.HasPrefix(p, prefix) && (!found || p < bestKey) {
				bestKey, bestNode, found = p, node, true
			}
		}
		if found {
			return valueOrigin{Node: bestNode, Kind: "derived"}
		}
	}
	if doc.Origin == nil {
		return valueOrigin{Node: locate(doc.Root, parts), Kind: "exact"}
	}
	return doc.Origin.At(parts)
}
func (doc Document) exact(parts []string) bool             { return doc.origin(parts).Kind == "exact" }
func (doc Document) location(parts []string) yamlview.Node { return doc.origin(parts).Node }
func (doc Document) locationMessage(parts []string, msg string) string {
	switch doc.origin(parts).Kind {
	case "derived":
		return msg + " (derived YAML value; shown at alias/merge use)"
	case "ambiguous":
		return msg + " (shared anchor value; not an independent edit target)"
	default:
		return msg
	}
}
func (doc Document) originBelow(parts []string) *valueOrigin {
	if doc.Origin == nil {
		return nil
	}
	o := doc.origin(parts)
	return &o
}
