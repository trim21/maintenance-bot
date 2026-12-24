package rules

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func mustParseConditions(t *testing.T, y string) Condition {
	t.Helper()
	var items []any
	if err := yaml.Unmarshal([]byte(y), &items); err != nil {
		t.Fatalf("unmarshal conditions: %v", err)
	}
	cond, err := ParseConditionList(items)
	if err != nil {
		t.Fatalf("parse conditions: %v", err)
	}
	return cond
}

func testPRState() *PRState {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	return &PRState{
		Owner:              "owner",
		Repo:               "repo",
		Title:              "Fix [WIP] thing",
		BaseBranch:         "master",
		HeadBranch:         "renovate/lockfile-maintenance-foo",
		HeadRepo:           "owner/repo",
		Author:             "renovate[bot]",
		Labels:             map[string]bool{"ci:auto-merge": true, "dependencies": true},
		Draft:              false,
		CreatedAt:          now.Add(-25 * time.Hour),
		Now:                now,
		CommitsBehind:      0,
		ApprovedBy:         []string{"alice"},
		ChangesRequestedBy: nil,
		UnresolvedThreads:  0,
		Checks: map[string]CheckState{
			"lint":    CheckSuccess,
			"test":    CheckFailure,
			"pending": CheckPending,
			"skip":    CheckSkipped,
			"neutral": CheckNeutral,
		},
	}
}

func TestConditionEvaluation(t *testing.T) {
	tests := []struct {
		name       string
		conditions string
		state      func(*PRState)
		want       bool
	}{
		{name: "eq string", conditions: "- base == master", want: true},
		{name: "eq string quoted", conditions: `- base == "master"`, want: true},
		{name: "neq string", conditions: "- base != main", want: true},
		{name: "eq false", conditions: "- base == main", want: false},
		{name: "count eq", conditions: "- commits-behind == 0", want: true},
		{name: "count gte", conditions: "- approved-count >= 1", want: true},
		{name: "count gt false", conditions: "- approved-count > 1", want: false},
		{name: "count lt", conditions: "- changes-requested-count < 1", want: true},
		{name: "count lte", conditions: "- review-threads-unresolved <= 0", want: true},
		{name: "approved-by membership", conditions: `- 'contains(approved-by, "alice")'`, want: true},
		{name: "approved-by membership false", conditions: `- 'contains(approved-by, "bob")'`, want: false},
		{name: "approved-by not member", conditions: `- 'not(contains(approved-by, "bob"))'`, want: true},
		{name: "approved-by regex", conditions: `- 'matches(approved-by, "ali.*")'`, want: true},
		{name: "approved-by glob", conditions: `- 'glob(approved-by, "a*")'`, want: true},
		{name: "changes-requested-by empty not contains", conditions: `- 'not(contains(changes-requested-by, "alice"))'`, want: true},
		{name: "changes-requested-by empty contains", conditions: `- 'contains(changes-requested-by, "alice")'`, want: false},
		{name: "created at older than 24h", conditions: "- created-at < 24h ago", want: true},
		{name: "created at older than 24h gt false", conditions: "- created-at > 24h ago", want: false},
		{name: "created at duration colon", conditions: "- created-at > 48:00 ago", want: true},
		{name: "created at days", conditions: "- created-at < 1d ago", want: true},
		{name: "created at recent", conditions: "- created-at > 24h ago", state: func(s *PRState) { s.CreatedAt = s.Now.Add(-time.Hour) }, want: true},
		{name: "created at exact 24h equality", conditions: "- created-at == 24h ago", state: func(s *PRState) { s.CreatedAt = s.Now.Add(-24 * time.Hour) }, want: true},
		{name: "created at exact 24h gt false", conditions: "- created-at > 24h ago", state: func(s *PRState) { s.CreatedAt = s.Now.Add(-24 * time.Hour) }, want: false},
		{name: "created at exact 24h lte true", conditions: "- created-at <= 24h ago", state: func(s *PRState) { s.CreatedAt = s.Now.Add(-24 * time.Hour) }, want: true},
		{name: "head-repo eq", conditions: "- head-repo == owner/repo", want: true},
		{name: "head-repo glob", conditions: "- head-repo =* owner/*", want: true},
		{name: "head-repo regex", conditions: `- head-repo =~ owner/.*`, want: true},
		{name: "head-repo eq false", conditions: "- head-repo == fork/repo", want: false},
		{name: "fork head still matches", conditions: "- head =* renovate/lockfile-maintenance-*", state: func(s *PRState) { s.HeadRepo = "fork/repo" }, want: true},
		{name: "fork head-repo explicit", conditions: "- head-repo == fork/repo", state: func(s *PRState) { s.HeadRepo = "fork/repo" }, want: true},
		{name: "fork head-repo negated", conditions: "- head-repo != owner/repo", state: func(s *PRState) { s.HeadRepo = "fork/repo" }, want: true},
		{name: "head glob", conditions: "- head =* renovate/lockfile-maintenance-*", want: true},
		{name: "head glob anywhere", conditions: "- head =* *lockfile*", want: true},
		{name: "head glob question", conditions: "- head =* renovate/lockfile-maintenance-???", want: true},
		{name: "head glob question false", conditions: "- head =* renovate/lockfile-maintenance-????", want: false},
		{name: "head negated glob", conditions: `- 'not(head =* renovate/*)'`, want: false},
		{name: "head regex full match false", conditions: `- head =~ renovate/lockfile-maintenance-.*`, want: true},
		{name: "regex is full match", conditions: "- title =~ foo", want: false},
		{name: "regex substring", conditions: `- title =~ "(?i).*\\[wip\\].*"`, want: true},
		{name: "regex negated", conditions: `- 'not(title =~ "(?i).*\\[wip\\].*")'`, want: false},
		{name: "title regex negated true", conditions: `- 'not(title =~ foo)'`, want: true},
		{name: "functional and", conditions: `- 'and(["base == master", "contains(labels, ci:auto-merge)"])'`, want: true},
		{name: "functional or", conditions: `- 'or(["base == main", "contains(labels, ci:auto-merge)"])'`, want: true},
		{name: "functional not", conditions: `- 'not(conflict)'`, want: true},
		{name: "functional not quoted leaf", conditions: `- 'not("draft")'`, want: true},
		{name: "functional nested not and", conditions: `- 'not(and(["base == master", "contains(labels, ci:auto-merge)"]))'`, want: false},
		{name: "functional nested or with not", conditions: `- 'or([not(conflict), "base == main"])'`, want: true},
		{name: "functional unquoted args", conditions: `- 'and(base == master, contains(labels, "ci:auto-merge"))'`, want: true},
		{name: "functional quoted comma", conditions: `- 'or(["title == foo,bar", "contains(labels, ci:auto-merge)"])'`, want: true},
		{name: "labels contains", conditions: `- 'contains(labels, "ci:auto-merge")'`, want: true},
		{name: "labels contains unquoted", conditions: `- 'contains(labels, ci:auto-merge)'`, want: true},
		{name: "labels contains false", conditions: `- 'contains(labels, missing)'`, want: false},
		{name: "labels not contains", conditions: `- 'not(contains(labels, "ci:manual-merge"))'`, want: true},
		{name: "labels glob", conditions: `- 'glob(labels, "ci:*")'`, want: true},
		{name: "labels regex", conditions: `- 'matches(labels, "ci:.*")'`, want: true},
		{name: "labels quoted comma", conditions: `- 'contains(labels, "ci:auto-merge, extra")'`, want: false},
		{name: "check success", conditions: "- check[lint] == success", want: true},
		{name: "check success false", conditions: "- check[test] == success", want: false},
		{name: "check failure", conditions: "- check[test] == failure", want: true},
		{name: "check failure neq", conditions: "- check[lint] != failure", want: true},
		{name: "check neutral", conditions: "- check[neutral] == neutral", want: true},
		{name: "check skipped", conditions: "- check[skip] == skipped", want: true},
		{name: "check pending", conditions: "- check[pending] == pending", want: true},
		{name: "check missing status", conditions: "- check[missing] == missing", want: true},
		{name: "check missing success false", conditions: "- check[missing] == success", want: false},
		{name: "conflict false", conditions: "- conflict", want: false},
		{name: "negative conflict", conditions: "- not conflict", want: true},
		{name: "conflict true", conditions: "- conflict", state: func(s *PRState) { s.Conflict = true }, want: true},
		{name: "draft", conditions: "- draft", state: func(s *PRState) { s.Draft = true }, want: true},
		{name: "merged", conditions: "- merged", state: func(s *PRState) { s.Merged = true }, want: true},
		{name: "closed", conditions: "- closed", state: func(s *PRState) { s.Closed = true }, want: true},
		{name: "not yaml map", conditions: "- not: conflict", want: true},
		{name: "author", conditions: "- author == renovate[bot]", want: true},
		{name: "author regex", conditions: `- author =~ ".*\\[bot\\]"`, want: true},
		{
			name: "or condition",
			conditions: `- or:
    - approved-count >= 2
    - 'contains(labels, "ci:auto-merge")'`,
			want: true,
		},
		{
			name: "or false",
			conditions: `- or:
    - approved-count >= 2
    - 'contains(labels, missing)'`,
			want: false,
		},
		{
			name: "nested and under not older lockfile",
			conditions: `- not:
    and:
      - "head =* renovate/lockfile-maintenance-*"
      - created-at > 24h ago`,
			want: true,
		},
		{
			name: "nested and under not recent lockfile",
			conditions: `- not:
    and:
      - "head =* renovate/lockfile-maintenance-*"
      - created-at > 24h ago`,
			state: func(s *PRState) { s.CreatedAt = s.Now.Add(-time.Hour) },
			want:  false,
		},
		{
			name: "implicit and",
			conditions: `- base == master
- 'contains(labels, "ci:auto-merge")'`,
			want: true,
		},
		{
			name:       "not condition false",
			conditions: "- title =~ foo",
			want:       false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := testPRState()
			if tc.state != nil {
				tc.state(st)
			}
			cond := mustParseConditions(t, tc.conditions)
			if got := cond.Evaluate(st); got != tc.want {
				t.Fatalf("Evaluate() = %v, want %v (condition: %s)", got, tc.want, cond.String())
			}
			_ = cond.String()
		})
	}
}

func TestCheckSuccessAnySameName(t *testing.T) {
	st := &PRState{
		AllChecks: map[string][]CheckState{
			"test":     {CheckFailure, CheckSuccess},
			"onlyfail": {CheckFailure},
		},
	}
	cond := mustParseConditions(t, "- check[test] == success\n- check[test] == failure")
	if !cond.Evaluate(st) {
		t.Fatalf("check[test] == success should be true when any same-name check succeeded")
	}
	if !mustParseConditions(t, "- check[test] == failure").Evaluate(st) {
		t.Fatalf("check[test] == failure should be true when any same-name check failed")
	}
	if mustParseConditions(t, "- check[onlyfail] == success").Evaluate(st) {
		t.Fatalf("check[onlyfail] == success should be false for only failing check")
	}
	if mustParseConditions(t, "- check[missing-anyway] == success").Evaluate(st) {
		t.Fatalf("check[missing-anyway] == success should be false for missing check")
	}
	if !mustParseConditions(t, "- check[missing-anyway] == missing").Evaluate(st) {
		t.Fatalf("missing check should match missing state")
	}
	legacy := &PRState{Checks: map[string]CheckState{"test": CheckSuccess}}
	if !mustParseConditions(t, "- check[test] == success").Evaluate(legacy) {
		t.Fatalf("legacy single check state should still work")
	}
	quoted := &PRState{AllChecks: map[string][]CheckState{"build (linux)": {CheckSuccess}}}
	if !mustParseConditions(t, `- check["build (linux)"] == success`).Evaluate(quoted) {
		t.Fatalf("quoted check name should work")
	}
}

func TestConditionWithZeroNowAndNilChecks(t *testing.T) {
	st := &PRState{}
	cond := mustParseConditions(t, "- check[lint] == success\n- conflict")
	if cond.Evaluate(st) {
		t.Fatal("expected false with zero state")
	}
	if got := st.checkState("anything"); got != CheckMissing {
		t.Fatalf("checkState = %q, want missing", got)
	}
}

func TestConditionParseErrors(t *testing.T) {
	cases := []string{
		"- base=master",
		"- head*=renovate/*",
		"- head !* renovate/*",
		"- title !~ foo",
		"- not()",
		"- and()",
		"- not(conflict",
		"- 'and([\"base == master\"]) trailing'",
		"- -conflict",
		"- approved-count =~ 1",
		"- created-at > 24h",
		"- created-at > hh ago",
		"- created-at =~ 24h ago",
		"- approved-count >= abc",
		"- '#approved-reviews-by >= 1'",
		"- approved-by >= 1",
		"- label == ci:auto-merge",
		"- approved-by == alice",
		"- changes-requested-by != bob",
		"- 'contains(label, \"ci:auto-merge\")'",
		"- contains(labels)",
		"- 'contains(labels, \"a\", \"b\")'",
		"- 'contains(labels, \"\")'",
		"- 'contains(labels, \"x\") trailing'",
		"- 'matches(labels, \"[\")'",
		"- unknown == 1",
		"- base =~ [",
		"- ''",
		"- not:",
		"- foo: bar",
	}
	for _, raw := range cases {
		t.Run(raw, func(t *testing.T) {
			var items []any
			if err := yaml.Unmarshal([]byte(raw), &items); err != nil {
				// Not valid YAML list as a condition; raw string is still tested below.
				if _, err := ParseConditionList([]any{raw}); err == nil {
					t.Fatalf("expected error for %q", raw)
				}
				return
			}
			if _, err := ParseConditionList(items); err == nil {
				t.Fatalf("expected error for %q", raw)
			}
		})
	}
}

func TestParseConditionRawEdgeCases(t *testing.T) {
	if _, err := ParseConditionList([]any{123}); err == nil {
		t.Fatal("expected error for unsupported type")
	}
	if _, err := ParseConditionList([]any{map[string]any{}}); err == nil {
		t.Fatal("expected error for empty map")
	}
	if _, err := ParseConditionList([]any{map[string]any{"or": 123}}); err == nil {
		t.Fatal("expected error for invalid or value")
	}
	if _, err := ParseConditionList([]any{map[string]any{"xor": []any{"conflict"}}}); err == nil {
		t.Fatal("expected error for unknown combinator")
	}
	// A map with multiple keys is treated as an implicit and.
	cond, err := ParseConditionList([]any{map[string]any{
		"or":  []any{"base == master", `contains(labels, "ci:auto-merge")`},
		"not": "base == main",
	}})
	if err != nil {
		t.Fatalf("multi-key map: %v", err)
	}
	if !cond.Evaluate(testPRState()) {
		t.Fatal("multi-key map should be true")
	}

	// Single item list and empty list.
	if c, err := ParseConditionList([]any{"conflict"}); err != nil || c == nil {
		t.Fatalf("single condition: %v", err)
	}
	if c, err := ParseConditionList(nil); err != nil || c == nil {
		t.Fatalf("empty condition list: %v", err)
	}
}

func TestConditionDepthLimit(t *testing.T) {
	var inner any = "conflict"
	for i := 0; i <= maxConditionDepth+1; i++ {
		inner = map[string]any{"not": inner}
	}
	if _, err := ParseConditionList([]any{inner}); err == nil {
		t.Fatal("expected depth error")
	}
	var nestedList any = "conflict"
	for i := 0; i <= maxConditionDepth+1; i++ {
		nestedList = []any{nestedList}
	}
	if _, err := ParseConditionList([]any{nestedList}); err == nil {
		t.Fatal("expected depth error for nested lists")
	}
	for _, bad := range []string{"- check[lint] == bogus", "- check[lint] > success", "- check-success == lint"} {
		if _, err := ParseConditionList([]any{bad}); err == nil {
			t.Fatalf("expected parse error for %q", bad)
		}
	}
}

func TestCollectCheckNames(t *testing.T) {
	cond := mustParseConditions(t, `- or:
    - check[lint] == success
    - and:
        - check[test] == failure
        - not: check[skip] == skipped
- check[lint] == success`)
	names := CollectCheckNames(cond)
	if len(names) != 3 {
		t.Fatalf("got %v, want 3 unique check names", names)
	}
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	for _, want := range []string{"lint", "test", "skip"} {
		if !set[want] {
			t.Fatalf("missing check %q in %v", want, names)
		}
	}
}

func TestDurationParsing(t *testing.T) {
	cases := map[string]time.Duration{
		"1h":       time.Hour,
		"24h":      24 * time.Hour,
		"1d":       24 * time.Hour,
		"30m":      30 * time.Minute,
		"30s":      30 * time.Second,
		"48:00":    48 * time.Hour,
		"1:02:03":  time.Hour + 2*time.Minute + 3*time.Second,
		"1d2h3m4s": 24*time.Hour + 2*time.Hour + 3*time.Minute + 4*time.Second,
	}
	for raw, want := range cases {
		got, err := parseAgeDuration(raw)
		if err != nil {
			t.Fatalf("parseAgeDuration(%q): %v", raw, err)
		}
		if got != want {
			t.Fatalf("parseAgeDuration(%q) = %v, want %v", raw, got, want)
		}
	}
	for _, raw := range []string{"", "abc", "1x", "1:2:3:4", "1:", "1::", "1:aa"} {
		if _, err := parseAgeDuration(raw); err == nil {
			t.Fatalf("expected error for duration %q", raw)
		}
	}
}

func TestConditionStringFormatting(t *testing.T) {
	cond := mustParseConditions(t, `- base == master
- or:
    - approved-count >= 1
    - not: draft`)
	want := `and(["base == master", or(["approved-count >= 1", not("draft")])])`
	if got := cond.String(); got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
	roundTrip := mustParseConditions(t, "- '"+cond.String()+"'")
	if got := roundTrip.String(); got != want {
		t.Fatalf("round-trip String() = %q, want %q", got, want)
	}
	lockfile := mustParseConditions(t, `- 'not(and(["head =* renovate/lockfile-maintenance-*", "created-at > 24h ago"]))'`)
	lockfileWant := `not(and(["head =* renovate/lockfile-maintenance-*", "created-at > 24h ago"]))`
	if got := lockfile.String(); got != lockfileWant {
		t.Fatalf("lockfile String() = %q, want %q", got, lockfileWant)
	}
	membership := mustParseConditions(t, `- 'or([contains(labels, "ci:auto-merge"), matches(approved-by, "ali.*"), glob(changes-requested-by, "bo*")])'`)
	membershipWant := `or([contains(labels, "ci:auto-merge"), matches(approved-by, "ali.*"), glob(changes-requested-by, "bo*")])`
	if got := membership.String(); got != membershipWant {
		t.Fatalf("membership String() = %q, want %q", got, membershipWant)
	}
	membershipRoundTrip := mustParseConditions(t, "- '"+membership.String()+"'")
	if got := membershipRoundTrip.String(); got != membershipWant {
		t.Fatalf("membership round-trip String() = %q, want %q", got, membershipWant)
	}
}
