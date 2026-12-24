package rules

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	maxConditionDepth = 16
)

type Condition interface {
	Evaluate(st *PRState) bool
	String() string
}

type AndCondition struct {
	Children []Condition
}

func (c *AndCondition) Evaluate(st *PRState) bool {
	for _, child := range c.Children {
		if !child.Evaluate(st) {
			return false
		}
	}
	return true
}

func (c *AndCondition) String() string {
	return "and(" + renderConditionList(c.Children) + ")"
}

type OrCondition struct {
	Children []Condition
}

func (c *OrCondition) Evaluate(st *PRState) bool {
	for _, child := range c.Children {
		if child.Evaluate(st) {
			return true
		}
	}
	return false
}

func (c *OrCondition) String() string {
	return "or(" + renderConditionList(c.Children) + ")"
}

type NotCondition struct {
	Child Condition
}

func (c *NotCondition) Evaluate(st *PRState) bool {
	return !c.Child.Evaluate(st)
}

func (c *NotCondition) String() string {
	return "not(" + renderConditionArgument(c.Child) + ")"
}

func renderConditionList(cs []Condition) string {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = renderConditionArgument(c)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func renderConditionArgument(c Condition) string {
	switch c.(type) {
	case *AndCondition, *OrCondition, *NotCondition, *membershipCondition:
		return c.String()
	default:
		return strconv.Quote(c.String())
	}
}

type boolCondition struct {
	field string
}

func (c *boolCondition) Evaluate(st *PRState) bool {
	switch c.field {
	case "conflict":
		return st.Conflict
	case "draft":
		return st.Draft
	case "merged":
		return st.Merged
	case "closed":
		return st.Closed
	}
	return false
}

func (c *boolCondition) String() string {
	return c.field
}

type comparisonCondition struct {
	field string
	op    string
	value string

	intValue int64
	duration time.Duration
	regex    *regexp.Regexp
}

func (c *comparisonCondition) Evaluate(st *PRState) bool {
	switch c.field {
	case "commits-behind":
		return compareInt(int64(st.CommitsBehind), c.op, c.intValue)
	case "approved-count":
		return compareInt(int64(len(st.ApprovedBy)), c.op, c.intValue)
	case "changes-requested-count":
		return compareInt(int64(len(st.ChangesRequestedBy)), c.op, c.intValue)
	case "review-threads-unresolved":
		return compareInt(int64(st.UnresolvedThreads), c.op, c.intValue)
	case "created-at":
		now := st.Now
		if now.IsZero() {
			now = time.Now()
		}
		return compareTime(st.CreatedAt, c.op, now.Add(-c.duration))
	case "base":
		return compareString(st.BaseBranch, c.op, c.value, c.regex)
	case "head":
		return compareString(st.HeadBranch, c.op, c.value, c.regex)
	case "head-repo":
		return compareString(st.HeadRepo, c.op, c.value, c.regex)
	case "author":
		return compareString(st.Author, c.op, c.value, c.regex)
	case "title":
		return compareString(st.Title, c.op, c.value, c.regex)
	}
	return false
}

func compareInt(actual int64, op string, want int64) bool {
	switch op {
	case "==":
		return actual == want
	case "!=":
		return actual != want
	case ">":
		return actual > want
	case ">=":
		return actual >= want
	case "<":
		return actual < want
	case "<=":
		return actual <= want
	}
	return false
}

func compareTime(t time.Time, op string, threshold time.Time) bool {
	switch op {
	case "==":
		return t.Equal(threshold)
	case "!=":
		return !t.Equal(threshold)
	case ">":
		return t.After(threshold)
	case ">=":
		return t.After(threshold) || t.Equal(threshold)
	case "<":
		return t.Before(threshold)
	case "<=":
		return t.Before(threshold) || t.Equal(threshold)
	}
	return false
}

func compareString(actual, op, want string, re *regexp.Regexp) bool {
	switch op {
	case "==":
		return actual == want
	case "!=":
		return actual != want
	case "=~", "=*":
		return re != nil && re.MatchString(actual)
	}
	return false
}

func (c *comparisonCondition) String() string {
	return fmt.Sprintf("%s %s %s", c.field, c.op, c.value)
}

type checkCondition struct {
	name  string
	state CheckState
}

func (c *checkCondition) Evaluate(st *PRState) bool {
	return st.HasCheckState(c.name, c.state)
}

var simpleCheckNameRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func formatCheckName(name string) string {
	if simpleCheckNameRegexp.MatchString(name) {
		return name
	}
	return strconv.Quote(name)
}

func (c *checkCondition) String() string {
	return "check[" + formatCheckName(c.name) + "] == " + string(c.state)
}

func isListField(field string) bool {
	kind, ok := conditionFieldKind(field)
	return ok && kind == fieldList
}

type membershipCondition struct {
	field string
	op    string
	value string

	regex *regexp.Regexp
}

func (c *membershipCondition) values(st *PRState) []string {
	switch c.field {
	case "labels":
		names := make([]string, 0, len(st.Labels))
		for name, present := range st.Labels {
			if present {
				names = append(names, name)
			}
		}
		return names
	case "approved-by":
		return st.ApprovedBy
	case "changes-requested-by":
		return st.ChangesRequestedBy
	}
	return nil
}

func (c *membershipCondition) Evaluate(st *PRState) bool {
	for _, value := range c.values(st) {
		switch c.op {
		case "==":
			if value == c.value {
				return true
			}
		case "=~", "=*":
			if c.regex != nil && c.regex.MatchString(value) {
				return true
			}
		}
	}
	return false
}

func (c *membershipCondition) String() string {
	name := "contains"
	switch c.op {
	case "=~":
		name = "matches"
	case "=*":
		name = "glob"
	}
	return fmt.Sprintf("%s(%s, %s)", name, c.field, strconv.Quote(c.value))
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

func compileExpr(e *exprNode) (Condition, error) {
	if e.kind == exprAtom {
		return compileBoolExpr(e)
	}
	switch e.op {
	case "and", "or":
		children, err := compileLogicalExpr(e)
		if err != nil {
			return nil, err
		}
		if e.op == "and" {
			return &AndCondition{Children: children}, nil
		}
		return &OrCondition{Children: children}, nil
	case "not":
		if len(e.args) != 1 || e.args[0].kind != argExpr {
			return nil, fmt.Errorf("condition %q: not() requires a condition", e.raw)
		}
		child, err := compileExpr(e.args[0].expr)
		if err != nil {
			return nil, err
		}
		return &NotCondition{Child: child}, nil
	case "contains", "matches", "glob":
		return compileMembershipExpr(e)
	case "==", "!=", ">", ">=", "<", "<=", "=~", "=*":
		return compileComparisonExpr(e)
	default:
		return nil, fmt.Errorf("condition %q: unknown function %q", e.raw, e.op)
	}
}

func compileBoolExpr(e *exprNode) (Condition, error) {
	if len(e.args) != 1 || e.args[0].kind != argToken {
		return nil, fmt.Errorf("invalid condition %q", e.raw)
	}
	field := e.args[0].text
	kind, ok := conditionFieldKind(field)
	if !ok || kind != fieldBool {
		return nil, fmt.Errorf("invalid condition %q", e.raw)
	}
	return &boolCondition{field: field}, nil
}

func compileLogicalExpr(e *exprNode) ([]Condition, error) {
	if len(e.args) != 1 || e.args[0].kind != argList {
		return nil, fmt.Errorf("condition %q: %s() requires a condition list", e.raw, "and/or")
	}
	items := e.args[0].items
	children := make([]Condition, 0, len(items))
	for _, item := range items {
		if item.kind != argExpr {
			return nil, fmt.Errorf("condition %q: invalid condition argument", e.raw)
		}
		child, err := compileExpr(item.expr)
		if err != nil {
			return nil, err
		}
		children = append(children, child)
	}
	return children, nil
}

func isScalarArg(arg exprArg) bool {
	return arg.kind == argToken || arg.kind == argQuoted
}

func compileMembershipExpr(e *exprNode) (Condition, error) {
	if len(e.args) != 2 || !isScalarArg(e.args[0]) || !isScalarArg(e.args[1]) {
		return nil, fmt.Errorf("condition %q: %s() requires exactly 2 arguments", e.raw, e.op)
	}
	field := strings.TrimSpace(e.args[0].text)
	if !isListField(field) {
		return nil, fmt.Errorf("condition %q: unknown list field %q", e.raw, field)
	}
	value := e.args[1].text
	if value == "" {
		return nil, fmt.Errorf("condition %q: empty value", e.raw)
	}
	op, ok := membershipOperator(e.op)
	if !ok {
		return nil, fmt.Errorf("condition %q: unknown function %q", e.raw, e.op)
	}
	c := &membershipCondition{field: field, op: op, value: value}
	if op != "==" {
		re, err := compilePattern(op, value)
		if err != nil {
			return nil, fmt.Errorf("condition %q: %w", e.raw, err)
		}
		c.regex = re
	}
	return c, nil
}

func compileComparisonExpr(e *exprNode) (Condition, error) {
	if len(e.args) != 2 || e.args[0].kind != argToken || !isScalarArg(e.args[1]) {
		return nil, fmt.Errorf("invalid condition %q", e.raw)
	}
	field := e.args[0].text
	value := e.args[1].text
	if value == "" {
		return nil, fmt.Errorf("condition %q has empty value", e.raw)
	}
	if strings.HasPrefix(field, "check[") {
		return compileCheckExpr(e, field, value)
	}
	kind, ok := conditionFieldKind(field)
	if !ok {
		return nil, fmt.Errorf("condition %q: unknown field %q", e.raw, field)
	}
	if kind == fieldBool || kind == fieldList {
		return nil, fmt.Errorf("condition %q: unknown field %q", e.raw, field)
	}
	switch kind {
	case fieldInt:
		if !operatorAllowed(kind, e.op) {
			return nil, fmt.Errorf("condition %q: numeric operator %q is not supported", e.raw, e.op)
		}
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("condition %q: invalid integer %q", e.raw, value)
		}
		return &comparisonCondition{field: field, op: e.op, value: value, intValue: n}, nil
	case fieldAge:
		if !strings.HasSuffix(value, " ago") {
			return nil, fmt.Errorf("condition %q: created-at only supports '<duration> ago'", e.raw)
		}
		dur, err := parseAgeDuration(strings.TrimSuffix(value, " ago"))
		if err != nil {
			return nil, fmt.Errorf("condition %q: %w", e.raw, err)
		}
		if !operatorAllowed(kind, e.op) {
			return nil, fmt.Errorf("condition %q: invalid date operator %q", e.raw, e.op)
		}
		return &comparisonCondition{field: field, op: e.op, value: value, duration: dur}, nil
	case fieldString:
		if !operatorAllowed(kind, e.op) {
			return nil, fmt.Errorf("condition %q: invalid string operator %q", e.raw, e.op)
		}
		c := &comparisonCondition{field: field, op: e.op, value: value}
		if e.op == "=~" || e.op == "=*" {
			re, err := compilePattern(e.op, value)
			if err != nil {
				return nil, fmt.Errorf("condition %q: %w", e.raw, err)
			}
			c.regex = re
		}
		return c, nil
	default:
		return nil, fmt.Errorf("condition %q: unknown field %q", e.raw, field)
	}
}

func compileCheckExpr(e *exprNode, field, value string) (Condition, error) {
	name, ok := parseCheckField(field)
	if !ok {
		return nil, fmt.Errorf("invalid condition %q", e.raw)
	}
	if name == "" {
		return nil, fmt.Errorf("condition %q: empty check name", e.raw)
	}
	if e.op != "==" && e.op != "!=" {
		return nil, fmt.Errorf("invalid condition %q", e.raw)
	}
	state, ok := parseCheckState(strings.TrimSpace(value))
	if !ok {
		return nil, fmt.Errorf("condition %q: invalid check state %q", e.raw, strings.TrimSpace(value))
	}
	cond := Condition(&checkCondition{name: name, state: state})
	if e.op == "!=" {
		cond = &NotCondition{Child: cond}
	}
	return cond, nil
}

func parseCheckField(field string) (string, bool) {
	if !strings.HasPrefix(field, "check[") || !strings.HasSuffix(field, "]") {
		return "", false
	}
	inner := field[len("check[") : len(field)-1]
	if inner == "" {
		return "", false
	}
	switch inner[0] {
	case '"', '\'', '`':
		unquoted := stripOptionalQuotes(inner)
		if unquoted == inner {
			return "", false
		}
		return strings.TrimSpace(unquoted), true
	default:
		if strings.Contains(inner, "]") {
			return "", false
		}
		return strings.TrimSpace(inner), true
	}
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

func compilePattern(op, value string) (*regexp.Regexp, error) {
	if op == "=~" {
		// Prometheus-style regular expression: full string match.
		re, err := regexp.Compile("^(?:" + value + ")$")
		if err != nil {
			return nil, fmt.Errorf("invalid regexp %q: %w", value, err)
		}
		return re, nil
	}
	var b strings.Builder
	_, _ = b.WriteString("^")
	for _, r := range value {
		switch r {
		case '*':
			_, _ = b.WriteString(".*")
		case '?':
			_, _ = b.WriteString(".")
		default:
			_, _ = b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	_, _ = b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, fmt.Errorf("invalid glob %q: %w", value, err)
	}
	return re, nil
}

func parseAgeDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	if strings.Contains(s, ":") {
		parts := strings.Split(s, ":")
		if len(parts) < 2 || len(parts) > 3 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		hours, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		minutes, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		var seconds int64
		if len(parts) == 3 {
			seconds, err = strconv.ParseInt(parts[2], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("invalid duration %q", raw)
			}
		}
		return time.Duration(hours)*time.Hour + time.Duration(minutes)*time.Minute + time.Duration(seconds)*time.Second, nil
	}

	var total time.Duration
	i := 0
	for i < len(s) {
		j := i
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if i == j || j >= len(s) {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		n, err := strconv.ParseInt(s[i:j], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		switch s[j] {
		case 'd':
			total += time.Duration(n) * 24 * time.Hour
		case 'h':
			total += time.Duration(n) * time.Hour
		case 'm':
			total += time.Duration(n) * time.Minute
		case 's':
			total += time.Duration(n) * time.Second
		default:
			return 0, fmt.Errorf("invalid duration unit %q", string(s[j]))
		}
		i = j + 1
	}
	if i != len(s) {
		return 0, fmt.Errorf("invalid duration %q", raw)
	}
	return total, nil
}

func collectCheckNames(c Condition, out map[string]struct{}) {
	switch v := c.(type) {
	case *AndCondition:
		for _, ch := range v.Children {
			collectCheckNames(ch, out)
		}
	case *OrCondition:
		for _, ch := range v.Children {
			collectCheckNames(ch, out)
		}
	case *NotCondition:
		collectCheckNames(v.Child, out)
	case *checkCondition:
		out[v.name] = struct{}{}
	}
}

func usesReviewThreads(c Condition) bool {
	switch v := c.(type) {
	case *AndCondition:
		for _, ch := range v.Children {
			if usesReviewThreads(ch) {
				return true
			}
		}
	case *OrCondition:
		for _, ch := range v.Children {
			if usesReviewThreads(ch) {
				return true
			}
		}
	case *NotCondition:
		return usesReviewThreads(v.Child)
	case *comparisonCondition:
		return v.field == "review-threads-unresolved"
	}
	return false
}
