// Package analysis performs partial local validation without filesystem or LSP I/O.
package analysis

import (
	"container/list"
	"context"
	"errors"
	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	"github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"strconv"
	"strings"
	"sync"

	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"sigs.k8s.io/yaml"
)

type Position struct {
	Line      uint32 `json:"line"`
	Character uint32 `json:"character"`
}
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}
type Diagnostic struct {
	TargetID string `json:"targetId,omitempty"`
	URI      string `json:"uri"`
	Range    Range  `json:"range"`
	Code     string `json:"code"`
	Source   string `json:"source"`
	Severity int    `json:"severity"`
	Message  string `json:"message"`
}
type Document struct {
	// compact is a detached workspace summary. Only a freshly acquired full
	// document is used for syntax queries, Schema validation or edits.
	compact         *compactDocument
	appSetExpansion applicationSetCost
	OverrideOrigins map[string]yamlview.Node
	ProjectionNodes int
	Origin          *valueOrigin
	UnknownPaths    map[string]bool
	SchemaData      map[string]any
	CompiledSchema  *schema.Schema
	Snapshot        source.Snapshot
	Root            yamlview.Node
	Value           map[string]any
	Kind            string
	Target          string
}

type Result struct {
	Documents   []Document
	Diagnostics []Diagnostic
	Incomplete  bool
}

type preparedSchema struct {
	data     map[string]any
	compiled *schema.Schema
}

// Analyzer owns immutable schema preparation and graph accounting for one result.
type Analyzer struct {
	cache             *SchemaCache
	schemas           map[string]preparedSchema
	projectionNodes   int
	projections       map[*valueOrigin]bool
	appSetBytes       int
	appSetProjections map[applicationSetIdentity]applicationSetCost
}

// An expansion identity is independent of exact/derived source provenance.
// Ordinary YAML has no Origin graph but still owns ApplicationSet work.
type applicationSetIdentity struct {
	uri      source.URI
	revision source.Revision
	span     source.Span
}

// SetSchemaCache attaches a bounded session-wide compiled schema cache.
func (a *Analyzer) SetSchemaCache(cache *SchemaCache) { a.cache = cache }

// ProjectionNodes includes retained YAML graphs and admitted ApplicationSet work.
func (a *Analyzer) ProjectionNodes() int { return a.projectionNodes }

// BeginFile keeps reusable Schema preparation while starting an independent,
// bounded file job. The CLI's aggregate analyzer does not call this method.
func (a *Analyzer) BeginFile() {
	a.projectionNodes = 0
	a.projections = nil
	a.appSetBytes = 0
	a.appSetProjections = nil
}

// ReuseProjections charges immutable graphs and admitted expansions once without
// retaining text. Both node and string admission are atomic across all documents.
func (a *Analyzer) ReuseProjections(documents []Document) bool {
	pending := map[*valueOrigin]int{}
	expansions := map[applicationSetIdentity]applicationSetCost{}
	for _, doc := range documents {
		graphNodes := doc.ProjectionNodes - doc.appSetExpansion.nodes
		if graphNodes < 0 || doc.appSetExpansion.nodes < 0 || doc.appSetExpansion.bytes < 0 {
			return false
		}
		if doc.Origin != nil && !a.projections[doc.Origin] {
			pending[doc.Origin] = graphNodes
		}
		if doc.appSetExpansion.nodes != 0 || doc.appSetExpansion.bytes != 0 {
			identity := applicationSetIdentity{doc.Snapshot.URI(), doc.Snapshot.Revision(), doc.Root.Span()}
			if _, charged := a.appSetProjections[identity]; !charged {
				expansions[identity] = doc.appSetExpansion
			}
		}
	}
	total := a.projectionNodes
	bytes := a.appSetBytes
	for _, nodes := range pending {
		if nodes > maxProjectionNodes-total {
			return false
		}
		total += nodes
	}
	for _, cost := range expansions {
		if cost.nodes > maxProjectionNodes-total || cost.bytes > maxApplicationSetExpansionBytes-bytes {
			return false
		}
		total += cost.nodes
		bytes += cost.bytes
	}
	if a.projections == nil {
		a.projections = map[*valueOrigin]bool{}
	}
	for origin := range pending {
		a.projections[origin] = true
	}
	if a.appSetProjections == nil {
		a.appSetProjections = map[applicationSetIdentity]applicationSetCost{}
	}
	for identity, cost := range expansions {
		a.appSetProjections[identity] = cost
	}
	a.projectionNodes = total
	a.appSetBytes = bytes
	return true
}

// ReuseSchemas borrows only immutable preparation from completed documents.
// The caller owns the previous result lifetime; no documents are retained here.
func (a *Analyzer) ReuseSchemas(documents []Document) {
	if a.schemas == nil {
		a.schemas = map[string]preparedSchema{}
	}
	for _, doc := range documents {
		if doc.compact != nil {
			continue
		}
		a.schemas[doc.Target+"/"+doc.Kind] = preparedSchema{doc.SchemaData, doc.CompiledSchema}
	}
}

// ParsedFile binds a parser view to its original immutable source snapshot.
// Its private fields prevent callers from pairing a view with different text.
type ParsedFile struct {
	snapshot source.Snapshot
	view     yamlview.View
}

// ParseFile performs bounded, cancellable syntax parsing without diagnostic-pass accounting.
func ParseFile(ctx context.Context, s source.Snapshot) (ParsedFile, error) {
	view, err := parseView(ctx, s, "source")
	return ParsedFile{snapshot: s, view: view}, err
}

func (a *Analyzer) Analyze(ctx context.Context, s source.Snapshot, target string) (Result, error) {
	parsed, err := ParseFile(ctx, s)
	if err != nil {
		return Result{Diagnostics: []Diagnostic{}}, err
	}
	return a.AnalyzeParsed(ctx, parsed, target)
}

// AnalyzeParsed consumes a successfully parsed file. Analysis and budget accounting
// remain serial on this Analyzer; parsing itself does not mutate it.
func (a *Analyzer) AnalyzeParsed(ctx context.Context, parsed ParsedFile, target string) (Result, error) {
	result := Result{Diagnostics: []Diagnostic{}}
	s, view := parsed.snapshot, parsed.view
	result.Incomplete = len(view.Issues()) > 0
	emit := func(node yamlview.Node, code, message string) {
		a, e1 := s.Position(node.Span().Start)
		b, e2 := s.Position(node.Span().End)
		if e1 != nil || e2 != nil {
			return
		}
		result.Diagnostics = append(result.Diagnostics, Diagnostic{URI: string(s.URI()), Range: Range{Position{a.Line, a.UTF16Column}, Position{b.Line, b.UTF16Column}}, Code: code, Source: "argocd-ls", Severity: 1, Message: message})
	}
	for _, doc := range view.Documents() {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		root := doc.Root()
		raw, err := s.Slice(doc.Span())
		if err != nil {
			return result, err
		}
		api, resourceKind := "", ""
		// CST scalar views omit tag wrappers. Potential tag syntax must be
		// interpreted by projection, rather than used as an early identity hint.
		if !strings.Contains(raw, "!") {
			api, resourceKind = ownershipHints(root)
		}
		hintOwned := api == "argoproj.io/v1alpha1" && (resourceKind == "Application" || resourceKind == "AppProject" || resourceKind == "ApplicationSet")
		if (api != "" && api != "argoproj.io/v1alpha1") || (resourceKind != "" && resourceKind != "Application" && resourceKind != "AppProject" && resourceKind != "ApplicationSet") {
			continue
		}
		if !doc.Complete() {
			result.Incomplete = true
			continue
		}
		projected, err := projectValuesWithin(ctx, s, doc, maxProjectionNodes-a.projectionNodes)
		if err != nil {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			if hintOwned || projected.Owned || !projected.IdentityKnown {
				result.Incomplete = true
			}
			if hintOwned || projected.Owned {
				failure := err.(*projectionError)
				emit(root, failure.Code, failure.Message)
			}
			continue
		}
		value := projected.Value
		api = literal(object(value)["apiVersion"])
		resourceKind = literal(object(value)["kind"])
		if api != "argoproj.io/v1alpha1" || (resourceKind != "Application" && resourceKind != "AppProject" && resourceKind != "ApplicationSet") {
			continue
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		expansion := applicationSetCost{}
		if resourceKind == "ApplicationSet" {
			// A reused immutable identity has already reserved its expansion;
			// do not charge it twice when this source is analyzed again.
			identity := applicationSetIdentity{s.URI(), s.Revision(), root.Span()}
			previous := a.appSetProjections[identity]
			expansion, err = applicationSetExpansion(ctx, object(value), maxProjectionNodes-a.projectionNodes-projected.Nodes+previous.nodes, maxApplicationSetExpansionBytes-a.appSetBytes+previous.bytes)
			if err != nil {
				if ctx.Err() != nil {
					return result, ctx.Err()
				}
				result.Incomplete = true
				failure := err.(*projectionError)
				emit(root, failure.Code, failure.Message)
				continue
			}
		}
		key := target + "/" + resourceKind
		prepared, ok := a.schemas[key]
		if ok {
			worktrace.Add(ctx, "schemaReuseHits", 1)
		}
		if !ok {
			var e error
			if a.cache != nil {
				prepared, e = a.cache.get(ctx, target, api, resourceKind)
			} else {
				prepared, e = loadAndCompileSchema(ctx, target, api, resourceKind)
			}
			if e != nil {
				return result, e
			}
			if a.schemas == nil {
				a.schemas = map[string]preparedSchema{}
			}
			a.schemas[key] = prepared
		}
		unknownPaths := map[string]bool{}
		document := Document{ProjectionNodes: projected.Nodes + expansion.nodes, appSetExpansion: expansion, Snapshot: s, Root: root, Value: object(value), Origin: projected.Origin, Kind: resourceKind, Target: target, SchemaData: prepared.data, CompiledSchema: prepared.compiled}
		a.ReuseProjections([]Document{document})
		if document.Value != nil {
			result.Documents = append(result.Documents, document)
			unknownFields, queryErr := UnknownFields(ctx, document)
			if queryErr != nil {
				result.Incomplete = true
				return result, queryErr
			}
			for _, unknown := range unknownFields {
				unknownPaths[strings.Join(unknown.Path, "/")] = true
				d := diagnostic(document, unknown.Path, "SCHEMA_UNKNOWN_FIELD", 2, "Field is not declared by this target Schema")
				d.Range = nodeRange(document, unknown.Key)
				result.Diagnostics = append(result.Diagnostics, d)
			}
		}
		compiled := prepared.compiled
		if err := validateSchema(ctx, compiled, value); err != nil {
			validation, ok := err.(*schema.ValidationError)
			if !ok {
				return result, err
			}
			if target == "auto" {
				validation = closestVersionError(validation, unknownPaths)
			}
			var collect func(*schema.ValidationError)
			collect = func(e *schema.ValidationError) {
				if len(e.Causes) > 0 {
					for _, child := range e.Causes {
						collect(child)
					}
					return
				}
				if extra, ok := e.ErrorKind.(*kind.AdditionalProperties); ok && target == "auto" {
					for _, name := range extra.Properties {
						parts := appendPath(e.InstanceLocation, name)
						if !unknownPaths[strings.Join(parts, "/")] {
							emit(document.location(parts), "SCHEMA_VERSION_COMBINATION", "This field combination is not declared by any supported Argo CD release")
						}
					}
					return
				}
				if required, ok := e.ErrorKind.(*kind.Required); ok {
					for _, field := range required.Missing {
						emit(document.location(e.InstanceLocation), "SCHEMA_REQUIRED", document.locationMessage(e.InstanceLocation, "Missing required field "+strings.Join(appendPath(e.InstanceLocation, field), ".")))
					}
					return
				}
				code := "SCHEMA_CONSTRAINT"
				switch e.ErrorKind.(type) {
				case *kind.Type:
					code = "SCHEMA_TYPE"
				}
				node := document.location(e.InstanceLocation)
				emit(node, code, document.locationMessage(e.InstanceLocation, e.Error()))
			}
			collect(validation)
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
	}
	return result, nil
}

// Root compatibility failure contains one cause per whole-release variant.
// Report the closest variant's actionable errors rather than hundreds of copies.
// Unknown names already have their own warning and do not influence selection.
func closestVersionError(e *schema.ValidationError, unknown map[string]bool) *schema.ValidationError {
	if _, ok := e.ErrorKind.(*kind.AnyOf); ok && len(e.InstanceLocation) == 0 && len(e.Causes) > 0 {
		best := e.Causes[0]
		score := versionErrorScore(best, unknown)
		for _, cause := range e.Causes[1:] {
			if current := versionErrorScore(cause, unknown); current < score {
				best, score = cause, current
			}
		}
		return best
	}
	for i, child := range e.Causes {
		e.Causes[i] = closestVersionError(child, unknown)
	}
	return e
}

func versionErrorScore(e *schema.ValidationError, unknown map[string]bool) int {
	if len(e.Causes) > 0 {
		total := 0
		for _, child := range e.Causes {
			total += versionErrorScore(child, unknown)
		}
		return total
	}
	if extra, ok := e.ErrorKind.(*kind.AdditionalProperties); ok {
		total := 0
		for _, name := range extra.Properties {
			if !unknown[strings.Join(appendPath(e.InstanceLocation, name), "/")] {
				total += 100
			}
		}
		return total
	}
	if required, ok := e.ErrorKind.(*kind.Required); ok {
		return len(required.Missing)
	}
	return 1
}

// Early ownership hints require unique literal keys. An unresolved key might
// name the same field, so only the full projection can establish its identity.
func ownershipHints(n yamlview.Node) (api, kind string) {
	apiSeen, kindSeen := false, false
	apiDuplicate, kindDuplicate := false, false
	for _, member := range n.Members() {
		if member.Key.Kind() != yamlview.Scalar {
			return "", ""
		}
		key := member.Key.Raw()
		switch key {
		case "apiVersion", "kind", "metadata", "spec", "status":
		default:
			if yaml.UnmarshalStrict([]byte(key), &key) != nil {
				return "", ""
			}
		}
		switch key {
		case "apiVersion":
			if apiSeen {
				apiDuplicate = true
				continue
			}
			apiSeen = true
			if yaml.UnmarshalStrict([]byte(member.Value.Raw()), &api) != nil {
				api = ""
			}
		case "kind":
			if kindSeen {
				kindDuplicate = true
				continue
			}
			kindSeen = true
			if yaml.UnmarshalStrict([]byte(member.Value.Raw()), &kind) != nil {
				kind = ""
			}
		}
	}
	if apiDuplicate {
		api = ""
	}
	if kindDuplicate {
		kind = ""
	}
	return api, kind
}

func locate(n yamlview.Node, parts []string) yamlview.Node {
	for _, part := range parts {
		found := false
		if n.Kind() == yamlview.Mapping {
			for _, m := range n.Members() {
				raw := m.Key.Raw()
				var k string
				switch raw {
				case "apiVersion", "kind", "metadata", "spec", "status", "project":
					// These exact spellings decode to the same string. All other
					// keys retain strict decoding, including quoted spellings.
					k = raw
				default:
					if yaml.UnmarshalStrict([]byte(raw), &k) != nil {
						continue
					}
				}
				if k == part {
					n = m.Value
					if n.Kind() == yamlview.Empty {
						n = m.Key
					}
					found = true
					break
				}
			}
		} else if n.Kind() == yamlview.Sequence {
			i, err := strconv.Atoi(part)
			elements := n.Elements()
			if err == nil && i >= 0 && i < len(elements) {
				n = elements[i]
				found = true
			}
		}
		if !found {
			return n
		}
	}
	return n
}

const DefaultSchemaCacheEntries = 16

type schemaFlight struct {
	done     chan struct{}
	prepared preparedSchema
	err      error
}

type schemaCacheEntry struct {
	key      string
	prepared preparedSchema
}

// SchemaCache bounds immutable compiled schemas shared across one session and
// coalesces concurrent cold compiles for identical schema content. It retains
// neither documents, source snapshots, nor caller contexts.
type SchemaCache struct {
	maxEntries int
	mu         sync.Mutex
	entries    map[string]*list.Element
	order      *list.List
	inflight   map[string]*schemaFlight
}

func NewSchemaCache(maxEntries int) *SchemaCache {
	if maxEntries <= 0 {
		maxEntries = DefaultSchemaCacheEntries
	}
	return &SchemaCache{
		maxEntries: maxEntries,
		entries:    map[string]*list.Element{},
		order:      list.New(),
		inflight:   map[string]*schemaFlight{},
	}
}

func schemaCacheKey(target, apiVersion, kind string) string {
	if hash := assets.SchemaHash(target, apiVersion, kind); hash != "" {
		return hash
	}
	return target + "\x00" + apiVersion + "\x00" + kind
}

func (c *SchemaCache) get(ctx context.Context, target, apiVersion, kind string) (preparedSchema, error) {
	if err := ctx.Err(); err != nil {
		return preparedSchema{}, err
	}
	key := schemaCacheKey(target, apiVersion, kind)
	for {
		c.mu.Lock()
		if elem, ok := c.entries[key]; ok {
			c.order.MoveToFront(elem)
			prepared := elem.Value.(*schemaCacheEntry).prepared
			c.mu.Unlock()
			worktrace.Add(ctx, "schemaReuseHits", 1)
			return prepared, nil
		}
		if flight, ok := c.inflight[key]; ok {
			c.mu.Unlock()
			select {
			case <-flight.done:
				if flight.err == nil {
					worktrace.Add(ctx, "schemaReuseHits", 1)
					return flight.prepared, nil
				}
				if ctx.Err() != nil {
					return preparedSchema{}, ctx.Err()
				}
				if errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded) {
					continue
				}
				return preparedSchema{}, flight.err
			case <-ctx.Done():
				return preparedSchema{}, ctx.Err()
			}
		}
		flight := &schemaFlight{done: make(chan struct{})}
		c.inflight[key] = flight
		c.mu.Unlock()

		prepared, err := loadAndCompileSchema(ctx, target, apiVersion, kind)

		c.mu.Lock()
		flight.prepared, flight.err = prepared, err
		delete(c.inflight, key)
		if err == nil {
			c.insertLocked(key, prepared)
		}
		close(flight.done)
		c.mu.Unlock()
		if err != nil {
			return preparedSchema{}, err
		}
		if err := ctx.Err(); err != nil {
			return preparedSchema{}, err
		}
		return prepared, nil
	}
}

func (c *SchemaCache) put(target, apiVersion, kind string, prepared preparedSchema) {
	if c == nil || prepared.compiled == nil {
		return
	}
	key := schemaCacheKey(target, apiVersion, kind)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.insertLocked(key, prepared)
}

func (c *SchemaCache) insertLocked(key string, prepared preparedSchema) {
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&schemaCacheEntry{key: key, prepared: prepared})
	c.entries[key] = elem
	for c.order.Len() > c.maxEntries {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*schemaCacheEntry).key)
	}
}

func loadAndCompileSchema(ctx context.Context, target, apiVersion, kind string) (preparedSchema, error) {
	data, err := assets.SchemaDataContext(ctx, target, apiVersion, kind)
	if err != nil {
		return preparedSchema{}, err
	}
	compiled, err := assets.CompileSchemaContext(ctx, data)
	if err != nil {
		return preparedSchema{}, err
	}
	return preparedSchema{data: data, compiled: compiled}, nil
}
