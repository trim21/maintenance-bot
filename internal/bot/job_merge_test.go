package bot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/trim21/maintenance-bot/internal/store"
)

func TestMergeRescanJobs(t *testing.T) {
	base := Job{
		Key:          "o/r#rescan",
		Repo:         store.Repo{FullName: "o/r", Owner: "o", Name: "r"},
		DiscoveredAt: 200,
	}
	first := base
	first.Targets = []JobTarget{{PR: 7, DiscoveredAt: 200}}
	second := base
	second.Targets = []JobTarget{{PR: 7, NewCommit: true, DiscoveredAt: 100}}
	second.DiscoveredAt = 100
	second.InvalidateConfig = true
	second.Repo.DefaultBranchSHA = "new-sha"
	merged := mergeRescanJobs(first, second)
	if len(merged.Targets) != 1 || merged.Targets[0].PR != 7 || !merged.Targets[0].NewCommit ||
		merged.Targets[0].DiscoveredAt != 100 || !merged.InvalidateConfig ||
		merged.DiscoveredAt != 100 || merged.Repo.DefaultBranchSHA != "new-sha" {
		t.Fatalf("same PR merge = %+v", merged)
	}

	other := base
	other.Targets = []JobTarget{{PR: 8, DiscoveredAt: 300}}
	if got := mergeRescanJobs(first, other); got.FullRescan || len(got.Targets) != 2 ||
		got.Targets[0].PR != 7 || got.Targets[1].PR != 8 {
		t.Fatalf("different PR merge = %+v", got)
	}
	full := base
	full.FullRescan = true
	full.RefreshDefaultBranch = true
	if got := mergeRescanJobs(first, full); !got.FullRescan || len(got.Targets) != 1 || !got.RefreshDefaultBranch {
		t.Fatalf("full scan merge = %+v", got)
	}

	push := base
	push.InvalidateConfig = true
	push.PreviousDefaultBranchSHA = "base-sha"
	push.Repo.DefaultBranchSHA = "next-sha"
	nextPush := base
	nextPush.InvalidateConfig = true
	nextPush.PreviousDefaultBranchSHA = "next-sha"
	nextPush.Repo.DefaultBranchSHA = "last-sha"
	if got := mergeRescanJobs(push, nextPush); got.PreviousDefaultBranchSHA != "base-sha" || got.Repo.DefaultBranchSHA != "last-sha" {
		t.Fatalf("push merge = %+v", got)
	}
	if got := mergeRescanJobs(base, push); got.PreviousDefaultBranchSHA != "base-sha" {
		t.Fatalf("push after other event merge = %+v", got)
	}

	shaFirst := base
	shaFirst.CommitTargets = []CommitTarget{{SHA: "abc", DiscoveredAt: 10}}
	shaSecond := base
	shaSecond.CommitTargets = []CommitTarget{{SHA: "abc", DiscoveredAt: 5}, {SHA: "def", DiscoveredAt: 20}}
	if got := mergeRescanJobs(shaFirst, shaSecond); got.FullRescan || len(got.CommitTargets) != 2 ||
		got.CommitTargets[0].SHA != "abc" || got.CommitTargets[0].DiscoveredAt != 5 ||
		got.CommitTargets[1].SHA != "def" {
		t.Fatalf("commit target merge = %+v", got)
	}
}

func TestLegacyJobPayload(t *testing.T) {
	var focused Job
	if err := json.Unmarshal([]byte(`{"Key":"o/r#rescan","DiscoveredAt":123,"FocusPR":7,"NewCommitPR":7}`), &focused); err != nil {
		t.Fatal(err)
	}
	if len(focused.Targets) != 1 || focused.Targets[0].PR != 7 || !focused.Targets[0].NewCommit ||
		focused.Targets[0].DiscoveredAt != 123 || focused.FullRescan {
		t.Fatalf("legacy focused payload = %+v", focused)
	}
	var full Job
	if err := json.Unmarshal([]byte(`{"Key":"o/r#rescan","DiscoveredAt":123}`), &full); err != nil {
		t.Fatal(err)
	}
	if !full.FullRescan {
		t.Fatalf("legacy full payload = %+v", full)
	}
	var push Job
	if err := json.Unmarshal([]byte(`{"Key":"o/r#rescan","InvalidateConfig":true}`), &push); err != nil {
		t.Fatal(err)
	}
	if !push.FullRescan {
		t.Fatalf("legacy push payload = %+v", push)
	}
}

func TestWebhookCoalescesRescanJobs(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &Server{cfg: Config{WebhookSecret: "secret"}, store: st, secret: []byte("secret")}
	handler := s.Handler()
	send := func(event, delivery, body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, signedRequest(t, s.secret, event, delivery, body))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", event, rec.Code, rec.Body.String())
		}
	}
	onlyJob := func() store.Job {
		t.Helper()
		jobs, err := st.ListJobs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) != 1 {
			t.Fatalf("jobs = %+v", jobs)
		}
		return jobs[0]
	}
	decode := func(payload string) Job {
		t.Helper()
		var job Job
		if err := json.Unmarshal([]byte(payload), &job); err != nil {
			t.Fatal(err)
		}
		return job
	}

	send("pull_request", "d1", pullRequestEnvelope("opened", 7))
	job := onlyJob()
	if got := decode(job.Payload); len(got.Targets) != 1 || got.Targets[0].PR != 7 || got.FullRescan {
		t.Fatalf("first payload = %+v", got)
	}
	send("pull_request", "d2", pullRequestEnvelope("synchronize", 7))
	job = onlyJob()
	if got := decode(job.Payload); len(got.Targets) != 1 || got.Targets[0].PR != 7 || !got.Targets[0].NewCommit {
		t.Fatalf("synchronize merge = %+v", got)
	}
	send("pull_request_review", "d3", pullRequestEnvelope("submitted", 8))
	job = onlyJob()
	if got := decode(job.Payload); got.FullRescan || len(got.Targets) != 2 ||
		got.Targets[0].PR != 7 || got.Targets[1].PR != 8 {
		t.Fatalf("multi PR merge = %+v", got)
	}

	claimed, err := st.ClaimJob(ctx, "test-worker", time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimJob = %+v, %v", claimed, err)
	}
	send("push", "d4", `{"installation":{"id":123},"repository":{"name":"demo","full_name":"trim21/demo","default_branch":"main","owner":{"login":"trim21"}},"ref":"refs/heads/main","before":"basesha","after":"facefeed"}`)
	job = onlyJob()
	if job.ID != claimed.ID || job.Status != "running" || job.Payload == "" || job.PendingPayload == "" {
		t.Fatalf("running coalesce = %+v", job)
	}
	if got := decode(job.PendingPayload); !got.InvalidateConfig || got.PreviousDefaultBranchSHA != "basesha" ||
		got.FullRescan || len(got.Targets) != 0 {
		t.Fatalf("pending payload = %+v", got)
	}
}

func TestRunClaimedJobRequeuesPendingPayload(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "main"}
	firstPayload, _ := json.Marshal(Job{
		Key:          "o/r#rescan",
		Repo:         repo,
		Targets:      []JobTarget{{PR: 1, DiscoveredAt: 1}},
		DiscoveredAt: 1,
	})
	id, inserted, err := st.EnqueueJob(ctx, "rescan", string(firstPayload), "o/r#rescan", time.Time{})
	if err != nil || !inserted {
		t.Fatalf("enqueue = %v, %v", inserted, err)
	}
	record, err := st.ClaimJob(ctx, "worker-1", time.Minute)
	if err != nil || record == nil || record.ID != id {
		t.Fatalf("claim = %+v, %v", record, err)
	}
	secondPayload, _ := json.Marshal(Job{
		Key:          "o/r#rescan",
		Repo:         repo,
		Targets:      []JobTarget{{PR: 2, DiscoveredAt: 2}},
		DiscoveredAt: 2,
	})
	ok, err := st.AcceptWebhook(ctx, "coalesce-during-run", &repo, []store.JobInput{{
		Kind:     "webhook",
		Payload:  string(secondPayload),
		DedupKey: "o/r#rescan",
		Merge:    mergeRescanPayloads,
	}})
	if err != nil || !ok {
		t.Fatalf("AcceptWebhook = %v, %v", ok, err)
	}
	s := &Server{store: st, ctx: ctx}
	var handled []int
	s.jobHandler = func(_ context.Context, job Job) error {
		for _, target := range job.Targets {
			handled = append(handled, target.PR)
		}
		return nil
	}
	s.runClaimedJob("worker-1", record)
	if len(handled) != 1 || handled[0] != 1 {
		t.Fatalf("handled = %v", handled)
	}
	job, err := st.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "pending" || job.Attempts != 0 {
		t.Fatalf("requeued job = %+v", job)
	}
	var payload Job
	if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Targets) != 1 || payload.Targets[0].PR != 2 || payload.DiscoveredAt != 2 {
		t.Fatalf("requeued payload = %+v", payload)
	}
}
