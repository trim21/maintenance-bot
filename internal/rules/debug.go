package rules

import (
	"fmt"
	"strings"
)

type ConditionResult struct {
	Matched  bool
	Text     string
	Children []ConditionResult
}

type RuleEvaluation struct {
	Rule     PullRequestRule
	Result   ConditionResult
	Implicit []ConditionResult
}

func EvaluateRules(cfg *Config, st *PRState) []RuleEvaluation {
	evals := make([]RuleEvaluation, 0, len(cfg.PullRequestRules))
	for _, rule := range cfg.PullRequestRules {
		ev := RuleEvaluation{
			Rule:   rule,
			Result: EvaluateCondition(rule.Conditions, st),
		}
		if rule.Actions.Queue != nil || rule.Actions.Merge != nil {
			ev.Implicit = append(ev.Implicit, ConditionResult{
				Matched: !st.Conflict,
				Text:    "not(conflict)",
			})
		}
		evals = append(evals, ev)
	}
	return evals
}

func EvaluateCondition(c Condition, st *PRState) ConditionResult {
	switch v := c.(type) {
	case *AndCondition:
		children := make([]ConditionResult, 0, len(v.Children))
		matched := true
		for _, child := range v.Children {
			res := EvaluateCondition(child, st)
			if !res.Matched {
				matched = false
			}
			children = append(children, res)
		}
		return ConditionResult{Matched: matched, Text: "all of:", Children: children}
	case *OrCondition:
		children := make([]ConditionResult, 0, len(v.Children))
		matched := false
		for _, child := range v.Children {
			res := EvaluateCondition(child, st)
			if res.Matched {
				matched = true
			}
			children = append(children, res)
		}
		return ConditionResult{Matched: matched, Text: "any of:", Children: children}
	case *NotCondition:
		child := EvaluateCondition(v.Child, st)
		return ConditionResult{Matched: !child.Matched, Text: "not:", Children: []ConditionResult{child}}
	default:
		return ConditionResult{Matched: c.Evaluate(st), Text: c.String()}
	}
}

func RenderSummary(evals []RuleEvaluation) (title, summary string) {
	matchedRules := 0
	var b strings.Builder
	_, _ = b.WriteString("## maintenance-bot rule evaluation\n\n")
	for _, ev := range evals {
		if ev.Result.Matched {
			matchedRules++
		}
		matched := "not matched"
		if ev.Result.Matched {
			matched = "matched"
		}
		fmt.Fprintf(&b, "### Rule: %s (%s) — %s\n\n", ev.Rule.Name, describeActions(ev.Rule.Actions), matched)
		if ev.Result.Text == "all of:" && len(ev.Result.Children) > 0 {
			// The top-level condition list is an implicit AND; render its
			// children directly instead of adding a redundant "all of:" layer.
			for _, child := range ev.Result.Children {
				renderConditionResult(&b, child, 0)
			}
		} else {
			renderConditionResult(&b, ev.Result, 0)
		}
		for _, child := range ev.Implicit {
			renderImplicitConditionResult(&b, child, 0)
		}
		_, _ = b.WriteString("\n")
	}
	title = fmt.Sprintf("%d rules evaluated, %d matched", len(evals), matchedRules)
	summary = b.String()
	const maxSummaryBytes = 60000
	if len(summary) > maxSummaryBytes {
		cut := maxSummaryBytes
		for cut > 0 && (summary[cut]&0xC0) == 0x80 {
			cut--
		}
		summary = summary[:cut] + "\n\n...(summary truncated)"
	}
	return title, summary
}

func describeActions(actions Actions) string {
	var parts []string
	if actions.Label != nil {
		parts = append(parts, "label")
	}
	if actions.Merge != nil {
		parts = append(parts, "merge: "+actions.Merge.Method)
	}
	if actions.Queue != nil {
		parts = append(parts, "queue: "+actions.Queue.Name)
	}
	if actions.Backport != nil {
		parts = append(parts, "backport")
	}
	if len(parts) == 0 {
		return "no action"
	}
	return strings.Join(parts, ", ")
}

func renderConditionResult(b *strings.Builder, res ConditionResult, depth int) {
	renderConditionResultWithSuffix(b, res, depth, "")
}

func renderImplicitConditionResult(b *strings.Builder, res ConditionResult, depth int) {
	renderConditionResultWithSuffix(b, res, depth, " (implicit)")
}

func renderConditionResultWithSuffix(b *strings.Builder, res ConditionResult, depth int, suffix string) {
	indent := strings.Repeat("  ", depth)
	mark := "[ ]"
	if res.Matched {
		mark = "[x]"
	}
	if len(res.Children) > 0 {
		fmt.Fprintf(b, "%s- %s %s\n", indent, mark, res.Text)
		for _, child := range res.Children {
			renderConditionResult(b, child, depth+1)
		}
		return
	}
	text := strings.ReplaceAll(res.Text, "\n", " ")
	text = strings.ReplaceAll(text, "`", "'")
	fmt.Fprintf(b, "%s- %s `%s`%s\n", indent, mark, text, suffix)
}
