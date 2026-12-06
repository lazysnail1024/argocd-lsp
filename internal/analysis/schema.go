package analysis

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/lazysnail1024/argocd-lsp/internal/assets"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemavalidate"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlvalue"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
)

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
	if wt.From(ctx) != nil {
		defer wt.Measure(ctx, "schemaValidations", "schemaValidationNs")()
	}
	return schemavalidate.Validate(c, v)
}

func validateSchemaMemo(ctx context.Context, c *schema.Schema, v any, memo *schemavalidate.Memo) error {
	if wt.From(ctx) != nil {
		defer wt.Measure(ctx, "schemaValidations", "schemaValidationNs")()
	}
	return schemavalidate.ValidateMemo(c, v, memo)
}

func projectValues(ctx context.Context, s source.Snapshot, doc yamlview.Document) (projectedValue, error) {
	return projectValuesWithin(ctx, s, doc, maxProjectionNodes)
}

func projectValuesWithin(ctx context.Context, s source.Snapshot, doc yamlview.Document, allowance int) (projectedValue, error) {
	if wt.From(ctx) != nil {
		defer wt.Measure(ctx, "projectionCalls", "projectionNs")()
	}
	p, err := yamlvalue.Project(ctx, s, doc, yamlvalue.Options{MaxNodes: allowance, Fields: []string{"apiVersion", "kind"}})
	api, k := p.Fields["apiVersion"], p.Fields["kind"]
	owned := isOwned(api, k)
	return projectedValue{p.Value, p.Origin, p.Nodes, owned || (api != "" && api != argoAPIVersion) || (k != "" && !isOwnedKind(k)), owned}, err
}

func NewSchemaCache(maxEntries int) *SchemaCache {
	if maxEntries <= 0 {
		maxEntries = DefaultSchemaCacheEntries
	}
	return &SchemaCache{maxEntries: maxEntries, inflight: map[string]*schemaFlight{}}
}

func (c *SchemaCache) moveFront(idx int) schemaCacheEntry {
	e := c.entries[idx]
	copy(c.entries[1:idx+1], c.entries[:idx])
	c.entries[0] = e
	return e
}

func (c *SchemaCache) get(ctx context.Context, target, api, k string) (preparedSchema, error) {
	if err := ctx.Err(); err != nil {
		return preparedSchema{}, err
	}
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
				if fl.err == nil {
					wt.Add(ctx, "schemaReuseHits", 1)
					return fl.prepared, nil
				}
				if err := ctx.Err(); err != nil {
					return preparedSchema{}, err
				}
				if !errors.Is(fl.err, context.Canceled) && !errors.Is(fl.err, context.DeadlineExceeded) {
					return preparedSchema{}, fl.err
				}
				continue
			case <-ctx.Done():
				return preparedSchema{}, ctx.Err()
			}
		}
		fl := &schemaFlight{done: make(chan struct{})}
		c.inflight[key] = fl
		c.mu.Unlock()
		prepared, e := loadAndCompileSchema(ctx, target, api, k)
		c.mu.Lock()
		fl.prepared, fl.err = prepared, e
		delete(c.inflight, key)
		if e == nil {
			c.insertLocked(key, prepared)
		}
		close(fl.done)
		c.mu.Unlock()
		return prepared, cmp.Or(e, ctx.Err())
	}
}

func (c *SchemaCache) insertLocked(key string, p preparedSchema) {
	for i := range c.entries {
		if c.entries[i].key == key {
			c.moveFront(i)
			return
		}
	}
	if len(c.entries) < c.maxEntries {
		c.entries = append(c.entries, schemaCacheEntry{})
	}
	copy(c.entries[1:], c.entries[:len(c.entries)-1])
	c.entries[0] = schemaCacheEntry{key, p}
}

func loadAndCompileSchema(ctx context.Context, target, api, k string) (preparedSchema, error) {
	data, err := assets.SchemaDataContext(ctx, target, api, k)
	if err != nil {
		return preparedSchema{}, err
	}
	compiled, err := assets.CompileSchemaContext(ctx, data)
	if err != nil {
		return preparedSchema{}, err
	}
	return preparedSchema{data, compiled, &lazySchemaMeta{}}, nil
}

func UnknownFields(ctx context.Context, doc Document) ([]Field, error) {
	var preserveLocs map[string]bool
	hasPreserveCache, hasPreserveOnRef := false, false
	if doc.meta != nil && doc.SchemaData != nil {
		preserveLocs, hasPreserveOnRef = doc.meta.preserveLocations(doc.SchemaData)
		hasPreserveCache = true
	}
	if !hasPreserveOnRef {
		if prep := doc.meta.prepared(doc.CompiledSchema); prep != nil {
			return unknownFieldsPrepared(ctx, doc, prep, preserveLocs, hasPreserveCache)
		}
	}
	return unknownFieldsStateless(ctx, doc, preserveLocs, hasPreserveCache)
}

func unknownFieldsPrepared(ctx context.Context, doc Document, prep *schemaquery.Prepared, preserveLocs map[string]bool, hasPreserveCache bool) ([]Field, error) {
	fields := []Field{}
	pathBuf := make([]string, 0, 16)
	traced := wt.From(ctx) != nil
	var visit func(any, schemaquery.Cursor) error
	visit = func(value any, cur schemaquery.Cursor) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if cur.Empty() {
			return nil
		}
		if items, ok := value.([]any); ok {
			for i, x := range items {
				switch x.(type) {
				case M, []any:
					nextCur, err := cur.StepItem(ctx, i, x, schemaquery.Limits{})
					if err != nil {
						return err
					}
					pathBuf = append(pathBuf, itoaFast(i))
					if err := visit(x, nextCur); err != nil {
						return err
					}
					pathBuf = pathBuf[:len(pathBuf)-1]
				}
			}
			return nil
		}
		obj, ok := value.(M)
		if !ok {
			return nil
		}
		if traced {
			wt.Add(ctx, "schemaQueryLookup", 1)
			wt.Add(ctx, "schemaQueries", 1)
		}
		nodes := cur.Nodes()
		if len(nodes) == 0 {
			return nil
		}
		additional, open, hasAnyProps := false, false, false
		for _, node := range nodes {
			if hasPreserveCache {
				if len(preserveLocs) > 0 {
					_, frag, _ := strings.Cut(node.Location, "#")
					if preserveLocs[frag] {
						return nil
					}
				}
			} else if preservesUnknown(doc.SchemaData, node.Location) {
				return nil
			}
			if len(node.Properties) > 0 {
				hasAnyProps = true
			}
			if b, ok := node.AdditionalProperties.(bool); ok && b {
				open = true
			} else if _, isSchema := node.AdditionalProperties.(*schema.Schema); isSchema {
				additional = true
			}
			if !open && node.Types != nil && len(node.Properties) == 0 && node.Ref == nil && len(node.AllOf)+len(node.AnyOf)+len(node.OneOf) == 0 && node.AdditionalProperties == nil && (*node.Types&jtObject) != 0 {
				open = true
			}
		}
		var singleProps map[string]*schema.Schema
		if len(nodes) == 1 {
			singleProps = nodes[0].Properties
		}
		var unionProps map[string]bool
		for key, x := range obj {
			declared := false
			if singleProps != nil {
				_, declared = singleProps[key]
			} else {
				for _, node := range nodes {
					if _, ok := node.Properties[key]; ok {
						declared = true
						break
					}
				}
			}
			if declared || additional {
				switch x.(type) {
				case M, []any:
					nextCur, err := cur.StepProperty(ctx, key, x, schemaquery.Limits{})
					if err != nil {
						return err
					}
					pathBuf = append(pathBuf, key)
					if err := visit(x, nextCur); err != nil {
						return err
					}
					pathBuf = pathBuf[:len(pathBuf)-1]
				}
			} else if !open && hasAnyProps {
				if singleProps == nil && unionProps == nil {
					unionProps = make(map[string]bool, 32)
					for _, node := range nodes {
						for name := range node.Properties {
							unionProps[name] = true
						}
					}
				}
				fields = append(fields, buildUnknownField(doc, pathBuf, key, obj, singleProps, unionProps))
			}
		}
		return nil
	}
	rootCur, err := prep.Root(ctx, doc.Value, schemaquery.Limits{})
	if err != nil {
		return []Field{}, err
	}
	if err := visit(doc.Value, rootCur); err != nil {
		return []Field{}, err
	}
	if len(fields) > 1 {
		slices.SortStableFunc(fields, func(a, b Field) int { return cmp.Compare(strings.Join(a.Path, "/"), strings.Join(b.Path, "/")) })
	}
	return fields, nil
}

func unknownFieldsStateless(ctx context.Context, doc Document, preserveLocs map[string]bool, hasPreserveCache bool) ([]Field, error) {
	fields := []Field{}
	pathBuf := make([]string, 0, 16)
	var visit func(any) error
	visit = func(value any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if items, ok := value.([]any); ok {
			for i, x := range items {
				switch x.(type) {
				case M, []any:
					pathBuf = append(pathBuf, itoaFast(i))
					if err := visit(x); err != nil {
						return err
					}
					pathBuf = pathBuf[:len(pathBuf)-1]
				}
			}
			return nil
		}
		obj, ok := value.(M)
		if !ok {
			return nil
		}
		q, err := sqLookup(ctx, doc.CompiledSchema, pathBuf, doc.Value)
		if err != nil {
			return err
		}
		if len(q.Nodes) == 0 {
			return nil
		}
		additional, open, hasAnyProps := false, false, false
		for _, node := range q.Nodes {
			if hasPreserveCache {
				if len(preserveLocs) > 0 {
					_, frag, _ := strings.Cut(node.Location, "#")
					if preserveLocs[frag] {
						return nil
					}
				}
			} else if preservesUnknown(doc.SchemaData, node.Location) {
				return nil
			}
			if len(node.Properties) > 0 {
				hasAnyProps = true
			}
			if b, ok := node.AdditionalProperties.(bool); ok && b {
				open = true
			} else if _, isSchema := node.AdditionalProperties.(*schema.Schema); isSchema {
				additional = true
			}
			if !open && node.Types != nil && len(node.Properties) == 0 && node.Ref == nil && len(node.AllOf)+len(node.AnyOf)+len(node.OneOf) == 0 && node.AdditionalProperties == nil && (*node.Types&jtObject) != 0 {
				open = true
			}
		}
		var singleProps map[string]*schema.Schema
		if len(q.Nodes) == 1 {
			singleProps = q.Nodes[0].Properties
		}
		var unionProps map[string]bool
		for key, x := range obj {
			declared := false
			if singleProps != nil {
				_, declared = singleProps[key]
			} else {
				for _, node := range q.Nodes {
					if _, ok := node.Properties[key]; ok {
						declared = true
						break
					}
				}
			}
			if declared || additional {
				switch x.(type) {
				case M, []any:
					pathBuf = append(pathBuf, key)
					if err := visit(x); err != nil {
						return err
					}
					pathBuf = pathBuf[:len(pathBuf)-1]
				}
			} else if !open && hasAnyProps {
				if singleProps == nil && unionProps == nil {
					unionProps = make(map[string]bool, 32)
					for _, node := range q.Nodes {
						for name := range node.Properties {
							unionProps[name] = true
						}
					}
				}
				fields = append(fields, buildUnknownField(doc, pathBuf, key, obj, singleProps, unionProps))
			}
		}
		return nil
	}
	if err := visit(doc.Value); err != nil {
		return []Field{}, err
	}
	if len(fields) > 1 {
		slices.SortStableFunc(fields, func(a, b Field) int { return cmp.Compare(strings.Join(a.Path, "/"), strings.Join(b.Path, "/")) })
	}
	return fields, nil
}

func preservesUnknown(data M, location string) bool {
	_, frag, _ := strings.Cut(location, "#")
	ptr, err := url.PathUnescape(frag)
	if err != nil || (ptr != "" && !strings.HasPrefix(ptr, "/")) {
		return false
	}
	value := any(data)
	if ptr != "" {
		rest := ptr[1:]
		for {
			slash := strings.IndexByte(rest, '/')
			var part string
			if slash < 0 {
				part = rest
			} else {
				part = rest[:slash]
			}
			if strings.IndexByte(part, '~') >= 0 {
				part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			}
			value = valueAt(value, []string{part})
			if value == nil || slash < 0 {
				break
			}
			rest = rest[slash+1:]
		}
	}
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
			sub := 0
			if x != y {
				sub = 1
			}
			row[j+1], last = min(row[j]+1, row[j+1]+1, last+sub), row[j+1]
		}
	}
	return row[len(right)]
}
