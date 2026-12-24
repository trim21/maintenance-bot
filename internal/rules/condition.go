package rules

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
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
