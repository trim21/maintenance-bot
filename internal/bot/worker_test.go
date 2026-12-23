package bot

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/trim21/maintenance-bot/internal/store"
)

func TestRunClaimedJobRetriesFailure(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &Server{store: st, ctx: ctx}
	s.jobHandler = func(context.Context, Job) error {
		return errors.New("github returned 502")
	}
	id, inserted, err := st.EnqueueJob(ctx, "webhook", `{"FocusPR":7}`, "", time.Time{})
	if err != nil || !inserted {
		t.Fatalf("enqueue = %v, %v", inserted, err)
	}
	record, err := st.ClaimJob(ctx, "worker-1", time.Minute)
	if err != nil || record == nil || record.ID != id {
		t.Fatalf("claim = %+v, %v", record, err)
	}
	s.runClaimedJob("worker-1", record)
	job, err := st.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "pending" || job.Attempts != 1 || job.LastError != "github returned 502" {
		t.Fatalf("job after failure = %+v", job)
	}

	// Make the retry immediately claimable and verify success deletes the job.
	if err := st.SetJobAvailableAt(ctx, id, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	record, err = st.ClaimJob(ctx, "worker-2", time.Minute)
	if err != nil || record == nil || record.Attempts != 2 {
		t.Fatalf("reclaim = %+v, %v", record, err)
	}
	s.jobHandler = func(context.Context, Job) error { return nil }
	s.runClaimedJob("worker-2", record)
	if _, err := st.GetJob(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("completed job still present: %v", err)
	}
}

func TestJobRetryDelay(t *testing.T) {
	if d := jobRetryDelay(1); d != 15*time.Second {
		t.Fatalf("attempt 1 delay = %s", d)
	}
	if d := jobRetryDelay(100); d != jobMaxBackoff {
		t.Fatalf("max delay = %s", d)
	}
}

func TestRunClaimedJobRepoLockedDoesNotRecordError(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &Server{store: st, ctx: ctx}
	id, inserted, err := st.EnqueueJob(ctx, "webhook", `{"FocusPR":7}`, "", time.Time{})
	if err != nil || !inserted {
		t.Fatalf("enqueue = %v, %v", inserted, err)
	}
	record, err := st.ClaimJob(ctx, "worker-1", time.Minute)
	if err != nil || record == nil || record.ID != id {
		t.Fatalf("claim = %+v, %v", record, err)
	}
	s.jobHandler = func(context.Context, Job) error {
		return fmt.Errorf("rescan: %w", ErrRepoLocked)
	}
	s.runClaimedJob("worker-1", record)
	job, err := st.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "pending" || job.Attempts != 1 || job.LastError != "" {
		t.Fatalf("job after lock contention = %+v", job)
	}
	if remaining := time.Until(job.AvailableAt); remaining > jobLockRetryDelay+time.Second || remaining < 0 {
		t.Fatalf("lock retry available_at = %s (remaining %s)", job.AvailableAt, remaining)
	}

	// A real failure is recorded, then preserved across a later lock retry.
	if err := st.SetJobAvailableAt(ctx, id, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	record, err = st.ClaimJob(ctx, "worker-2", time.Minute)
	if err != nil || record == nil || record.Attempts != 2 {
		t.Fatalf("reclaim = %+v, %v", record, err)
	}
	s.jobHandler = func(context.Context, Job) error { return errors.New("github returned 502") }
	s.runClaimedJob("worker-2", record)
	job, err = st.GetJob(ctx, id)
	if err != nil || job.LastError != "github returned 502" {
		t.Fatalf("job after real failure = %+v, %v", job, err)
	}
	if err := st.SetJobAvailableAt(ctx, id, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	record, err = st.ClaimJob(ctx, "worker-3", time.Minute)
	if err != nil || record == nil || record.LastError != "github returned 502" {
		t.Fatalf("reclaim for lock = %+v, %v", record, err)
	}
	s.jobHandler = func(context.Context, Job) error { return ErrRepoLocked }
	s.runClaimedJob("worker-3", record)
	job, err = st.GetJob(ctx, id)
	if err != nil || job.LastError != "github returned 502" {
		t.Fatalf("job after lock retry = %+v, %v", job, err)
	}
}
