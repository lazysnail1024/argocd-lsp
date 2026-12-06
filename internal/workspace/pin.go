package workspace

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	yamlv3 "gopkg.in/yaml.v3"
)

func Pins(ctx context.Context, input Input, snapshot source.Snapshot) []Pin {
	out, tree := []Pin{}, yamlv3.Node{}
	var safe func(*yamlv3.Node) bool
	safe = func(n *yamlv3.Node) bool {
		return n.Kind != yamlv3.AliasNode && n.Anchor == "" && n.Tag != "!!merge" && !slices.ContainsFunc(n.Content, func(c *yamlv3.Node) bool { return !safe(c) })
	}
	if !input.Complete || ctx.Err() != nil || yamlv3.Unmarshal([]byte(snapshot.Text()), &tree) != nil || len(tree.Content) != 1 || !safe(&tree) {
		return out
	}
	root, lines := tree.Content[0], strings.SplitAfter(snapshot.Text(), "\n")
	field := func(m *yamlv3.Node, key string) *yamlv3.Node {
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == key {
				return m.Content[i+1]
			}
		}
		return nil
	}
	offset := func(n *yamlv3.Node) int {
		if n == nil || n.Line < 1 || n.Line > len(lines) {
			return -1
		}
		pos, runes := 0, []rune(lines[n.Line-1])
		for _, l := range lines[:n.Line-1] {
			pos += len(l)
		}
		if n.Column-1 > len(runes) {
			return -1
		}
		return pos + len(string(runes[:n.Column-1]))
	}
	scalarLen := func(node *yamlv3.Node, raw string) (n int) {
		switch {
		case node.Kind != yamlv3.ScalarNode || len(raw) == 0:
		case node.Style == yamlv3.SingleQuotedStyle:
			for i := 1; i < len(raw) && raw[i] != '\r' && raw[i] != '\n'; i++ {
				if raw[i] == '\'' {
					if i+1 < len(raw) && raw[i+1] == '\'' {
						i++
					} else {
						n = i + 1
						break
					}
				}
			}
		case node.Style == yamlv3.DoubleQuotedStyle:
			for i, esc := 1, false; i < len(raw) && raw[i] != '\r' && raw[i] != '\n'; i++ {
				if raw[i] == '"' && !esc {
					n = i + 1
					break
				}
				esc = raw[i] == '\\' && !esc
			}
		case node.Style == 0:
			n = len(node.Value)
		}
		if n == 0 || n > len(raw) || strings.ContainsAny(raw[:n], "\r\n") {
			return 0
		}
		return n
	}
	add := func(isRoot bool, scope string, m, anchor *yamlv3.Node) {
		if m == nil || m.Kind != yamlv3.MappingNode || ctx.Err() != nil {
			return
		}
		ver := ""
		for _, t := range input.Targets {
			if t.Scope == scope {
				ver = t.Version
			}
		}
		existing := field(m, "targetVersion")
		if ver == "" || ver == "auto" || (existing != nil && existing.Value == ver) {
			return
		}
		var span, selection source.Span
		var old, newText string
		encoded, _ := json.Marshal(ver)
		if existing != nil {
			start := offset(existing)
			if existing.Kind != yamlv3.ScalarNode || existing.Tag != "!!str" || strings.ContainsAny(existing.Value, "\r\n") || start < 0 {
				return
			}
			raw := snapshot.Text()[start:]
			n := scalarLen(existing, raw)
			if n == 0 {
				return
			}
			switch existing.Style {
			case yamlv3.SingleQuotedStyle:
				newText = "'" + ver + "'"
			case 0:
				newText = ver
			default:
				newText = string(encoded)
			}
			span, old, selection = source.Span{Start: start, End: start + n}, raw[:n], source.Span{Start: start, End: start + n}
		} else {
			anchorStart := offset(anchor)
			if m.Style&yamlv3.FlowStyle != 0 || anchorStart < 0 || scalarLen(anchor, snapshot.Text()[anchorStart:]) == 0 {
				return
			}
			end := 0
			for _, l := range lines[:anchor.Line] {
				end += len(l)
			}
			nl := "\n"
			if strings.HasSuffix(lines[anchor.Line-1], "\r\n") {
				nl = "\r\n"
			}
			prefix := nl
			if strings.HasSuffix(lines[anchor.Line-1], "\n") {
				prefix = ""
			}
			newText = prefix + strings.Repeat(" ", m.Column-1) + "targetVersion: " + string(encoded) + nl
			span, selection = source.Span{Start: end, End: end}, source.Span{Start: anchorStart, End: end}
		}
		out = append(out, Pin{
			Root:      isRoot,
			Scope:     scope,
			Version:   ver,
			Selection: selection,
			Plan: edit.Plan{
				BaseRevision: snapshot.Revision(),
				Replacements: []edit.Replacement{{Span: span, ExpectedText: old, NewText: newText}},
			},
		})
	}
	rootScope := "root"
	if len(input.Config.Scopes) > 0 {
		rootScope = "unassigned"
	}
	add(true, rootScope, root, field(root, "schemaVersion"))
	if scopes := field(root, "scopes"); scopes != nil && scopes.Kind == yamlv3.SequenceNode {
		for _, sc := range scopes.Content {
			if name := field(sc, "name"); name != nil {
				add(false, name.Value, sc, name)
			}
		}
	}
	return out
}
