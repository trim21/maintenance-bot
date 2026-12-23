package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCoalescedJobPendingRunningAndRequeue(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "master"}
	merge := func(existing, incoming string) (string, error) {
		return existing + "|" + incoming, nil
	}
	accept := func(delivery, payload string) {
		t.Helper()
		ok, err := st.AcceptWebhook(ctx, delivery, &repo, []JobInput{{
			Kind:     "webhook",
			Payload:  payload,
			DedupKey: "o/r#rescan",
			Merge:    merge,
		}})
		if err != nil || !ok {
			t.Fatalf("AcceptWebhook %s = %v, %v", delivery, ok, err)
		}
	}
	jobs := func() []Job {
		t.Helper()
		list, err := st.ListJobs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return list
	}

	accept("d1", "a")
	accept("d2", "b")
	if list := jobs(); len(list) != 1 || list[0].Payload != "a|b" || list[0].PendingPayload != "" {
		t.Fatalf("pending merge = %+v", list)
	}

	claimed, err := st.ClaimJob(ctx, "worker-1", time.Minute)
	if err != nil || claimed == nil || claimed.Payload != "a|b" {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	accept("d3", "c")
	accept("d4", "d")
	if list := jobs(); len(list) != 1 || list[0].Payload != "a|b" || list[0].PendingPayload != "c|d" {
		t.Fatalf("running coalesce = %+v", list)
	}

	requeued, err := st.CompleteJobOrRequeue(ctx, claimed.ID, "worker-1")
	if err != nil || !requeued {
		t.Fatalf("CompleteJobOrRequeue = %v, %v", requeued, err)
	}
	got, err := st.GetJob(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "pending" || got.Payload != "c|d" || got.PendingPayload != "" || got.Attempts != 0 || got.LastError != "" {
		t.Fatalf("requeued job = %+v", got)
	}

	accept("d5", "e")
	if list := jobs(); len(list) != 1 || list[0].Payload != "c|d|e" {
		t.Fatalf("merge after requeue = %+v", list)
	}
	claimed, err = st.ClaimJob(ctx, "worker-2", time.Minute)
	if err != nil || claimed == nil || claimed.Payload != "c|d|e" {
		t.Fatalf("reclaim = %+v, %v", claimed, err)
	}
	requeued, err = st.CompleteJobOrRequeue(ctx, claimed.ID, "worker-2")
	if err != nil || requeued {
		t.Fatalf("final CompleteJobOrRequeue = %v, %v", requeued, err)
	}
	if _, err := st.GetJob(ctx, claimed.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("completed job still present: %v", err)
	}
}
