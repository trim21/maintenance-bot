package rules

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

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
