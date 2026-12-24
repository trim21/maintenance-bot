package bot

import (
	"context"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v94/github"

	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

func parseQueueTestConfig(t *testing.T, content string) *rules.Config {
	t.Helper()
	cfg, err := rules.ParseConfig([]byte(content))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	return cfg
}

func queueHeads(queues ...string) map[string]queueHeadRef {
	heads := make(map[string]queueHeadRef, len(queues))
	for _, queue := range queues {
		heads[queue] = queueHeadRef{pr: 1}
	}
	return heads
}

func TestQueueTriggerDecisions(t *testing.T) {
	cfg := parseQueueTestConfig(t, `
queue_rules:
  - name: default
pull_request_rules:
  - name: automatic merge
    conditions:
      - base == master
      - check[lint] == success
    actions:
      queue:
        name: default
`)
	repoName := "o/r"
	state := &rules.PRState{HeadSHA: "sha1", BaseBranch: "master"}
	requirements := branchRequirements{RequiredStatusChecks: []string{"ci"}}
	heads := queueHeads("default")

	newTrigger := func(target queueEventTarget) *queueTriggerState {
		return &queueTriggerState{
			targets:     []queueEventTarget{target},
			beforeHeads: heads,
			afterHeads:  heads,
		}
	}
	queues := func(engine *Engine, trigger *queueTriggerState) []string {
		return engine.queuesToProcess(cfg, repoName, buildQueueDecisions(trigger))
	}
	recordWaitingPlan := func(engine *Engine, c *rules.Config, st *rules.PRState) {
		engine.recordQueueHeadPlan(repoName, "default", c, 1, st, requirements, true)
		engine.markQueueHeadWaitingChecks(repoName, "default", 1, st.HeadSHA)
	}

	engine := NewEngine(nil, nil, ".github/maintenance-bot.yaml")
	recordWaitingPlan(engine, cfg, state)

	for _, checkName := range []string{"lint", "ci"} {
		got := queues(engine, newTrigger(queueEventTarget{PR: 1, CheckOnly: true, CheckNames: []string{checkName}, HeadSHA: "sha1"}))
		if len(got) != 1 || got[0] != "default" {
			t.Fatalf("required check %q queues = %v, want [default]", checkName, got)
		}
	}
	if got := queues(engine, newTrigger(queueEventTarget{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "sha1"})); len(got) != 0 {
		t.Fatalf("irrelevant check queues = %v, want none", got)
	}
	if got := queues(engine, newTrigger(queueEventTarget{PR: 2, CheckOnly: true, CheckNames: []string{"lint"}, HeadSHA: "sha1"})); len(got) != 0 {
		t.Fatalf("non-head PR queues = %v, want none", got)
	}
	if got := queues(engine, newTrigger(queueEventTarget{PR: 1, CheckNames: []string{"docs"}, HeadSHA: "sha1"})); len(got) != 1 || got[0] != "default" {
		t.Fatalf("non-check event queues = %v, want [default]", got)
	}
	if got := queues(engine, newTrigger(queueEventTarget{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "other"})); len(got) != 1 || got[0] != "default" {
		t.Fatalf("different head SHA queues = %v, want [default]", got)
	}

	engine = NewEngine(nil, nil, ".github/maintenance-bot.yaml")
	recordWaitingPlan(engine, cfg, state)
	engine.recordQueueHeadPlan(repoName, "default", cfg, 1, state, requirements, true)
	if got := queues(engine, newTrigger(queueEventTarget{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "sha1"})); len(got) != 1 || got[0] != "default" {
		t.Fatalf("head not waiting on checks queues = %v, want [default]", got)
	}

	engine = NewEngine(nil, nil, ".github/maintenance-bot.yaml")
	recordWaitingPlan(engine, cfg, state)
	engine.queuePlanMu.Lock()
	plan := engine.queuePlans[queuePlanKey{repo: repoName, queue: "default"}]
	plan.updatedAt = time.Now().Add(-queueHeadPlanTTL - time.Second)
	engine.queuePlans[queuePlanKey{repo: repoName, queue: "default"}] = plan
	engine.queuePlanMu.Unlock()
	if got := queues(engine, newTrigger(queueEventTarget{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "sha1"})); len(got) != 1 || got[0] != "default" {
		t.Fatalf("stale plan queues = %v, want [default]", got)
	}

	otherCfg := parseQueueTestConfig(t, `
queue_rules:
  - name: default
pull_request_rules:
  - name: automatic merge
    conditions:
      - base == master
      - check[lint] == success
    actions:
      queue:
        name: default
`)
	engine = NewEngine(nil, nil, ".github/maintenance-bot.yaml")
	recordWaitingPlan(engine, cfg, state)
	if got := engine.queuesToProcess(otherCfg, repoName, buildQueueDecisions(newTrigger(queueEventTarget{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "sha1"}))); len(got) != 1 || got[0] != "default" {
		t.Fatalf("changed config queues = %v, want [default]", got)
	}

	engine = NewEngine(nil, nil, ".github/maintenance-bot.yaml")
	if got := queues(engine, newTrigger(queueEventTarget{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "sha1"})); len(got) != 1 || got[0] != "default" {
		t.Fatalf("missing plan queues = %v, want [default]", got)
	}
	recordWaitingPlan(engine, cfg, state)
	engine.recordQueueHeadPlan(repoName, "default", cfg, 1, state, requirements, false)
	if got := queues(engine, newTrigger(queueEventTarget{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "sha1"})); len(got) != 1 || got[0] != "default" {
		t.Fatalf("unknown requirements queues = %v, want [default]", got)
	}

	newHead := &queueTriggerState{
		targets:     []queueEventTarget{{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "sha1"}},
		beforeHeads: map[string]queueHeadRef{},
		afterHeads:  heads,
	}
	engine = NewEngine(nil, nil, ".github/maintenance-bot.yaml")
	recordWaitingPlan(engine, cfg, state)
	if got := queues(engine, newHead); len(got) != 1 || got[0] != "default" {
		t.Fatalf("new head queues = %v, want [default]", got)
	}
	removedHead := &queueTriggerState{
		targets:     []queueEventTarget{{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "sha1"}},
		beforeHeads: heads,
		afterHeads:  map[string]queueHeadRef{},
	}
	if got := queues(engine, removedHead); len(got) != 1 || got[0] != "default" {
		t.Fatalf("removed head queues = %v, want [default]", got)
	}

	nextHeads := map[string]queueHeadRef{"default": {pr: 2}}
	changedHead := &queueTriggerState{
		targets: []queueEventTarget{
			{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "sha1"},
			{PR: 2, CheckOnly: true, CheckNames: []string{"lint"}, HeadSHA: "sha2"},
		},
		beforeHeads: heads,
		afterHeads:  nextHeads,
	}
	engine = NewEngine(nil, nil, ".github/maintenance-bot.yaml")
	recordWaitingPlan(engine, cfg, state)
	if got := queues(engine, changedHead); len(got) != 1 || got[0] != "default" {
		t.Fatalf("changed head queues = %v, want [default]", got)
	}
}

func TestQueueTriggerFiltersEachQueueByItsRules(t *testing.T) {
	cfg := parseQueueTestConfig(t, `
queue_rules:
  - name: default
  - name: second
pull_request_rules:
  - name: default rule
    conditions:
      - check[lint] == success
    actions:
      queue:
        name: default
  - name: second rule
    conditions:
      - check[docs] == success
    actions:
      queue:
        name: second
`)
	repoName := "o/r"
	state := &rules.PRState{HeadSHA: "sha1", BaseBranch: "master"}
	engine := NewEngine(nil, nil, ".github/maintenance-bot.yaml")
	for _, queue := range []string{"default", "second"} {
		engine.recordQueueHeadPlan(repoName, queue, cfg, 1, state, branchRequirements{}, true)
		engine.markQueueHeadWaitingChecks(repoName, queue, 1, state.HeadSHA)
	}
	heads := queueHeads("default", "second")
	trigger := &queueTriggerState{
		targets:     []queueEventTarget{{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "sha1"}},
		beforeHeads: heads,
		afterHeads:  heads,
	}
	got := engine.queuesToProcess(cfg, repoName, buildQueueDecisions(trigger))
	if len(got) != 1 || got[0] != "second" {
		t.Fatalf("queues = %v, want [second]", got)
	}
}

func TestProcessQueueRecordsWaitingCheckPlan(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := parseQueueTestConfig(t, `
queue_rules:
  - name: default
pull_request_rules:
  - name: automatic merge
    conditions:
      - base == master
      - check[lint] == success
    actions:
      queue:
        name: default
`)
	if _, err := st.Enqueue(ctx, "o/r", "default", 1, time.Now(), "old-sha"); err != nil {
		t.Fatal(err)
	}
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1":
			return jsonHTTPResponse(req, http.StatusOK, `{"number":1,"state":"open","title":"Update","head":{"sha":"old-sha","ref":"feature","repo":{"full_name":"o/r"}},"base":{"sha":"base-sha","ref":"master"},"user":{"login":"alice"},"mergeable":true,"mergeable_state":"clean"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/branches/master":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"master","commit":{"sha":"base-sha"}}`), nil
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/r/compare/"):
			return jsonHTTPResponse(req, http.StatusOK, `{"behind_by":0}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1/reviews":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1/files":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/r/commits/") && strings.HasSuffix(req.URL.Path, "/check-runs"):
			return jsonHTTPResponse(req, http.StatusOK, `{"total_count":0,"check_runs":[]}`), nil
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/statuses"):
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r":
			return jsonHTTPResponse(req, http.StatusOK, `{"allow_merge_commit":true}`), nil
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/r/rules/branches/"):
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/check-runs":
			return jsonHTTPResponse(req, http.StatusCreated, `{"id":77,"name":"Merge Queue","status":"completed","conclusion":"neutral"}`), nil
		case req.Method == http.MethodPatch && strings.HasPrefix(req.URL.Path, "/repos/o/r/check-runs/"):
			return jsonHTTPResponse(req, http.StatusOK, `{"id":77,"name":"Merge Queue","status":"completed","conclusion":"neutral"}`), nil
		default:
			t.Logf("unexpected request %s %s?%s", req.Method, req.URL.Path, req.URL.RawQuery)
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	repo := &store.Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "master"}
	cp := &clientPair{rest: rest}
	if err := engine.processQueue(ctx, repo, cp, cfg, "default"); err != nil {
		t.Fatalf("processQueue: %v", err)
	}
	plan, ok := engine.getQueueHeadPlan("o/r", "default")
	if !ok {
		t.Fatal("queue head plan not recorded")
	}
	if plan.pr != 1 || plan.headSHA != "old-sha" || !plan.waitingOnChecks {
		t.Fatalf("plan = %+v", plan)
	}
	if _, ok := plan.requiredChecks["lint"]; !ok {
		t.Fatalf("required checks = %v, want lint", plan.requiredChecks)
	}
	heads := queueHeads("default")
	trigger := &queueTriggerState{
		targets:     []queueEventTarget{{PR: 1, CheckOnly: true, CheckNames: []string{"docs"}, HeadSHA: "old-sha"}},
		beforeHeads: heads,
		afterHeads:  heads,
	}
	if got := engine.queuesToProcess(cfg, "o/r", buildQueueDecisions(trigger)); len(got) != 0 {
		t.Fatalf("irrelevant check queues = %v, want none", got)
	}
	trigger.targets[0].CheckNames = []string{"lint"}
	if got := engine.queuesToProcess(cfg, "o/r", buildQueueDecisions(trigger)); len(got) != 1 || got[0] != "default" {
		t.Fatalf("required check queues = %v, want [default]", got)
	}
}

func TestRescanSkipsUnrelatedQueueHeadChecks(t *testing.T) {
	ctx := context.Background()
	repo := store.Repo{
		FullName:         "o/r",
		Owner:            "o",
		Name:             "r",
		DefaultBranch:    "master",
		DefaultBranchSHA: "base-sha",
	}
	pullRequests := 0
	checkRunID := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1":
			pullRequests++
			return jsonHTTPResponse(req, http.StatusOK, `{"number":1,"state":"open","title":"Update","head":{"sha":"old-sha","ref":"feature","repo":{"full_name":"o/r"}},"base":{"sha":"base-sha","ref":"master"},"user":{"login":"alice"},"mergeable":true,"mergeable_state":"clean"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/branches/master":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"master","commit":{"sha":"base-sha"}}`), nil
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/r/compare/"):
			return jsonHTTPResponse(req, http.StatusOK, `{"behind_by":0}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1/reviews":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1/files":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/r/commits/") && strings.HasSuffix(req.URL.Path, "/check-runs"):
			return jsonHTTPResponse(req, http.StatusOK, `{"total_count":0,"check_runs":[]}`), nil
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/statuses"):
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/check-runs":
			checkRunID++
			return jsonHTTPResponse(req, http.StatusCreated, `{"id":`+itoa(77+checkRunID)+`,"status":"completed","conclusion":"neutral"}`), nil
		default:
			t.Errorf("unexpected request: %s %s?%s", req.Method, req.URL.Path, req.URL.RawQuery)
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	engine, st := newScanTestEngine(t, transport, repo)
	cfg := parseQueueTestConfig(t, `
queue_rules:
  - name: default
pull_request_rules:
  - name: automatic merge
    conditions:
      - base == master
      - check[lint] == success
    actions:
      queue:
        name: default
`)
	engine.cfgMu.Lock()
	engine.cfgCache[repo.FullName] = cachedConfig{sha: repo.DefaultBranchSHA, path: engine.configPath, cfg: cfg}
	engine.cfgMu.Unlock()
	if _, err := st.Enqueue(ctx, repo.FullName, "default", 1, time.Now(), "old-sha"); err != nil {
		t.Fatal(err)
	}
	engine.recordQueueHeadPlan(repo.FullName, "default", cfg, 1, &rules.PRState{HeadSHA: "old-sha", BaseBranch: "master"}, branchRequirements{}, true)
	engine.markQueueHeadWaitingChecks(repo.FullName, "default", 1, "old-sha")

	err := engine.RescanWithOptions(ctx, &repo, RescanOptions{
		Targets: []RescanTarget{{
			PR:           1,
			DiscoveredAt: time.Now(),
			CheckOnly:    true,
			CheckNames:   []string{"docs"},
			HeadSHA:      "old-sha",
		}},
		DiscoveredAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("RescanWithOptions: %v", err)
	}
	if pullRequests != 1 {
		t.Fatalf("pull request fetches = %d, want 1 (target scan only)", pullRequests)
	}
}

func TestListQueueHeads(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now()
	if _, err := st.Enqueue(ctx, "o/r", "second", 2, now, "second-sha"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(ctx, "o/r", "default", 3, now.Add(time.Minute), "later-sha"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(ctx, "o/r", "default", 1, now, "first-sha"); err != nil {
		t.Fatal(err)
	}
	heads, err := st.ListQueueHeads(ctx, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(heads))
	for _, head := range heads {
		got = append(got, head.QueueName+":"+itoa(head.PRNumber))
	}
	sort.Strings(got)
	want := []string{"default:1", "second:2"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("heads = %v, want %v", got, want)
	}
}
