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

type outputConfig struct {
	MergeQueue       *outputMergeQueue `yaml:"merge_queue,omitempty"`
	QueueRules       []outputQueueRule `yaml:"queue_rules,omitempty"`
	PullRequestRules []outputRule      `yaml:"pull_request_rules,omitempty"`
}

type outputMergeQueue struct {
	MaxParallelChecks int    `yaml:"max_parallel_checks,omitempty"`
	QueuedLabel       string `yaml:"queued_label,omitempty"`
	DequeuedLabel     string `yaml:"dequeued_label,omitempty"`
}

type outputQueueRule struct {
	Name         string `yaml:"name"`
	UpdateMethod string `yaml:"update_method,omitempty"`
	MergeMethod  string `yaml:"merge_method,omitempty"`
}

type outputRule struct {
	Name       string        `yaml:"name"`
	Conditions []any         `yaml:"conditions"`
	Actions    outputActions `yaml:"actions"`
}

type outputActions struct {
	Label    *outputLabelAction    `yaml:"label,omitempty"`
	Merge    *outputMergeAction    `yaml:"merge,omitempty"`
	Queue    *outputQueueAction    `yaml:"queue,omitempty"`
	Backport *outputBackportAction `yaml:"backport,omitempty"`
}

type outputLabelAction struct {
	Add       []string `yaml:"add,omitempty"`
	Remove    []string `yaml:"remove,omitempty"`
	Toggle    []string `yaml:"toggle,omitempty"`
	RemoveAll bool     `yaml:"remove_all,omitempty"`
}

type outputMergeAction struct {
	Method string `yaml:"method,omitempty"`
}

type outputQueueAction struct {
	Name string `yaml:"name"`
}

type outputBackportAction struct {
	Branches []string `yaml:"branches,omitempty"`
}

type legacyConfig struct {
	MergeQueue       *legacyMergeQueue `yaml:"merge_queue"`
	QueueRules       []legacyQueueRule `yaml:"queue_rules"`
	PullRequestRules []legacyRule      `yaml:"pull_request_rules"`
}

type legacyMergeQueue struct {
	MaxParallelChecks int    `yaml:"max_parallel_checks"`
	QueuedLabel       string `yaml:"queued_label"`
	DequeuedLabel     string `yaml:"dequeued_label"`
}

type legacyQueueRule struct {
	Name         string `yaml:"name"`
	UpdateMethod string `yaml:"update_method"`
	MergeMethod  string `yaml:"merge_method"`
}

type legacyRule struct {
	Name       string        `yaml:"name"`
	Conditions []any         `yaml:"conditions"`
	Actions    legacyActions `yaml:"actions"`
}

type legacyActions struct {
	Label    *legacyLabelAction    `yaml:"label"`
	Merge    *legacyMergeAction    `yaml:"merge"`
	Queue    *legacyQueueAction    `yaml:"queue"`
	Backport *legacyBackportAction `yaml:"backport"`
}

type legacyLabelAction struct {
	Add       []string `yaml:"add"`
	Remove    []string `yaml:"remove"`
	Toggle    []string `yaml:"toggle"`
	RemoveAll bool     `yaml:"remove_all"`
}

type legacyMergeAction struct {
	Method string `yaml:"method"`
}

type legacyQueueAction struct {
	Name string `yaml:"name"`
}

type legacyBackportAction struct {
	Branches []string `yaml:"branches"`
}

var legacyLeafRegexp = regexp.MustCompile(`^([#A-Za-z][A-Za-z0-9_#-]*)\s*(!=|>=|<=|~=|\*=|>|<|=)\s*(.+)$`)

// Convert turns a legacy .github/mergify.yml file into the new
// .github/maintenance-bot.yaml syntax and validates the result with the new
// configuration parser.
func Convert(data []byte) ([]byte, error) {
	var legacy legacyConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&legacy); err != nil {
		return nil, fmt.Errorf("parse legacy config: %w", err)
	}

	out := outputConfig{}
	if legacy.MergeQueue != nil {
		out.MergeQueue = &outputMergeQueue{
			MaxParallelChecks: legacy.MergeQueue.MaxParallelChecks,
			QueuedLabel:       legacy.MergeQueue.QueuedLabel,
			DequeuedLabel:     legacy.MergeQueue.DequeuedLabel,
		}
	}
	for _, q := range legacy.QueueRules {
		out.QueueRules = append(out.QueueRules, outputQueueRule(q))
	}
	if len(legacy.PullRequestRules) > rules.MaxRules {
		return nil, fmt.Errorf("too many pull_request_rules: %d (max %d)", len(legacy.PullRequestRules), rules.MaxRules)
	}
	for i, rule := range legacy.PullRequestRules {
		if len(rule.Conditions) > rules.MaxConditionsPerRule {
			return nil, fmt.Errorf("pull_request_rules[%d] %q: too many conditions: %d (max %d)", i, rule.Name, len(rule.Conditions), rules.MaxConditionsPerRule)
		}
		conditions, err := convertConditions(rule.Conditions)
		if err != nil {
			return nil, fmt.Errorf("pull_request_rules[%d] %q: %w", i, rule.Name, err)
		}
		actions, err := convertActions(rule.Actions)
		if err != nil {
			return nil, fmt.Errorf("pull_request_rules[%d] %q: %w", i, rule.Name, err)
		}
		out.PullRequestRules = append(out.PullRequestRules, outputRule{
			Name:       rule.Name,
			Conditions: conditions,
			Actions:    actions,
		})
	}

	converted, err := yaml.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("encode converted config: %w", err)
	}
	if _, err := rules.ParseConfig(converted); err != nil {
		return nil, fmt.Errorf("converted config failed validation: %w", err)
	}
	header := "# Migrated from .github/mergify.yml by maintenance-bot\n"
	return append([]byte(header), converted...), nil
}

func convertActions(actions legacyActions) (outputActions, error) {
	out := outputActions{}
	if actions.Label != nil {
		out.Label = &outputLabelAction{
			Add:       actions.Label.Add,
			Remove:    actions.Label.Remove,
			Toggle:    actions.Label.Toggle,
			RemoveAll: actions.Label.RemoveAll,
		}
	}
	if actions.Merge != nil {
		out.Merge = &outputMergeAction{Method: actions.Merge.Method}
	}
	if actions.Queue != nil {
		out.Queue = &outputQueueAction{Name: actions.Queue.Name}
	}
	if actions.Backport != nil {
		out.Backport = &outputBackportAction{Branches: actions.Backport.Branches}
	}
	if out.Label == nil && out.Merge == nil && out.Queue == nil && out.Backport == nil {
		return out, fmt.Errorf("rule has no supported actions")
	}
	return out, nil
}

func convertConditions(items []any) ([]any, error) {
	out := make([]any, 0, len(items))
	for _, item := range items {
		converted, err := convertConditionRaw(item, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, converted)
	}
	return out, nil
}

func convertConditionRaw(raw any, depth int) (any, error) {
	if depth > 16 {
		return nil, fmt.Errorf("condition nesting exceeds 16")
	}
	switch v := raw.(type) {
	case string:
		return convertConditionString(v)
	case map[string]any:
		if len(v) != 1 {
			return nil, fmt.Errorf("unsupported legacy condition map with %d keys", len(v))
		}
		for key, val := range v {
			return convertConditionComposite(key, val, depth)
		}
		return nil, fmt.Errorf("empty condition map")
	case []any:
		return convertConditions(v)
	default:
		return nil, fmt.Errorf("unsupported condition type %T", raw)
	}
}

func convertConditionComposite(key string, val any, depth int) (any, error) {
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
		converted := make([]any, 0, len(items))
		for _, item := range items {
			c, err := convertConditionRaw(item, depth+1)
			if err != nil {
				return nil, err
			}
			converted = append(converted, c)
		}
		return map[string]any{key: converted}, nil
	case "not":
		c, err := convertConditionRaw(val, depth+1)
		if err != nil {
			return nil, err
		}
		return map[string]any{"not": c}, nil
	default:
		return nil, fmt.Errorf("unknown condition combinator %q", key)
	}
}

func convertConditionString(raw string) (any, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty condition")
	}
	if strings.HasPrefix(s, "-") {
		inner, err := convertConditionString(strings.TrimSpace(s[1:]))
		if err != nil {
			return nil, err
		}
		return map[string]any{"not": inner}, nil
	}
	if strings.HasPrefix(s, "not ") {
		inner, err := convertConditionString(strings.TrimSpace(s[len("not "):]))
		if err != nil {
			return nil, err
		}
		return map[string]any{"not": inner}, nil
	}
	m := legacyLeafRegexp.FindStringSubmatch(s)
	if m == nil {
		switch s {
		case "conflict", "draft", "merged", "closed":
			return s, nil
		default:
			return nil, fmt.Errorf("unsupported legacy condition %q", raw)
		}
	}
	field, op, value := m[1], m[2], strings.TrimSpace(m[3])
	if value == "" {
		return nil, fmt.Errorf("condition %q has empty value", raw)
	}
	if state, ok := legacyCheckState(field); ok {
		switch op {
		case "=":
			return fmt.Sprintf("check[%s] == %s", formatCheckName(value), state), nil
		case "!=":
			return fmt.Sprintf("check[%s] != %s", formatCheckName(value), state), nil
		default:
			return nil, fmt.Errorf("condition %q: unsupported check operator %q", raw, op)
		}
	}
	newField, err := mapField(field)
	if err != nil {
		return nil, err
	}
	if isListField(newField) {
		return convertListCondition(raw, newField, op, value)
	}
	newOp := op
	switch op {
	case "=":
		newOp = "=="
	case "*=":
		newOp = "=*"
	case "~=":
		newOp = "=~"
		value = legacyRegexToFullMatch(value)
	}
	return fmt.Sprintf("%s %s %s", newField, newOp, value), nil
}

func isListField(field string) bool {
	switch field {
	case "labels", "approved-by", "changes-requested-by":
		return true
	}
	return false
}

func convertListCondition(raw, field, op, value string) (any, error) {
	value = stripLegacyQuotes(strings.TrimSpace(value))
	switch op {
	case "=":
		return fmt.Sprintf("contains(%s, %s)", field, strconv.Quote(value)), nil
	case "!=":
		return fmt.Sprintf("not(contains(%s, %s))", field, strconv.Quote(value)), nil
	case "~=":
		return fmt.Sprintf("matches(%s, %s)", field, strconv.Quote(legacyRegexToFullMatch(value))), nil
	case "*=":
		return fmt.Sprintf("glob(%s, %s)", field, strconv.Quote(value)), nil
	default:
		return nil, fmt.Errorf("condition %q: unsupported operator %q for list field %q", raw, op, field)
	}
}

func stripLegacyQuotes(value string) string {
	if len(value) < 2 {
		return value
	}
	first, last := value[0], value[len(value)-1]
	switch {
	case first == '"' && last == '"':
		if unquoted, err := strconv.Unquote(value); err == nil {
			return unquoted
		}
	case first == '\'' && last == '\'':
		return value[1 : len(value)-1]
	case first == '`' && last == '`':
		return value[1 : len(value)-1]
	}
	return value
}

func mapField(field string) (string, error) {
	switch field {
	case "#commits-behind", "commits-behind":
		return "commits-behind", nil
	case "#approved-reviews-by":
		return "approved-count", nil
	case "approved-reviews-by":
		return "approved-by", nil
	case "#changes-requested-reviews-by":
		return "changes-requested-count", nil
	case "changes-requested-reviews-by":
		return "changes-requested-by", nil
	case "#review-threads-unresolved", "review-threads-unresolved":
		return "review-threads-unresolved", nil
	case "label":
		return "labels", nil
	case "base", "head", "author", "title", "created-at":
		return field, nil
	default:
		return "", fmt.Errorf("unsupported legacy field %q", field)
	}
}

func legacyCheckState(field string) (string, bool) {
	switch field {
	case "check-success":
		return "success", true
	case "check-failure":
		return "failure", true
	case "check-neutral":
		return "neutral", true
	case "check-skipped":
		return "skipped", true
	case "check-pending":
		return "pending", true
	default:
		return "", false
	}
}

var simpleCheckNameRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func formatCheckName(name string) string {
	if simpleCheckNameRegexp.MatchString(name) {
		return name
	}
	return strconv.Quote(name)
}

func legacyRegexToFullMatch(value string) string {
	prefix := ""
	suffix := ""
	if !strings.HasPrefix(value, "^") {
		prefix = ".*"
	}
	if !strings.HasSuffix(value, "$") {
		suffix = ".*"
	}
	return prefix + value + suffix
}
