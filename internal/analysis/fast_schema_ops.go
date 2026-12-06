package analysis

import (
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	schema "github.com/santhosh-tekuri/jsonschema/v6"
)

var jtObject = func() schema.Types {
	var t schema.Types
	t.Add("object")
	return t
}()

// lazySchemaMeta caches per-schema Argo CD x-kubernetes-preserve-unknown-fields
// fragment locations and the upstream schemaquery.Prepared index.
type lazySchemaMeta struct {
	preserveOnce     sync.Once
	preserveLocs     map[string]bool
	hasPreserveOnRef bool

	prepOnce sync.Once
	prepRoot *schema.Schema
	prep     *schemaquery.Prepared
}

func (l *lazySchemaMeta) preserveLocations(data M) (map[string]bool, bool) {
	if l == nil || data == nil {
		return nil, false
	}
	l.preserveOnce.Do(func() {
		l.preserveLocs, l.hasPreserveOnRef = collectPreserveLocations(data)
	})
	return l.preserveLocs, l.hasPreserveOnRef
}

func (l *lazySchemaMeta) prepared(compiled *schema.Schema) *schemaquery.Prepared {
	if l == nil || compiled == nil {
		return nil
	}
	l.prepOnce.Do(func() {
		l.prepRoot = compiled
		l.prep = schemaquery.Prepare(compiled)
	})
	if l.prepRoot != compiled {
		return nil
	}
	return l.prep
}

func encodeSchemaLocSegment(tok string) string {
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '$' {
			continue
		}
		esc := strings.ReplaceAll(tok, "~", "~0")
		esc = strings.ReplaceAll(esc, "/", "~1")
		return url.PathEscape(esc)
	}
	return tok
}

func collectPreserveLocations(data M) (map[string]bool, bool) {
	if data == nil {
		return nil, false
	}
	var out map[string]bool
	hasOnRef := false
	segs := make([]string, 0, 16)
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case M:
			if p, ok := x["x-kubernetes-preserve-unknown-fields"].(bool); ok && p {
				if _, hasRef := x["$ref"]; hasRef {
					hasOnRef = true
				}
				if out == nil {
					out = make(map[string]bool, 16)
				}
				if len(segs) == 0 {
					out[""] = true
				} else {
					var sb strings.Builder
					for _, seg := range segs {
						sb.WriteByte('/')
						sb.WriteString(encodeSchemaLocSegment(seg))
					}
					out[sb.String()] = true
				}
			}
			for k, child := range x {
				if k == "enum" || k == "const" || k == "default" || k == "required" {
					continue
				}
				switch child.(type) {
				case M, []any:
					segs = append(segs, k)
					walk(child)
					segs = segs[:len(segs)-1]
				}
			}
		case []any:
			for i, child := range x {
				switch child.(type) {
				case M, []any:
					segs = append(segs, itoaFast(i))
					walk(child)
					segs = segs[:len(segs)-1]
				}
			}
		}
	}
	walk(data)
	return out, hasOnRef
}

func buildUnknownField(doc Document, parent []string, key string, obj M, singleProps map[string]*schema.Schema, unionProps map[string]bool) Field {
	child := appendPath(parent, key)
	origin := doc.origin(child)
	var keyNode yamlview.Node
	if origin.Kind == "derived" {
		keyNode = origin.Node
	} else {
		keyNode = origin.Key
		if doc.Origin == nil {
			parentNode := locate(doc.Root, parent)
			for i := range parentNode.MemberCount() {
				m := parentNode.MemberAt(i)
				if name, ok := decodeKey(m.Key.Raw()); ok && name == key && keyNode.Kind() == yamlview.Empty {
					keyNode = m.Key
					break
				}
			}
		}
	}
	cands := []string{}
	if origin.Kind == "exact" && keyNode.Kind() == yamlview.Scalar {
		if singleProps != nil {
			for name := range singleProps {
				if _, exists := obj[name]; !exists && (distance(key, name) <= 2 || (len(key) >= 3 && strings.HasPrefix(name, key))) {
					cands = append(cands, name)
				}
			}
		} else {
			for name := range unionProps {
				if _, exists := obj[name]; !exists && (distance(key, name) <= 2 || (len(key) >= 3 && strings.HasPrefix(name, key))) {
					cands = append(cands, name)
				}
			}
		}
	}
	slices.Sort(cands)
	return Field{child, cands, keyNode}
}
