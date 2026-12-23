package migrate

import (
	"bytes"
	"strings"
	"testing"

	"github.com/trim21/maintenance-bot/internal/rules"
)

const deprecatedConditionConfig = `# keep this comment
merge_queue:
  max_parallel_checks: 1

pull_request_rules:
  - name: legacy list conditions
    conditions:
      - label == ci:auto-merge # inline comment
      - 'label != waiting-approval'
      - "label =~ ci:.*"
      - label =* ci:*
      - approved-by == alice
      - changes-requested-by != bob
      - approved-by =~ ali.*
      - changes-requested-by =* bo*
      - or:
          - label == needs-review
          - and:
              - label != archived
              - base == master
      - &shared label == shared
      - not: *shared
    actions:
      merge:
        method: squash
`

func TestMigrateDeprecatedConditionsPreservesYAML(t *testing.T) {
	migrated, changed, err := MigrateDeprecated([]byte(deprecatedConditionConfig))
	if err != nil {
		t.Fatalf("MigrateDeprecated: %v", err)
	}
	if !changed {
		t.Fatal("expected config to change")
	}
	text := string(migrated)
	for _, want := range []string{
		"# keep this comment",
		`      - contains(labels, "ci:auto-merge") # inline comment`,
		`'not(contains(labels, "waiting-approval"))'`,
		`"matches(labels, \"ci:.*\")"`,
		`glob(labels, "ci:*")`,
		`contains(approved-by, "alice")`,
		`not(contains(changes-requested-by, "bob"))`,
		`matches(approved-by, "ali.*")`,
		`glob(changes-requested-by, "bo*")`,
		`      - or:`,
		`          - and:`,
		`contains(labels, "needs-review")`,
		`not(contains(labels, "archived"))`,
		`&shared contains(labels, "shared")`,
		`not: *shared`,
		"      - base == master",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("migrated config missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "label ==") || strings.Contains(text, "label !=") ||
		strings.Contains(text, "label =~") || strings.Contains(text, "label =*") ||
		strings.Contains(text, "approved-by ==") || strings.Contains(text, "changes-requested-by !=") {
		t.Fatalf("migrated config still contains deprecated syntax:\n%s", text)
	}
	if _, err := rules.ParseConfig(migrated); err != nil {
		t.Fatalf("migrated config invalid: %v\n%s", err, migrated)
	}

	again, changed, err := MigrateDeprecated(migrated)
	if err != nil {
		t.Fatalf("second MigrateDeprecated: %v", err)
	}
	if changed {
		t.Fatal("second migration should be a no-op")
	}
	if !bytes.Equal(again, migrated) {
		t.Fatalf("second migration changed content:\n%s", again)
	}
}

func TestMigrateDeprecatedQuotedConditions(t *testing.T) {
	config := `pull_request_rules:
  - name: quoted
    conditions:
      - 'label == needs review'
      - "label != blocked"
      - 'label =~ "ci:(build|test).*"'
    actions:
      label:
        add: [ci:auto-merge]
`
	migrated, changed, err := MigrateDeprecated([]byte(config))
	if err != nil {
		t.Fatalf("MigrateDeprecated: %v", err)
	}
	if !changed {
		t.Fatal("expected config to change")
	}
	if _, err := rules.ParseConfig(migrated); err != nil {
		t.Fatalf("migrated config invalid: %v\n%s", err, migrated)
	}
}

func TestMigrateDeprecatedSkipsLogicalConditionStrings(t *testing.T) {
	config := `pull_request_rules:
  - name: logical
    conditions:
      - 'not(label == skip)'
      - 'and(["label == a", "base == master"])'
      - base !~ tmp/.*
    actions:
      label:
        add: [ci:auto-merge]
`
	migrated, changed, err := MigrateDeprecated([]byte(config))
	if err != nil {
		t.Fatalf("MigrateDeprecated: %v", err)
	}
	if changed {
		t.Fatalf("logical conditions should not be migrated:\n%s", migrated)
	}
	if string(migrated) != config {
		t.Fatalf("skipped migration changed content:\n%s", migrated)
	}
}

func TestMigrateDeprecatedSkipsConfigWithPartiallyUnmigratableCondition(t *testing.T) {
	config := `pull_request_rules:
  - name: mixed
    conditions:
      - label == ci:auto-merge
      - 'and(["label == a", "base == master"])'
    actions:
      label:
        add: [ci:auto-merge]
`
	if _, _, err := MigrateDeprecated([]byte(config)); err == nil {
		t.Fatal("expected validation error for unmigratable logical condition")
	}
}

func TestMigrateDeprecatedNoOpConfig(t *testing.T) {
	config := `pull_request_rules:
  - name: current
    conditions:
      - 'contains(labels, "ci:auto-merge")'
      - "not(contains(approved-by, \"alice\"))"
      - base == master
    actions:
      label:
        add: [ci:auto-merge]
`
	migrated, changed, err := MigrateDeprecated([]byte(config))
	if err != nil {
		t.Fatalf("MigrateDeprecated: %v", err)
	}
	if changed {
		t.Fatal("expected no change")
	}
	if string(migrated) != config {
		t.Fatalf("no-op migration changed content:\n%s", migrated)
	}
}

func TestMigrateDeprecatedRejectsInvalidConfig(t *testing.T) {
	if _, _, err := MigrateDeprecated([]byte("pull_request_rules: [")); err == nil {
		t.Fatal("expected YAML parse error")
	}
	invalid := `pull_request_rules:
  - name: bad
    conditions:
      - label == ci:auto-merge
      - unknown == value
    actions:
      label:
        add: [ci:auto-merge]
`
	if _, _, err := MigrateDeprecated([]byte(invalid)); err == nil {
		t.Fatal("expected migrated config validation error")
	}
}
