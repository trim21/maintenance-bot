package store

import (
	"context"
	"testing"
	"time"
)

func TestAcceptWebhookTransactionAndDedup(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := Repo{FullName: "trim21/demo", Owner: "trim21", Name: "demo", InstallationID: 123, DefaultBranch: "main"}
	ok, err := st.AcceptWebhook(ctx, "delivery-1", &repo, []JobInput{{Kind: "webhook", Payload: `{"FocusPR":7}`}})
	if err != nil || !ok {
		t.Fatalf("accept webhook = %v, %v", ok, err)
	}
	stored, err := st.GetRepo(ctx, "trim21/demo")
	if err != nil || stored.InstallationID != 123 || stored.DefaultBranch != "main" {
		t.Fatalf("stored repo = %+v, %v", stored, err)
	}
	job, err := st.ClaimJob(ctx, "worker-1", time.Minute)
	if err != nil || job == nil || job.Payload != `{"FocusPR":7}` {
		t.Fatalf("claim job = %+v, %v", job, err)
	}
	if err := st.CompleteJob(ctx, job.ID, "worker-1"); err != nil {
		t.Fatal(err)
	}
	ok, err = st.AcceptWebhook(ctx, "delivery-1", &repo, []JobInput{{Kind: "webhook", Payload: `{"FocusPR":8}`}})
	if err != nil || ok {
		t.Fatalf("duplicate webhook = %v, %v", ok, err)
	}
	if next, err := st.ClaimJob(ctx, "worker-1", time.Millisecond); err != nil || next != nil {
		t.Fatalf("duplicate delivery created job: %+v, %v", next, err)
	}

	// A failed repo update rolls back the delivery record as well, so GitHub
	// can retry the same delivery ID.
	invalid := Repo{}
	_, err = st.AcceptWebhook(ctx, "delivery-2", &invalid, []JobInput{{Kind: "webhook", Payload: `{"FocusPR":9}`}})
	if err == nil {
		t.Fatal("expected invalid repo error")
	}
	ok, err = st.AcceptWebhook(ctx, "delivery-2", nil, []JobInput{{Kind: "webhook", Payload: `{"FocusPR":9}`}})
	if err != nil || !ok {
		t.Fatalf("retrying failed delivery = %v, %v", ok, err)
	}
}

func TestJobDedupClaimRetryAndLeaseRecovery(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	id1, inserted, err := st.EnqueueJob(ctx, "rescan", `{"FocusPR":1}`, "trim21/demo#rescan", time.Time{})
	if err != nil || !inserted {
		t.Fatalf("enqueue first job = %v, %v", inserted, err)
	}
	_, inserted, err = st.EnqueueJob(ctx, "rescan", `{"FocusPR":2}`, "trim21/demo#rescan", time.Time{})
	if err != nil || inserted {
		t.Fatalf("duplicate dedup job inserted = %v, %v", inserted, err)
	}

	claimed, err := st.ClaimJob(ctx, "worker-1", time.Minute)
	if err != nil || claimed == nil || claimed.ID != id1 || claimed.Attempts != 1 {
		t.Fatalf("claim first = %+v, %v", claimed, err)
	}
	if second, err := st.ClaimJob(ctx, "worker-2", time.Minute); err != nil || second != nil {
		t.Fatalf("lease should block second claim: %+v, %v", second, err)
	}
	if err := st.RetryJob(ctx, id1, "worker-1", "temporary 502", 0); err != nil {
		t.Fatal(err)
	}
	retried, err := st.GetJob(ctx, id1)
	if err != nil || retried.Status != "pending" || retried.LastError != "temporary 502" {
		t.Fatalf("retried record = %+v, %v", retried, err)
	}
	claimed, err = st.ClaimJob(ctx, "worker-2", time.Minute)
	if err != nil || claimed == nil || claimed.ID != id1 || claimed.Attempts != 2 {
		t.Fatalf("claim retry = %+v, %v", claimed, err)
	}
	if err := st.RenewJobLease(ctx, id1, "worker-2", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteJob(ctx, id1, "worker-1"); err == nil {
		t.Fatal("stale worker completed job")
	}
	if err := st.CompleteJob(ctx, id1, "worker-2"); err != nil {
		t.Fatal(err)
	}

	// Simulate a crashed worker by expiring its lease; another worker should
	// be able to reclaim the job.
	id2, inserted, err := st.EnqueueJob(ctx, "rescan", `{"FocusPR":3}`, "trim21/other#rescan", time.Time{})
	if err != nil || !inserted {
		t.Fatalf("enqueue second = %v, %v", inserted, err)
	}
	claimed, err = st.ClaimJob(ctx, "worker-crashed", time.Minute)
	if err != nil || claimed == nil || claimed.ID != id2 {
		t.Fatalf("claim crashed job = %+v, %v", claimed, err)
	}
	if _, err := st.db.ExecContext(ctx, st.rebind(`UPDATE jobs SET lease_until = ? WHERE id = ?`), time.Now().Add(-time.Minute).UnixNano(), id2); err != nil {
		t.Fatal(err)
	}
	claimed, err = st.ClaimJob(ctx, "worker-recovery", time.Minute)
	if err != nil || claimed == nil || claimed.ID != id2 || claimed.Attempts != 2 {
		t.Fatalf("recovery claim = %+v, %v", claimed, err)
	}
	if err := st.CompleteJob(ctx, id2, "worker-recovery"); err != nil {
		t.Fatal(err)
	}
}
