package rules

import (
	"fmt"
	"strconv"
	"strings"
)

var (
	maxConditionDepth = 16
)

func isListField(field string) bool {
	kind, ok := conditionFieldKind(field)
	return ok && kind == fieldList
}

type fieldKind int

const (
	fieldBool fieldKind = iota
	fieldInt
	fieldAge
	fieldString
	fieldList
)

func conditionFieldKind(field string) (fieldKind, bool) {
	switch field {
	case "conflict", "draft", "merged", "closed":
		return fieldBool, true
	case "commits-behind", "approved-count", "changes-requested-count", "review-threads-unresolved":
		return fieldInt, true
	case "created-at":
		return fieldAge, true
	case "base", "head", "head-repo", "author", "title":
		return fieldString, true
	case "labels", "approved-by", "changes-requested-by":
		return fieldList, true
	}
	return 0, false
}

func operatorAllowed(kind fieldKind, op string) bool {
	switch kind {
	case fieldInt, fieldAge:
		switch op {
		case "==", "!=", ">", ">=", "<", "<=":
			return true
		}
	case fieldString:
		switch op {
		case "==", "!=", "=~", "=*":
			return true
		}
	case fieldList:
		return op == "==" || op == "=~" || op == "=*"
	}
	return false
}

type exprKind int

const (
	exprCall exprKind = iota
	exprAtom
)

const opSelf = "self"

type exprNode struct {
	kind  exprKind
	op    string
	args  []exprArg
	raw   string
	depth int
}

type argKind int

const (
	argToken argKind = iota
	argQuoted
	argExpr
	argList
)

type exprArg struct {
	kind  argKind
	text  string
	expr  *exprNode
	items []exprArg
}

// ParseConditionList parses a YAML list of conditions as an implicit AND.
func ParseConditionList(items []any) (Condition, error) {
	exprs, err := parseConditionListExprs(items, 0)
	if err != nil {
		return nil, err
	}
	if len(exprs) == 0 {
		return &AndCondition{}, nil
	}
	return compileExpr(implicitAndExpr(exprs))
}

func parseConditionListExprs(items []any, depth int) ([]*exprNode, error) {
	children := make([]*exprNode, 0, len(items))
	for _, item := range items {
		child, err := parseConditionRaw(item, depth)
		if err != nil {
			return nil, err
		}
		children = append(children, child)
	}
	return children, nil
}

func implicitAndExpr(children []*exprNode) *exprNode {
	if len(children) == 1 {
		return children[0]
	}
	items := make([]exprArg, 0, len(children))
	for _, child := range children {
		items = append(items, exprArg{kind: argExpr, expr: child})
	}
	return &exprNode{op: "and", args: []exprArg{{kind: argList, items: items}}}
}

func parseConditionRaw(raw any, depth int) (*exprNode, error) {
	if depth > maxConditionDepth {
		return nil, fmt.Errorf("condition nesting exceeds %d", maxConditionDepth)
	}
	switch v := raw.(type) {
	case string:
		return parseConditionString(v, depth)
	case map[string]any:
		if len(v) == 0 {
			return nil, fmt.Errorf("empty condition map")
		}
		if len(v) == 1 {
			for key, val := range v {
				return parseComposite(key, val, depth)
			}
		}
		children := make([]*exprNode, 0, len(v))
		for key, val := range v {
			c, err := parseComposite(key, val, depth)
			if err != nil {
				return nil, err
			}
			children = append(children, c)
		}
		return implicitAndExpr(children), nil
	case []any:
		children, err := parseConditionListExprs(v, depth+1)
		if err != nil {
			return nil, err
		}
		return implicitAndExpr(children), nil
	default:
		return nil, fmt.Errorf("unsupported condition type %T", raw)
	}
}

func parseComposite(key string, val any, depth int) (*exprNode, error) {
	switch key {
	case "and", "or":
		var items []any
		switch v := val.(type) {
		case []any:
			items = v
		case string, map[string]any:
			items = []any{v}
		default:
			return nil, fmt.Errorf("%s condition expects a list, got %T", key, val)
		}
		children := make([]*exprNode, 0, len(items))
		for _, item := range items {
			c, err := parseConditionRaw(item, depth+1)
			if err != nil {
				return nil, err
			}
			children = append(children, c)
		}
		itemsArgs := make([]exprArg, 0, len(children))
		for _, child := range children {
			itemsArgs = append(itemsArgs, exprArg{kind: argExpr, expr: child})
		}
		return &exprNode{op: key, args: []exprArg{{kind: argList, items: itemsArgs}}, depth: depth}, nil
	case "not":
		c, err := parseConditionRaw(val, depth+1)
		if err != nil {
			return nil, err
		}
		return &exprNode{op: "not", args: []exprArg{{kind: argExpr, expr: c}}, depth: depth}, nil
	default:
		return nil, fmt.Errorf("unknown condition combinator %q", key)
	}
}

func parseCheckState(raw string) (CheckState, bool) {
	switch CheckState(strings.ToLower(raw)) {
	case CheckSuccess:
		return CheckSuccess, true
	case CheckFailure:
		return CheckFailure, true
	case CheckNeutral:
		return CheckNeutral, true
	case CheckSkipped:
		return CheckSkipped, true
	case CheckPending:
		return CheckPending, true
	case CheckMissing:
		return CheckMissing, true
	default:
		return "", false
	}
}

func parseConditionString(raw string, depth int) (*exprNode, error) {
	if depth > maxConditionDepth {
		return nil, fmt.Errorf("condition nesting exceeds %d", maxConditionDepth)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty condition")
	}
	if name, open, ok := parseCallPrefix(s); ok {
		return parseCallExpr(name, open, s, depth, raw)
	}
	// Logical shorthand: "not conflict".
	if strings.HasPrefix(s, "not ") {
		inner, err := parseConditionString(strings.TrimSpace(s[len("not "):]), depth+1)
		if err != nil {
			return nil, err
		}
		return &exprNode{op: "not", args: []exprArg{{kind: argExpr, expr: inner}}, raw: raw, depth: depth}, nil
	}
	if idx, op := findTopLevelOperator(s); idx >= 0 {
		left := strings.TrimSpace(s[:idx])
		right := strings.TrimSpace(s[idx+len(op):])
		if left == "" || right == "" {
			return nil, fmt.Errorf("invalid condition %q", raw)
		}
		return &exprNode{
			op:    op,
			args:  []exprArg{parseScalarArg(left), parseScalarArg(right)},
			raw:   raw,
			depth: depth,
		}, nil
	}
	return &exprNode{kind: exprAtom, op: opSelf, args: []exprArg{parseScalarArg(s)}, raw: raw, depth: depth}, nil
}

func parseCallPrefix(s string) (string, int, bool) {
	i := 0
	if i < len(s) && ((s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= 'a' && s[i] <= 'z')) {
		i++
		for i < len(s) {
			c := s[i]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
				i++
				continue
			}
			break
		}
	}
	if i == 0 {
		return "", 0, false
	}
	j := skipConditionSpace(s, i)
	if j >= len(s) || s[j] != '(' {
		return "", 0, false
	}
	return s[:i], j, true
}

func skipConditionSpace(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\n', '\r', '\f':
			i++
		default:
			return i
		}
	}
	return i
}

func leadingOperator(s string) (string, int) {
	for _, op := range []string{"==", "!=", ">=", "<=", "=~", "=*", ">", "<"} {
		if strings.HasPrefix(s, op) {
			return op, len(op)
		}
	}
	return "", 0
}

func findTopLevelOperator(s string) (int, string) {
	var quote byte
	escaped := false
	bracketDepth := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' && quote != '`' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'', '`':
			quote = ch
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		default:
			if bracketDepth == 0 {
				if op, _ := leadingOperator(s[i:]); op != "" {
					return i, op
				}
			}
		}
	}
	return -1, ""
}

func parseCallExpr(name string, open int, s string, depth int, raw string) (*exprNode, error) {
	close, err := findMatchingParen(s, open)
	if err != nil {
		return nil, fmt.Errorf("condition %q: %w", raw, err)
	}
	if strings.TrimSpace(s[close+1:]) != "" {
		return nil, fmt.Errorf("condition %q: unexpected trailing input after %s(...)", raw, name)
	}
	body := strings.TrimSpace(s[open+1 : close])
	args, err := parseCallArgs(body, depth, raw)
	if err != nil {
		return nil, err
	}
	e := &exprNode{op: name, args: args, raw: raw, depth: depth}
	switch name {
	case "and", "or":
		args, err = normalizeLogicalArgs(e)
		if err != nil {
			return nil, err
		}
		e.args = args
	case "not":
		args, err = normalizeNotArgs(e)
		if err != nil {
			return nil, err
		}
		e.args = args
	}
	return e, nil
}

func normalizeLogicalArgs(e *exprNode) ([]exprArg, error) {
	if len(e.args) == 0 {
		return nil, fmt.Errorf("condition %q: %s() requires conditions", e.raw, "and/or")
	}
	if e.args[0].kind == argList {
		if len(e.args) != 1 {
			return nil, fmt.Errorf("condition %q: unexpected trailing input after list", e.raw)
		}
		items, err := normalizeConditionArgs(e.args[0].items, e.depth, e.raw)
		if err != nil {
			return nil, err
		}
		return []exprArg{{kind: argList, items: items}}, nil
	}
	items, err := normalizeConditionArgs(e.args, e.depth, e.raw)
	if err != nil {
		return nil, err
	}
	return []exprArg{{kind: argList, items: items}}, nil
}

func normalizeNotArgs(e *exprNode) ([]exprArg, error) {
	if len(e.args) != 1 {
		return nil, fmt.Errorf("condition %q: not() requires a condition", e.raw)
	}
	return normalizeConditionArgs(e.args, e.depth, e.raw)
}

func normalizeConditionArgs(args []exprArg, depth int, raw string) ([]exprArg, error) {
	items := make([]exprArg, 0, len(args))
	for _, arg := range args {
		switch arg.kind {
		case argExpr:
			items = append(items, arg)
		case argToken, argQuoted:
			if arg.text == "" {
				return nil, fmt.Errorf("condition %q: empty condition argument", raw)
			}
			expr, err := parseConditionString(arg.text, depth+1)
			if err != nil {
				return nil, err
			}
			items = append(items, exprArg{kind: argExpr, expr: expr})
		default:
			return nil, fmt.Errorf("condition %q: invalid condition argument", raw)
		}
	}
	return items, nil
}

func parseCallArgs(body string, depth int, raw string) ([]exprArg, error) {
	if body == "" {
		return nil, nil
	}
	parts := splitTopLevel(body, ',')
	args := make([]exprArg, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("condition %q: empty condition argument", raw)
		}
		arg, err := parseArg(part, depth+1, raw)
		if err != nil {
			return nil, err
		}
		args = append(args, arg)
	}
	return args, nil
}

func parseArg(text string, depth int, raw string) (exprArg, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return exprArg{}, fmt.Errorf("condition %q: empty condition argument", raw)
	}
	if strings.HasPrefix(text, "[") {
		end, err := findMatchingBracket(text, 0)
		if err != nil {
			return exprArg{}, fmt.Errorf("condition %q: %w", raw, err)
		}
		if strings.TrimSpace(text[end+1:]) != "" {
			return exprArg{}, fmt.Errorf("condition %q: unexpected trailing input after list", raw)
		}
		inner := strings.TrimSpace(text[1:end])
		if inner == "" {
			return exprArg{kind: argList}, nil
		}
		parts := splitTopLevel(inner, ',')
		items := make([]exprArg, 0, len(parts))
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				return exprArg{}, fmt.Errorf("condition %q: empty condition argument", raw)
			}
			item, err := parseArgItem(part, depth, raw)
			if err != nil {
				return exprArg{}, err
			}
			items = append(items, item)
		}
		return exprArg{kind: argList, items: items}, nil
	}
	return parseScalarOrCallArg(text, depth)
}

func parseArgItem(text string, depth int, raw string) (exprArg, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return exprArg{}, fmt.Errorf("condition %q: empty condition argument", raw)
	}
	return parseScalarOrCallArg(text, depth)
}

func parseScalarOrCallArg(text string, depth int) (exprArg, error) {
	if _, _, ok := parseCallPrefix(text); ok {
		expr, err := parseConditionString(text, depth)
		if err != nil {
			return exprArg{}, err
		}
		return exprArg{kind: argExpr, expr: expr}, nil
	}
	return parseScalarArg(text), nil
}

func parseScalarArg(text string) exprArg {
	text = strings.TrimSpace(text)
	unquoted := stripOptionalQuotes(text)
	if unquoted != text {
		return exprArg{kind: argQuoted, text: unquoted}
	}
	return exprArg{kind: argToken, text: text}
}

func membershipOperator(name string) (string, bool) {
	switch name {
	case "contains":
		return "==", true
	case "matches":
		return "=~", true
	case "glob":
		return "=*", true
	}
	return "", false
}

func findMatchingParen(s string, open int) (int, error) {
	if open < 0 || open >= len(s) || s[open] != '(' {
		return 0, fmt.Errorf("missing '('")
	}
	depth := 0
	bracketDepth := 0
	var quote byte
	escaped := false
	for i := open; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' && quote != '`' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'', '`':
			quote = ch
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case '(':
			if bracketDepth == 0 {
				depth++
			}
		case ')':
			if bracketDepth == 0 {
				depth--
				if depth == 0 {
					return i, nil
				}
			}
		}
	}
	return 0, fmt.Errorf("unbalanced parentheses")
}

func findMatchingBracket(s string, open int) (int, error) {
	if open < 0 || open >= len(s) || s[open] != '[' {
		return 0, fmt.Errorf("missing '['")
	}
	depth := 0
	var quote byte
	escaped := false
	for i := open; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' && quote != '`' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'', '`':
			quote = ch
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return 0, fmt.Errorf("unbalanced brackets")
}

func splitTopLevel(s string, sep byte) []string {
	var parts []string
	start := 0
	parenDepth := 0
	bracketDepth := 0
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' && quote != '`' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'', '`':
			quote = ch
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case sep:
			if parenDepth == 0 && bracketDepth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func stripOptionalQuotes(value string) string {
	if len(value) < 2 {
		return value
	}
	first, last := value[0], value[len(value)-1]
	switch {
	case first == '"' && last == '"':
		if unquoted, err := strconv.Unquote(value); err == nil {
			return unquoted
		}
	case first == '`' && last == '`':
		return value[1 : len(value)-1]
	case first == '\'' && last == '\'':
		return value[1 : len(value)-1]
	}
	return value
}
