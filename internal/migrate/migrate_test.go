package migrate

import (
	"strings"
	"testing"
	"time"

	"github.com/trim21/maintenance-bot/internal/rules"
)

const typicalLegacyConfig = `
merge_queue:
  max_parallel_checks: 1
  queued_label: "ci:queued"
  dequeued_label: "ci:dequeued"

queue_rules:
  - name: default
    update_method: merge

pull_request_rules:
  - name: label conflicts
    conditions:
      - conflict
    actions:
      label:
        toggle:
          - conflict

  - name: automatic merge
    conditions:
      - base=master
      - '#commits-behind=0'
      - or:
          - '#approved-reviews-by>=1'
          - label=ci:auto-merge
      - not:
          and:
            - 'head*=renovate/lockfile-maintenance-*'
            - 'created-at>24h ago'
      - '#review-threads-unresolved=0'
      - check-success=test-checks
      - '-check-failure=lint'
    actions:
      queue:
        name: default

  - name: direct squash merge
    conditions:
      - base=master
      - label=ci:auto-merge
    actions:
      merge:
        method: squash

  - name: backport to 7.x
    conditions:
      - label=backport/7.x
    actions:
      backport:
        branches:
          - "7.x"
`

func TestConvertTypicalConfig(t *testing.T) {
	converted, err := Convert([]byte(typicalLegacyConfig))
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if _, err := rules.ParseConfig(converted); err != nil {
		t.Fatalf("converted config invalid: %v\n%s", err, converted)
	}
	text := string(converted)
	for _, want := range []string{
		"commits-behind == 0",
		"approved-count >= 1",
		`contains(labels, "ci:auto-merge")`,
		"head =* renovate/lockfile-maintenance-*",
		"review-threads-unresolved == 0",
		"check[test-checks] == success",
		"not:",
		"check[lint] == failure",
		"queue:",
		"name: default",
		"merge:",
		"method: squash",
		"backport:",
		"- 7.x",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("converted config missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "#commits-behind") || strings.Contains(text, "head*=") || strings.Contains(text, "check-success") {
		t.Fatalf("converted config still contains legacy syntax:\n%s", text)
	}
}

func TestConvertRegexAndAnchors(t *testing.T) {
	legacy := `
pull_request_rules:
  - name: regex
    conditions:
      - 'title~=(?i)\[wip\]'
      - '#changes-requested-reviews-by=0'
    actions:
      label:
        toggle:
          - wip

  - name: anchored
    conditions:
      - and: &ci
          - check-success=lint
          - or:
              - check-neutral=lint
              - check-skipped=lint
      - label!=waiting-approval
    actions:
      label:
        add:
          - waiting-approval

  - name: release
    conditions:
      - not:
          and: *ci
    actions:
      label:
        remove:
          - waiting-approval
`
	converted, err := Convert([]byte(legacy))
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	cfg, err := rules.ParseConfig(converted)
	if err != nil {
		t.Fatalf("converted config invalid: %v\n%s", err, converted)
	}
	if len(cfg.PullRequestRules) != 3 {
		t.Fatalf("rules = %d, want 3", len(cfg.PullRequestRules))
	}
	for _, want := range []string{
		`not(contains(labels, "waiting-approval"))`,
	} {
		if !strings.Contains(string(converted), want) {
			t.Fatalf("converted config missing %q:\n%s", want, converted)
		}
	}
	now := time.Now()
	st := &rules.PRState{
		Title:              "Fix [WIP] feature",
		BaseBranch:         "master",
		HeadBranch:         "feature",
		Labels:             map[string]bool{},
		CreatedAt:          now,
		Now:                now,
		ApprovedBy:         []string{"alice"},
		ChangesRequestedBy: nil,
		UnresolvedThreads:  0,
		Checks:             map[string]rules.CheckState{"lint": rules.CheckSuccess},
	}
	if !cfg.PullRequestRules[0].Conditions.Evaluate(st) {
		t.Fatalf("migrated regex rule should match title %q:\n%s", st.Title, converted)
	}
	if _, err := rules.ParseConfig(converted); err != nil {
		t.Fatalf("converted config did not pass rules.ParseConfig: %v", err)
	}
}

func TestConvertListConditionPatterns(t *testing.T) {
	legacy := `
pull_request_rules:
  - name: patterns
    conditions:
      - 'label~=ci:.*'
      - 'label*=ci:*'
      - 'label="needs review"'
      - 'approved-reviews-by=alice'
      - 'changes-requested-reviews-by!=bob'
    actions:
      label:
        toggle:
          - wip
`
	converted, err := Convert([]byte(legacy))
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	text := string(converted)
	for _, want := range []string{
		`matches(labels, ".*ci:.*.*")`,
		`glob(labels, "ci:*")`,
		`contains(labels, "needs review")`,
		`contains(approved-by, "alice")`,
		`not(contains(changes-requested-by, "bob"))`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("converted config missing %q:\n%s", want, text)
		}
	}
	cfg, err := rules.ParseConfig(converted)
	if err != nil {
		t.Fatalf("converted config invalid: %v\n%s", err, converted)
	}
	st := &rules.PRState{
		Labels:             map[string]bool{"ci:auto-merge": true, "needs review": true},
		ApprovedBy:         []string{"alice"},
		ChangesRequestedBy: []string{"carol"},
	}
	if !cfg.PullRequestRules[0].Conditions.Evaluate(st) {
		t.Fatalf("migrated list conditions should match:\n%s", converted)
	}
}

func TestConvertErrors(t *testing.T) {
	cases := []struct {
		name   string
		config string
		want   string
	}{
		{
			name:   "invalid yaml",
			config: "\t",
			want:   "parse legacy config",
		},
		{
			name: "unsupported action",
			config: `
pull_request_rules:
  - name: r
    conditions:
      - conflict
    actions:
      comment:
        message: hi
`,
			want: "field comment not found",
		},
		{
			name: "unsupported field",
			config: `
pull_request_rules:
  - name: r
    conditions:
      - foo=bar
    actions:
      label:
        toggle: [conflict]
`,
			want: "unsupported legacy field",
		},
		{
			name: "empty actions",
			config: `
pull_request_rules:
  - name: r
    conditions:
      - conflict
    actions: {}
`,
			want: "no supported actions",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Convert([]byte(tc.config)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}
