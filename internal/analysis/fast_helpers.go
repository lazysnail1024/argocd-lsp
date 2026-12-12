package analysis

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	"sigs.k8s.io/yaml"
)

var (
	pathMetadataName      = []string{"metadata", "name"}
	pathMetadataNamespace = []string{"metadata", "namespace"}
	pathSpec              = []string{"spec"}
	pathSpecProject       = []string{"spec", "project"}
	pathSpecDestination   = []string{"spec", "destination"}
	pathSpecSource        = []string{"spec", "source"}
	pathSpecSources       = []string{"spec", "sources"}
	pathSpecTemplate      = []string{"spec", "template"}
	pathSpecTemplatePatch = []string{"spec", "templatePatch"}

	smallIdxStrings = func() [1024]string {
		var a [1024]string
		for i := range a {
			a[i] = strconv.Itoa(i)
		}
		return a
	}()
)

func itoaFast(i int) string {
	if i >= 0 && i < len(smallIdxStrings) {
		return smallIdxStrings[i]
	}
	return strconv.Itoa(i)
}

func internOriginKind(k string) string {
	switch k {
	case "exact":
		return "exact"
	case "derived":
		return "derived"
	case "ambiguous":
		return "ambiguous"
	case "":
		return ""
	default:
		return strings.Clone(k)
	}
}

func internKindString(k string) string {
	switch k {
	case "Application":
		return "Application"
	case "AppProject":
		return "AppProject"
	case "ApplicationSet":
		return "ApplicationSet"
	default:
		return strings.Clone(k)
	}
}

func isYAML11ReservedWord(s string) bool {
	switch len(s) {
	case 1:
		c := s[0] | 0x20
		return c == 'y' || c == 'n'
	case 2:
		c0, c1 := s[0]|0x20, s[1]|0x20
		return (c0 == 'n' && c1 == 'o') || (c0 == 'o' && c1 == 'n')
	case 3:
		c0, c1, c2 := s[0]|0x20, s[1]|0x20, s[2]|0x20
		return (c0 == 'y' && c1 == 'e' && c2 == 's') || (c0 == 'o' && c1 == 'f' && c2 == 'f')
	case 4:
		c0, c1, c2, c3 := s[0]|0x20, s[1]|0x20, s[2]|0x20, s[3]|0x20
		return (c0 == 't' && c1 == 'r' && c2 == 'u' && c3 == 'e') || (c0 == 'n' && c1 == 'u' && c2 == 'l' && c3 == 'l')
	case 5:
		c0, c1, c2, c3, c4 := s[0]|0x20, s[1]|0x20, s[2]|0x20, s[3]|0x20, s[4]|0x20
		return c0 == 'f' && c1 == 'a' && c2 == 'l' && c3 == 's' && c4 == 'e'
	}
	return false
}

// fastDecodeYAMLString handles common plain ASCII identifier keys and simple
// unescaped quoted strings without invoking sigs.k8s.io/yaml.UnmarshalStrict.
// Returns (decoded, handled). When handled is false, callers fall back to yaml.UnmarshalStrict.
func fastDecodeYAMLString(r string) (string, bool) {
	n := len(r)
	if n == 0 {
		return "", false
	}
	c0 := r[0]
	if (c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z') || c0 == '_' {
		for i := 1; i < n; i++ {
			c := r[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
				c == '_' || c == '-' || c == '.' || c == '/' {
				continue
			}
			return "", false
		}
		if isYAML11ReservedWord(r) {
			return "", false
		}
		return r, true
	}
	if n >= 2 && c0 == '"' && r[n-1] == '"' {
		for i := 1; i < n-1; i++ {
			c := r[i]
			if c < 0x20 || c >= 0x7f || c == '\\' || c == '"' {
				return "", false
			}
		}
		return r[1 : n-1], true
	}
	if n >= 2 && c0 == '\'' && r[n-1] == '\'' {
		for i := 1; i < n-1; i++ {
			c := r[i]
			if c < 0x20 || c >= 0x7f || c == '\'' {
				return "", false
			}
		}
		return r[1 : n-1], true
	}
	return "", false
}

func decodeKeyFast(r string) (string, bool) {
	if s, ok := fastDecodeYAMLString(r); ok {
		return s, true
	}
	var k string
	return k, yaml.UnmarshalStrict([]byte(r), &k) == nil
}

func referenceLiteralFast(node yamlview.Node) (string, bool) {
	if !isSimpleScalar(node) {
		return "", false
	}
	raw := node.Raw()
	if s, ok := fastDecodeYAMLString(raw); ok {
		return s, s != ""
	}
	var v any
	if yaml.UnmarshalStrict([]byte(raw), &v) == nil {
		name, ok := v.(string)
		return name, ok && name != ""
	}
	return "", false
}

func isTrailingColonSpaces(text string, spEnd, off int) bool {
	if spEnd > off || off > len(text) {
		return false
	}
	i := spEnd
	if i < off && text[i] == ':' {
		i++
	}
	for ; i < off; i++ {
		if text[i] != ' ' && text[i] != '\t' {
			return false
		}
	}
	return true
}

func isSpacesOrTabs(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != ' ' && s[i] != '\t' {
			return false
		}
	}
	return true
}

// Fast deterministic binary encoder for SemanticDigest hashing (replaces json.NewEncoder/Marshal).
type digestWriter struct {
	h   hash.Hash
	buf [16]byte
}

func (w *digestWriter) writeByte(b byte) {
	w.buf[0] = b
	_, _ = w.h.Write(w.buf[:1])
}

func (w *digestWriter) writeInt(n int) {
	binary.LittleEndian.PutUint64(w.buf[:8], uint64(n))
	_, _ = w.h.Write(w.buf[:8])
}

func (w *digestWriter) writeString(s string) {
	w.writeInt(len(s))
	if len(s) > 0 {
		_, _ = io.WriteString(w.h, s)
	}
}

func (w *digestWriter) writeValue(v any) {
	switch x := v.(type) {
	case nil:
		w.writeByte(0)
	case bool:
		if x {
			w.writeByte(1)
		} else {
			w.writeByte(2)
		}
	case string:
		w.writeByte(3)
		w.writeString(x)
	case M:
		w.writeByte(4)
		w.writeInt(len(x))
		if len(x) > 0 {
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				w.writeString(k)
				w.writeValue(x[k])
			}
		}
	case []any:
		w.writeByte(5)
		w.writeInt(len(x))
		for _, elem := range x {
			w.writeValue(elem)
		}
	default:
		w.writeByte(6)
	}
}

func writeDocumentMeaningFast(h hash.Hash, doc Document) {
	w := digestWriter{h: h}
	w.writeString(doc.Kind)
	w.writeString(doc.Target)
	w.writeValue(doc.Value)

	w.writeInt(len(doc.UnknownPaths))
	if len(doc.UnknownPaths) > 0 {
		keys := make([]string, 0, len(doc.UnknownPaths))
		for k := range doc.UnknownPaths {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			w.writeString(k)
			if doc.UnknownPaths[k] {
				w.writeByte(1)
			} else {
				w.writeByte(0)
			}
		}
	}

	c := doc.compact
	w.writeInt(len(c.locations))
	w.writeInt(len(c.variants))
	w.writeInt(len(c.templateDiagnostics))

	if len(c.locations) > 0 {
		keys := make([]string, 0, len(c.locations))
		for k := range c.locations {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			loc := c.locations[k]
			w.writeString(k)
			w.writeString(loc.kind)
			if loc.exactScalar {
				w.writeByte(1)
			} else {
				w.writeByte(0)
			}
		}
	}

	if len(c.variants) > 0 {
		hashes := make([][32]byte, len(c.variants))
		var seen map[*compactDocument][32]byte
		if len(c.variants) > 1 {
			seen = make(map[*compactDocument][32]byte, 4)
		}
		for i, v := range c.variants {
			if seen != nil && v.compact != nil {
				if prev, ok := seen[v.compact]; ok {
					hashes[i] = prev
					continue
				}
			}
			ch := sha256.New()
			writeDocumentMeaningFast(ch, v)
			var sum [32]byte
			ch.Sum(sum[:0])
			hashes[i] = sum
			if seen != nil && v.compact != nil {
				seen[v.compact] = sum
			}
		}
		slices.SortFunc(hashes, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
		for i := range hashes {
			_, _ = h.Write(hashes[i][:])
		}
	}

	if len(c.templateDiagnostics) > 0 {
		ds := make([][32]byte, len(c.templateDiagnostics))
		for i, d := range c.templateDiagnostics {
			dh := sha256.New()
			dw := digestWriter{h: dh}
			dw.writeString(d.TargetID)
			dw.writeString(d.Code)
			dw.writeInt(d.Severity)
			dw.writeString(d.Message)
			dh.Sum(ds[i][:0])
		}
		slices.SortFunc(ds, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
		for i := range ds {
			_, _ = h.Write(ds[i][:])
		}
	}
}
