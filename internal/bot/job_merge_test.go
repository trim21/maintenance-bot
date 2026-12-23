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
	first.FocusPR = 7
	second := base
	second.FocusPR = 7
	second.NewCommitPR = 7
	second.DiscoveredAt = 100
	second.InvalidateConfig = true
	second.Repo.DefaultBranchSHA = "new-sha"
	merged := mergeRescanJobs(first, second)
	if merged.FocusPR != 7 || merged.NewCommitPR != 7 || !merged.InvalidateConfig ||
		merged.DiscoveredAt != 100 || merged.Repo.DefaultBranchSHA != "new-sha" {
		t.Fatalf("same PR merge = %+v", merged)
	}

	other := base
	other.FocusPR = 8
	if got := mergeRescanJobs(first, other); got.FocusPR != 0 || got.NewCommitPR != 0 {
		t.Fatalf("different PR merge = %+v", got)
	}
	full := base
	full.RefreshDefaultBranch = true
	if got := mergeRescanJobs(first, full); got.FocusPR != 0 || !got.RefreshDefaultBranch {
		t.Fatalf("full scan merge = %+v", got)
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
	if got := decode(job.Payload); got.FocusPR != 7 {
		t.Fatalf("first payload = %+v", got)
	}
	send("pull_request", "d2", pullRequestEnvelope("synchronize", 7))
	job = onlyJob()
	if got := decode(job.Payload); got.FocusPR != 7 || got.NewCommitPR != 7 {
		t.Fatalf("synchronize merge = %+v", got)
	}
	send("pull_request_review", "d3", pullRequestEnvelope("submitted", 8))
	job = onlyJob()
	if got := decode(job.Payload); got.FocusPR != 0 || got.NewCommitPR != 0 {
		t.Fatalf("multi PR merge = %+v", got)
	}

	claimed, err := st.ClaimJob(ctx, "test-worker", time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimJob = %+v, %v", claimed, err)
	}
	send("push", "d4", `{"installation":{"id":123},"repository":{"name":"demo","full_name":"trim21/demo","default_branch":"main","owner":{"login":"trim21"}},"ref":"refs/heads/main","after":"facefeed"}`)
	job = onlyJob()
	if job.ID != claimed.ID || job.Status != "running" || job.Payload == "" || job.PendingPayload == "" {
		t.Fatalf("running coalesce = %+v", job)
	}
	if got := decode(job.PendingPayload); !got.InvalidateConfig || got.FocusPR != 0 {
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
	firstPayload, _ := json.Marshal(Job{Key: "o/r#rescan", Repo: repo, FocusPR: 1, DiscoveredAt: 1})
	id, inserted, err := st.EnqueueJob(ctx, "rescan", string(firstPayload), "o/r#rescan", time.Time{})
	if err != nil || !inserted {
		t.Fatalf("enqueue = %v, %v", inserted, err)
	}
	record, err := st.ClaimJob(ctx, "worker-1", time.Minute)
	if err != nil || record == nil || record.ID != id {
		t.Fatalf("claim = %+v, %v", record, err)
	}
	secondPayload, _ := json.Marshal(Job{Key: "o/r#rescan", Repo: repo, FocusPR: 2, DiscoveredAt: 2})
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
		handled = append(handled, job.FocusPR)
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
	if payload.FocusPR != 2 || payload.DiscoveredAt != 2 {
		t.Fatalf("requeued payload = %+v", payload)
	}
}
