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
	return "and(" + joinConditions(c.Children) + ")"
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
	return "or(" + joinConditions(c.Children) + ")"
}

type NotCondition struct {
	Child Condition
}

func (c *NotCondition) Evaluate(st *PRState) bool {
	return !c.Child.Evaluate(st)
}

func (c *NotCondition) String() string {
	return "not(" + c.Child.String() + ")"
}

func joinConditions(cs []Condition) string {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = c.String()
	}
	return strings.Join(parts, ", ")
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

	intValue  int64
	duration  time.Duration
	regex     *regexp.Regexp
	labelName string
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
	case "approved-by":
		return matchList(st.ApprovedBy, c.op, c.value, c.regex)
	case "changes-requested-by":
		return matchList(st.ChangesRequestedBy, c.op, c.value, c.regex)
	case "created-at":
		now := st.Now
		if now.IsZero() {
			now = time.Now()
		}
		return compareTime(st.CreatedAt, c.op, now.Add(-c.duration))
	case "label":
		has := st.Labels[c.labelName]
		switch c.op {
		case "==":
			return has
		case "!=":
			return !has
		case "=~", "=*":
			if c.regex == nil {
				return false
			}
			if c.regex.MatchString(c.labelName) && has {
				return true
			}
			for name := range st.Labels {
				if c.regex.MatchString(name) {
					return true
				}
			}
			return false
		}
		return false
	case "base":
		return compareString(st.BaseBranch, c.op, c.value, c.regex)
	case "head":
		return compareString(st.HeadBranch, c.op, c.value, c.regex)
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

func matchList(values []string, op, want string, re *regexp.Regexp) bool {
	switch op {
	case "==":
		for _, v := range values {
			if v == want {
				return true
			}
		}
		return false
	case "!=":
		for _, v := range values {
			if v == want {
				return false
			}
		}
		return true
	case "=~", "=*":
		for _, v := range values {
			if re != nil && re.MatchString(v) {
				return true
			}
		}
		return false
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

// ParseConditionList parses a YAML list of conditions as an implicit AND.
func ParseConditionList(items []any) (Condition, error) {
	if len(items) == 0 {
		return &AndCondition{}, nil
	}
	if len(items) == 1 {
		return parseConditionRaw(items[0], 0)
	}
	children := make([]Condition, 0, len(items))
	for _, item := range items {
		c, err := parseConditionRaw(item, 0)
		if err != nil {
			return nil, err
		}
		children = append(children, c)
	}
	return &AndCondition{Children: children}, nil
}

func parseConditionRaw(raw any, depth int) (Condition, error) {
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
		children := make([]Condition, 0, len(v))
		for key, val := range v {
			c, err := parseComposite(key, val, depth)
			if err != nil {
				return nil, err
			}
			children = append(children, c)
		}
		return &AndCondition{Children: children}, nil
	case []any:
		return ParseConditionList(v)
	default:
		return nil, fmt.Errorf("unsupported condition type %T", raw)
	}
}

func parseComposite(key string, val any, depth int) (Condition, error) {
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
		children := make([]Condition, 0, len(items))
		for _, item := range items {
			c, err := parseConditionRaw(item, depth+1)
			if err != nil {
				return nil, err
			}
			children = append(children, c)
		}
		if key == "and" {
			return &AndCondition{Children: children}, nil
		}
		return &OrCondition{Children: children}, nil
	case "not":
		c, err := parseConditionRaw(val, depth+1)
		if err != nil {
			return nil, err
		}
		return &NotCondition{Child: c}, nil
	default:
		return nil, fmt.Errorf("unknown condition combinator %q", key)
	}
}

var (
	leafConditionRegexp  = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9-]*)\s*(==|!=|>=|<=|=~|!~|=\*|!\*|>|<)\s*(.+)$`)
	checkConditionRegexp = regexp.MustCompile("^check\\[((?:\"(?:[^\"\\\\]|\\\\.)*\")|(?:'(?:[^'\\\\]|\\\\.)*')|(?:\\x60[^\\x60]*\\x60)|(?:[^\\]]+))\\]\\s*(==|!=)\\s*(.+)$")
)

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

func parseConditionString(raw string, depth int) (Condition, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty condition")
	}
	// Logical shorthand: "not conflict".
	if strings.HasPrefix(s, "not ") {
		inner, err := parseConditionString(strings.TrimSpace(s[len("not "):]), depth+1)
		if err != nil {
			return nil, err
		}
		return &NotCondition{Child: inner}, nil
	}

	if m := checkConditionRegexp.FindStringSubmatch(s); m != nil {
		name := strings.TrimSpace(stripOptionalQuotes(strings.TrimSpace(m[1])))
		if name == "" {
			return nil, fmt.Errorf("condition %q: empty check name", raw)
		}
		state, ok := parseCheckState(strings.TrimSpace(stripOptionalQuotes(strings.TrimSpace(m[3]))))
		if !ok {
			return nil, fmt.Errorf("condition %q: invalid check state %q", raw, strings.TrimSpace(m[3]))
		}
		cond := Condition(&checkCondition{name: name, state: state})
		if m[2] == "!=" {
			cond = &NotCondition{Child: cond}
		}
		return cond, nil
	}

	m := leafConditionRegexp.FindStringSubmatch(s)
	if m == nil {
		switch s {
		case "conflict", "draft", "merged", "closed":
			return &boolCondition{field: s}, nil
		default:
			return nil, fmt.Errorf("invalid condition %q", raw)
		}
	}

	field := m[1]
	op := m[2]
	value := strings.TrimSpace(m[3])
	if value == "" {
		return nil, fmt.Errorf("condition %q has empty value", raw)
	}
	value = stripOptionalQuotes(value)

	negate := false
	switch op {
	case "!~":
		op = "=~"
		negate = true
	case "!*":
		op = "=*"
		negate = true
	}

	var cond Condition
	var err error

	switch field {
	case "commits-behind", "approved-count", "changes-requested-count", "review-threads-unresolved":
		if op != "==" && op != "!=" && op != ">" && op != ">=" && op != "<" && op != "<=" {
			return nil, fmt.Errorf("condition %q: numeric operator %q is not supported", raw, op)
		}
		var n int64
		n, err = strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("condition %q: invalid integer %q", raw, value)
		}
		cond = &comparisonCondition{field: field, op: op, value: value, intValue: n}
	case "approved-by", "changes-requested-by":
		if op != "==" && op != "!=" && op != "=~" && op != "=*" {
			return nil, fmt.Errorf("condition %q: invalid list operator %q", raw, op)
		}
		c := &comparisonCondition{field: field, op: op, value: value}
		if op == "=~" || op == "=*" {
			var re *regexp.Regexp
			re, err = compilePattern(op, value)
			if err != nil {
				return nil, fmt.Errorf("condition %q: %w", raw, err)
			}
			c.regex = re
		}
		cond = c
	case "created-at":
		if !strings.HasSuffix(value, " ago") {
			return nil, fmt.Errorf("condition %q: created-at only supports '<duration> ago'", raw)
		}
		var dur time.Duration
		dur, err = parseAgeDuration(strings.TrimSuffix(value, " ago"))
		if err != nil {
			return nil, fmt.Errorf("condition %q: %w", raw, err)
		}
		if op != "==" && op != "!=" && op != ">" && op != ">=" && op != "<" && op != "<=" {
			return nil, fmt.Errorf("condition %q: invalid date operator %q", raw, op)
		}
		cond = &comparisonCondition{field: field, op: op, value: value, duration: dur}
	case "label":
		if op != "==" && op != "!=" && op != "=~" && op != "=*" {
			return nil, fmt.Errorf("condition %q: invalid label operator %q", raw, op)
		}
		c := &comparisonCondition{field: field, op: op, value: value, labelName: value}
		if op == "=~" || op == "=*" {
			var re *regexp.Regexp
			re, err = compilePattern(op, value)
			if err != nil {
				return nil, fmt.Errorf("condition %q: %w", raw, err)
			}
			c.regex = re
		}
		cond = c
	case "base", "head", "author", "title":
		if op != "==" && op != "!=" && op != "=~" && op != "=*" {
			return nil, fmt.Errorf("condition %q: invalid string operator %q", raw, op)
		}
		c := &comparisonCondition{field: field, op: op, value: value}
		if op == "=~" || op == "=*" {
			var re *regexp.Regexp
			re, err = compilePattern(op, value)
			if err != nil {
				return nil, fmt.Errorf("condition %q: %w", raw, err)
			}
			c.regex = re
		}
		cond = c
	default:
		return nil, fmt.Errorf("condition %q: unknown field %q", raw, field)
	}
	if negate {
		cond = &NotCondition{Child: cond}
	}
	return cond, nil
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
