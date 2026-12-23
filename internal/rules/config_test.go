package rules

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const validConfig = `
merge_queue:
  max_parallel_checks: 1
  queued_label: "ci:queued"
  dequeued_label: "ci:dequeued"

queue_rules:
  - name: default
    update_method: merge
  - name: renovate
    update_method: merge
    merge_method: squash

pull_request_rules:
  - name: label conflicts
    conditions:
      - conflict
    actions:
      label:
        toggle:
          - conflict

  - name: label dependency updates
    conditions:
      - or:
          - author == renovate[bot]
          - author == dependabot[bot]
      - 'contains(labels, "dependencies")'
      - 'not(contains(labels, "ci:manual-merge"))'
    actions:
      label:
        add:
          - ci:auto-merge

  - name: automatic merge
    conditions:
      - base == master
      - commits-behind == 0
      - or:
          - approved-count >= 1
          - 'contains(labels, "ci:auto-merge")'
      - not:
          and:
            - head =* renovate/lockfile-maintenance-*
            - created-at > 24h ago
      - review-threads-unresolved == 0
      - check[lint] == success
      - check[test] == success
    actions:
      queue:
        name: default

  - name: direct squash merge
    conditions:
      - base == master
      - 'contains(labels, "ci:auto-merge")'
    actions:
      merge:
        method: squash

  - name: backport to 7.x
    conditions:
      - 'contains(labels, "backport/7.x")'
    actions:
      backport:
        branches:
          - "7.x"
`

func TestParseConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte(validConfig))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if len(cfg.QueueRules) != 2 {
		t.Fatalf("QueueRules = %d, want 2", len(cfg.QueueRules))
	}
	if len(cfg.PullRequestRules) != 5 {
		t.Fatalf("PullRequestRules = %d, want 5", len(cfg.PullRequestRules))
	}
	if !cfg.NeedsReviewThreads() {
		t.Fatal("NeedsReviewThreads() = false, want true")
	}
	if cfg.MergeQueue.MaxParallelChecks != 1 {
		t.Fatalf("MaxParallelChecks = %d", cfg.MergeQueue.MaxParallelChecks)
	}
	q, ok := cfg.QueueRule("renovate")
	if !ok || q.EffectiveUpdateMethod() != "merge" || q.EffectiveMergeMethod() != "squash" {
		t.Fatalf("QueueRule(renovate) = %+v, %v", q, ok)
	}
	if q, ok := cfg.QueueRule("default"); !ok || q.EffectiveMergeMethod() != "merge" {
		t.Fatalf("QueueRule(default) = %+v, %v", q, ok)
	}
	if _, ok := cfg.QueueRule("missing"); ok {
		t.Fatal("unexpected queue")
	}
	conflictRule := cfg.PullRequestRules[0]
	if conflictRule.Actions.Label == nil || len(conflictRule.Actions.Label.Toggle) != 1 {
		t.Fatalf("conflict rule actions = %+v", conflictRule.Actions)
	}
	dependencyRule := cfg.PullRequestRules[1]
	if dependencyRule.Actions.Label == nil || len(dependencyRule.Actions.Label.Add) != 1 {
		t.Fatalf("dependency rule actions = %+v", dependencyRule.Actions)
	}
	direct := cfg.PullRequestRules[3]
	if direct.Actions.Merge == nil || direct.Actions.Merge.Method != "squash" {
		t.Fatalf("direct merge action = %+v", direct.Actions.Merge)
	}
	backport := cfg.PullRequestRules[4]
	if backport.Actions.Backport == nil || len(backport.Actions.Backport.Branches) != 1 {
		t.Fatalf("backport action = %+v", backport.Actions.Backport)
	}
}

func TestParseConfigDefaultsForMergeMethod(t *testing.T) {
	cfg, err := ParseConfig([]byte(`
pull_request_rules:
  - name: direct
    conditions:
      - base == master
    actions:
      merge: {}
  - name: queued
    conditions:
      - base == master
    actions:
      queue:
        name: q
queue_rules:
  - name: q
`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.PullRequestRules[0].Actions.Merge.Method != "merge" {
		t.Fatalf("default merge method = %q", cfg.PullRequestRules[0].Actions.Merge.Method)
	}
	q, _ := cfg.QueueRule("q")
	if q.EffectiveUpdateMethod() != "merge" || q.EffectiveMergeMethod() != "merge" {
		t.Fatalf("queue defaults = %+v", q)
	}
	if cfg.NeedsReviewThreads() {
		t.Fatal("NeedsReviewThreads should be false")
	}
}

func TestParseConfigErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "invalid yaml",
			yaml: "\t",
			want: "parse maintenance-bot config",
		},
		{
			name: "max parallel checks",
			yaml: `
merge_queue:
  max_parallel_checks: 2
`,
			want: "max_parallel_checks",
		},
		{
			name: "duplicate queue",
			yaml: `
queue_rules:
  - name: q
  - name: q
`,
			want: "duplicate queue",
		},
		{
			name: "queue missing name",
			yaml: `
queue_rules:
  - update_method: merge
`,
			want: "missing name",
		},
		{
			name: "invalid update method",
			yaml: `
queue_rules:
  - name: q
    update_method: rebase
`,
			want: "update_method",
		},
		{
			name: "invalid queue merge method",
			yaml: `
queue_rules:
  - name: q
    merge_method: fast-forward
`,
			want: "merge_method",
		},
		{
			name: "unknown queue in rule",
			yaml: `
pull_request_rules:
  - name: r
    conditions:
      - conflict
    actions:
      queue:
        name: missing
`,
			want: "unknown queue",
		},
		{
			name: "queue action missing name",
			yaml: `
queue_rules:
  - name: q
pull_request_rules:
  - name: r
    conditions:
      - conflict
    actions:
      queue: {}
`,
			want: "requires a name",
		},
		{
			name: "invalid rule merge method",
			yaml: `
pull_request_rules:
  - name: r
    conditions:
      - conflict
    actions:
      merge:
        method: fast-forward
`,
			want: "unsupported merge method",
		},
		{
			name: "invalid condition",
			yaml: `
pull_request_rules:
  - name: r
    conditions:
      - base=master
    actions:
      label:
        toggle: [conflict]
`,
			want: "pull_request_rules[0]",
		},
		{
			name: "too many conditions",
			yaml: tooManyConditionsConfig(),
			want: "too many conditions",
		},
		{
			name: "too many rules",
			yaml: tooManyRulesConfig(),
			want: "too many pull_request_rules",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tc.yaml))
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}

	if _, err := ParseConfig([]byte(strings.Repeat("x", MaxConfigBytes+1))); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("expected config too large error, got %v", err)
	}
}

func tooManyConditionsConfig() string {
	var b strings.Builder
	_, _ = b.WriteString("pull_request_rules:\n  - name: r\n    conditions:\n")
	for i := 0; i < MaxConditionsPerRule+1; i++ {
		_, _ = b.WriteString("      - conflict\n")
	}
	_, _ = b.WriteString("    actions:\n      label:\n        toggle: [conflict]\n")
	return b.String()
}

func tooManyRulesConfig() string {
	var b strings.Builder
	_, _ = b.WriteString("pull_request_rules:\n")
	for i := 0; i < MaxRules+1; i++ {
		fmt.Fprintf(&b, "  - name: r%d\n    conditions:\n      - conflict\n    actions:\n      label:\n        toggle: [conflict]\n", i)
	}
	return b.String()
}

func TestEvaluateRulesAndRenderSummary(t *testing.T) {
	cfg, err := ParseConfig([]byte(validConfig))
	if err != nil {
		t.Fatal(err)
	}
	st := testPRState()
	st.Labels["ci:auto-merge"] = true
	evals := EvaluateRules(cfg, st)
	if len(evals) != 5 {
		t.Fatalf("evaluations = %d, want 5", len(evals))
	}
	if evals[0].Result.Matched {
		t.Fatal("conflict rule should not match (state has no conflict)")
	}
	if len(evals[2].Implicit) != 1 || !evals[2].Implicit[0].Matched {
		t.Fatalf("automatic merge implicit conditions = %+v", evals[2].Implicit)
	}
	st.Conflict = true
	st.HeadBranch = "feature/fix"
	st.CreatedAt = st.Now.Add(-time.Hour)
	st.Checks = map[string]CheckState{"lint": CheckSuccess, "test": CheckSuccess}
	st.CommitsBehind = 0
	evals = EvaluateRules(cfg, st)
	byName := map[string]RuleEvaluation{}
	for _, ev := range evals {
		byName[ev.Rule.Name] = ev
	}
	if !byName["label conflicts"].Result.Matched {
		t.Fatal("label conflicts should match")
	}
	if !byName["automatic merge"].Result.Matched {
		t.Fatalf("automatic merge should match: %+v", byName["automatic merge"].Result)
	}
	if byName["direct squash merge"].Result.Matched != true {
		t.Fatal("direct merge rule should match")
	}
	if byName["backport to 7.x"].Result.Matched {
		t.Fatal("backport rule should not match")
	}
	title, summary := RenderSummary(evals)
	if !strings.Contains(title, "rules evaluated") || !strings.Contains(title, "matched") {
		t.Fatalf("title = %q", title)
	}
	for _, want := range []string{
		"### Rule: label conflicts (label) — matched",
		"### Rule: automatic merge (queue: default) — matched",
		"- [x] `conflict`",
		"- [x] any of:",
		"- [x] `base == master`",
		"- [x] `commits-behind == 0`",
		"#### Implicit conditions\n\n- [ ] `not(conflict)`",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary missing %q:\n%s", want, summary)
		}
	}
	if got := strings.Count(summary, "#### Implicit conditions"); got != 2 {
		t.Fatalf("implicit condition section count = %d, want 2:\n%s", got, summary)
	}
}

func TestRenderSummaryTruncates(t *testing.T) {
	var rules []PullRequestRule
	for i := 0; i < 1500; i++ {
		rules = append(rules, PullRequestRule{Name: fmt.Sprintf("r%d", i), Conditions: &AndCondition{Children: []Condition{&comparisonCondition{field: "base", op: "==", value: "master"}}}, Actions: Actions{Label: &LabelAction{Toggle: []string{"x"}}}})
	}
	evals := make([]RuleEvaluation, 0, len(rules))
	for _, r := range rules {
		evals = append(evals, RuleEvaluation{Rule: r, Result: EvaluateCondition(r.Conditions, testPRState())})
	}
	_, summary := RenderSummary(evals)
	if len(summary) > 60100 || !strings.HasSuffix(summary, "...(summary truncated)") {
		t.Fatalf("summary length=%d suffix=%q", len(summary), summary[len(summary)-40:])
	}
}
