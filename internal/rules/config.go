package rules

import (
	"bytes"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	MaxConfigBytes       = 64 << 10
	MaxRules             = 200
	MaxConditionsPerRule = 100
)

type MergeQueueConfig struct {
	MaxParallelChecks int    `yaml:"max_parallel_checks"`
	QueuedLabel       string `yaml:"queued_label"`
	DequeuedLabel     string `yaml:"dequeued_label"`
}

type QueueRule struct {
	Name         string `yaml:"name"`
	UpdateMethod string `yaml:"update_method"`
	MergeMethod  string `yaml:"merge_method"`
}

func (q QueueRule) EffectiveUpdateMethod() string {
	if q.UpdateMethod == "" {
		return "merge"
	}
	return q.UpdateMethod
}

func (q QueueRule) EffectiveMergeMethod() string {
	if q.MergeMethod == "" {
		return "merge"
	}
	return q.MergeMethod
}

type LabelAction struct {
	Add       []string `yaml:"add"`
	Remove    []string `yaml:"remove"`
	Toggle    []string `yaml:"toggle"`
	RemoveAll bool     `yaml:"remove_all"`
}

type MergeAction struct {
	Method string `yaml:"method"`
}

type QueueAction struct {
	Name string `yaml:"name"`
}

type BackportAction struct {
	Branches []string `yaml:"branches"`
}

type Actions struct {
	Label    *LabelAction    `yaml:"label"`
	Merge    *MergeAction    `yaml:"merge"`
	Queue    *QueueAction    `yaml:"queue"`
	Backport *BackportAction `yaml:"backport"`
}

type PullRequestRule struct {
	Name       string
	Conditions Condition
	Actions    Actions
}

type Config struct {
	MergeQueue       MergeQueueConfig
	QueueRules       []QueueRule
	PullRequestRules []PullRequestRule

	needsReviewThreads bool
}

func (c *Config) NeedsReviewThreads() bool {
	return c.needsReviewThreads
}

func (c *Config) QueueRule(name string) (QueueRule, bool) {
	for _, q := range c.QueueRules {
		if q.Name == name {
			return q, true
		}
	}
	return QueueRule{}, false
}

type rawConfig struct {
	MergeQueue       MergeQueueConfig `yaml:"merge_queue"`
	QueueRules       []QueueRule      `yaml:"queue_rules"`
	PullRequestRules []rawRule        `yaml:"pull_request_rules"`
}

type rawRule struct {
	Name       string  `yaml:"name"`
	Conditions []any   `yaml:"conditions"`
	Actions    Actions `yaml:"actions"`
}

func ParseConfig(data []byte) (*Config, error) {
	if len(data) > MaxConfigBytes {
		return nil, fmt.Errorf("config is too large: %d bytes (max %d)", len(data), MaxConfigBytes)
	}

	var raw rawConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("parse maintenance-bot config: %w", err)
	}
	if len(raw.PullRequestRules) > MaxRules {
		return nil, fmt.Errorf("too many pull_request_rules: %d (max %d)", len(raw.PullRequestRules), MaxRules)
	}

	cfg := &Config{
		MergeQueue: raw.MergeQueue,
		QueueRules: raw.QueueRules,
	}
	if cfg.MergeQueue.MaxParallelChecks > 1 {
		return nil, fmt.Errorf("merge_queue.max_parallel_checks > 1 is not supported")
	}
	seenQueues := make(map[string]struct{}, len(raw.QueueRules))
	for i, q := range raw.QueueRules {
		if q.Name == "" {
			return nil, fmt.Errorf("queue_rules[%d]: missing name", i)
		}
		if _, ok := seenQueues[q.Name]; ok {
			return nil, fmt.Errorf("queue_rules[%d]: duplicate queue %q", i, q.Name)
		}
		seenQueues[q.Name] = struct{}{}
		switch strings.ToLower(q.EffectiveUpdateMethod()) {
		case "merge":
		default:
			return nil, fmt.Errorf("queue_rules[%d]: unsupported update_method %q", i, q.UpdateMethod)
		}
		switch strings.ToLower(q.EffectiveMergeMethod()) {
		case "merge", "squash", "rebase":
		default:
			return nil, fmt.Errorf("queue_rules[%d]: unsupported merge_method %q", i, q.MergeMethod)
		}
	}

	for i, rr := range raw.PullRequestRules {
		if len(rr.Conditions) > MaxConditionsPerRule {
			return nil, fmt.Errorf("pull_request_rules[%d] %q: too many conditions: %d (max %d)", i, rr.Name, len(rr.Conditions), MaxConditionsPerRule)
		}
		cond, err := ParseConditionList(rr.Conditions)
		if err != nil {
			return nil, fmt.Errorf("pull_request_rules[%d] %q: %w", i, rr.Name, err)
		}
		rule := PullRequestRule{
			Name:       rr.Name,
			Conditions: cond,
			Actions:    rr.Actions,
		}
		if rule.Actions.Queue != nil {
			if rule.Actions.Queue.Name == "" {
				return nil, fmt.Errorf("pull_request_rules[%d] %q: queue action requires a name", i, rr.Name)
			}
			if _, ok := seenQueues[rule.Actions.Queue.Name]; !ok {
				return nil, fmt.Errorf("pull_request_rules[%d] %q: unknown queue %q", i, rr.Name, rule.Actions.Queue.Name)
			}
		}
		if rule.Actions.Merge != nil {
			if rule.Actions.Merge.Method == "" {
				rule.Actions.Merge.Method = "merge"
			}
			switch rule.Actions.Merge.Method {
			case "merge", "squash", "rebase":
			default:
				return nil, fmt.Errorf("pull_request_rules[%d] %q: unsupported merge method %q", i, rr.Name, rule.Actions.Merge.Method)
			}
		}
		if usesReviewThreads(cond) {
			cfg.needsReviewThreads = true
		}
		cfg.PullRequestRules = append(cfg.PullRequestRules, rule)
	}
	return cfg, nil
}
