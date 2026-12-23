package migrate

import (
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/trim21/maintenance-bot/internal/rules"
)

var deprecatedListLeafRegexp = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9-]*)\s*(==|!=|=~|=\*)\s*(.+)$`)

// MigrateDeprecated rewrites deprecated condition syntax in an existing
// maintenance-bot config into the current functional syntax. It replaces only
// the affected YAML scalars and leaves all other bytes unchanged. The returned
// bool reports whether the config changed; running the migration on its own
// output is a no-op.
func MigrateDeprecated(data []byte) ([]byte, bool, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, false, fmt.Errorf("parse config: %w", err)
	}
	if root.Kind == 0 {
		return data, false, nil
	}
	scalars := collectConditionScalars(&root)
	if len(scalars) == 0 {
		return data, false, nil
	}

	lineStarts := lineStartOffsets(data)
	type replacement struct {
		start int
		end   int
		text  []byte
	}
	var replacements []replacement
	for _, node := range scalars {
		rewritten, changed, err := rewriteDeprecatedConditionString(node.Value)
		if err != nil {
			return nil, false, err
		}
		if !changed {
			continue
		}
		start, end, err := scalarTokenSpan(data, lineStarts, node)
		if err != nil {
			return nil, false, err
		}
		encoded, err := encodeYAMLScalar(rewritten, node.Style)
		if err != nil {
			return nil, false, err
		}
		replacements = append(replacements, replacement{start: start, end: end, text: encoded})
	}
	if len(replacements) == 0 {
		return data, false, nil
	}
	for i := 1; i < len(replacements); i++ {
		for j := i; j > 0 && replacements[j].start < replacements[j-1].start; j-- {
			replacements[j], replacements[j-1] = replacements[j-1], replacements[j]
		}
	}
	out := append([]byte(nil), data...)
	for i := len(replacements) - 1; i >= 0; i-- {
		r := replacements[i]
		if i > 0 && r.start < replacements[i-1].end {
			return nil, false, fmt.Errorf("overlapping condition replacements")
		}
		out = append(out[:r.start], append(r.text, out[r.end:]...)...)
	}
	if _, err := rules.ParseConfig(out); err != nil {
		return nil, false, fmt.Errorf("migrated config failed validation: %w", err)
	}
	return out, true, nil
}

func collectConditionScalars(root *yaml.Node) []*yaml.Node {
	doc := root
	if doc.Kind == yaml.DocumentNode {
		if len(doc.Content) == 0 {
			return nil
		}
		doc = doc.Content[0]
	}
	doc = resolveAlias(doc)
	if doc == nil || doc.Kind != yaml.MappingNode {
		return nil
	}
	rulesNode := mappingValue(doc, "pull_request_rules")
	if rulesNode == nil {
		return nil
	}
	rulesNode = resolveAlias(rulesNode)
	if rulesNode == nil || rulesNode.Kind != yaml.SequenceNode {
		return nil
	}
	var out []*yaml.Node
	visited := make(map[*yaml.Node]bool)
	for _, rule := range rulesNode.Content {
		rule = resolveAlias(rule)
		if rule == nil || rule.Kind != yaml.MappingNode {
			continue
		}
		conditions := mappingValue(rule, "conditions")
		if conditions == nil {
			continue
		}
		walkConditionNode(conditions, &out, visited)
	}
	return out
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func resolveAlias(node *yaml.Node) *yaml.Node {
	for node != nil && node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node
}

func walkConditionNode(node *yaml.Node, out *[]*yaml.Node, visited map[*yaml.Node]bool) {
	node = resolveAlias(node)
	if node == nil || visited[node] {
		return
	}
	switch node.Kind {
	case yaml.ScalarNode:
		visited[node] = true
		if node.Tag == "" || node.Tag == "!!str" {
			*out = append(*out, node)
		}
	case yaml.SequenceNode:
		visited[node] = true
		for _, child := range node.Content {
			walkConditionNode(child, out, visited)
		}
	case yaml.MappingNode:
		visited[node] = true
		for i := 0; i+1 < len(node.Content); i += 2 {
			switch node.Content[i].Value {
			case "and", "or", "not":
				walkConditionNode(node.Content[i+1], out, visited)
			}
		}
	}
}

func lineStartOffsets(data []byte) []int {
	starts := []int{0}
	for i, b := range data {
		if b == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func scalarTokenSpan(data []byte, lineStarts []int, node *yaml.Node) (int, int, error) {
	if node.Line <= 0 || node.Line > len(lineStarts) {
		return 0, 0, fmt.Errorf("condition %q: invalid source position", node.Value)
	}
	start := lineStarts[node.Line-1] + node.Column - 1
	if start < 0 || start > len(data) {
		return 0, 0, fmt.Errorf("condition %q: invalid source position", node.Value)
	}
	start = skipScalarProperties(data, start, node)
	style := node.Style
	switch {
	case style&yaml.DoubleQuotedStyle != 0:
		if start >= len(data) || data[start] != '"' {
			return 0, 0, fmt.Errorf("condition %q: double-quoted scalar not found at source position", node.Value)
		}
		for i := start + 1; i < len(data); i++ {
			if data[i] == '\\' {
				i++
				continue
			}
			if data[i] == '"' {
				return start, i + 1, nil
			}
		}
		return 0, 0, fmt.Errorf("condition %q: unterminated double-quoted scalar", node.Value)
	case style&yaml.SingleQuotedStyle != 0:
		if start >= len(data) || data[start] != '\'' {
			return 0, 0, fmt.Errorf("condition %q: single-quoted scalar not found at source position", node.Value)
		}
		for i := start + 1; i < len(data); i++ {
			if data[i] == '\'' {
				if i+1 < len(data) && data[i+1] == '\'' {
					i++
					continue
				}
				return start, i + 1, nil
			}
		}
		return 0, 0, fmt.Errorf("condition %q: unterminated single-quoted scalar", node.Value)
	case style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0:
		return 0, 0, fmt.Errorf("condition %q: block scalar conditions are not supported", node.Value)
	default:
		end := start + len(node.Value)
		if end > len(data) || !bytes.Equal(data[start:end], []byte(node.Value)) {
			return 0, 0, fmt.Errorf("condition %q: source text does not match parsed scalar", node.Value)
		}
		return start, end, nil
	}
}

func skipScalarProperties(data []byte, start int, node *yaml.Node) int {
	if node.Anchor != "" && start < len(data) && data[start] == '&' {
		start += 1 + len(node.Anchor)
		for start < len(data) && (data[start] == ' ' || data[start] == '\t') {
			start++
		}
	}
	if node.Style&yaml.TaggedStyle != 0 && start < len(data) && data[start] == '!' {
		for start < len(data) && data[start] != ' ' && data[start] != '\t' && data[start] != '\n' {
			start++
		}
		for start < len(data) && (data[start] == ' ' || data[start] == '\t') {
			start++
		}
	}
	return start
}

func encodeYAMLScalar(value string, originalStyle yaml.Style) ([]byte, error) {
	style := originalStyle & (yaml.DoubleQuotedStyle | yaml.SingleQuotedStyle)
	node := &yaml.Node{Kind: yaml.ScalarNode, Value: value, Style: style}
	out, err := yaml.Marshal(node)
	if err != nil {
		return nil, fmt.Errorf("encode condition %q: %w", value, err)
	}
	out = bytes.TrimSuffix(out, []byte("\n"))
	if bytes.ContainsAny(out, "\n\r") {
		return nil, fmt.Errorf("encoded condition %q spans multiple lines", value)
	}
	return out, nil
}

func rewriteDeprecatedConditionString(raw string) (string, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw, false, nil
	}
	m := deprecatedListLeafRegexp.FindStringSubmatch(trimmed)
	if m == nil {
		return raw, false, nil
	}
	field, op, rawValue := m[1], m[2], strings.TrimSpace(m[3])
	if rawValue == "" {
		return raw, false, fmt.Errorf("condition %q has empty value", raw)
	}
	switch field {
	case "label":
		field = "labels"
	case "labels", "approved-by", "changes-requested-by":
	default:
		return raw, false, nil
	}
	value := stripLegacyQuotes(rawValue)
	var converted string
	switch op {
	case "==":
		converted = fmt.Sprintf("contains(%s, %s)", field, strconv.Quote(value))
	case "!=":
		converted = fmt.Sprintf("not(contains(%s, %s))", field, strconv.Quote(value))
	case "=~":
		converted = fmt.Sprintf("matches(%s, %s)", field, strconv.Quote(value))
	case "=*":
		converted = fmt.Sprintf("glob(%s, %s)", field, strconv.Quote(value))
	default:
		return raw, false, nil
	}
	return converted, true, nil
}
