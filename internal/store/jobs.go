package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/trim21/errgo"
	"github.com/trim21/maintenance-bot/internal/store/ent"
	"github.com/trim21/maintenance-bot/internal/store/ent/job"
	"github.com/trim21/maintenance-bot/internal/store/ent/predicate"
	repoent "github.com/trim21/maintenance-bot/internal/store/ent/repo"
)

type Job struct {
	ID             string
	Kind           string
	Payload        string
	PendingPayload string
	DedupKey       string
	Status         string
	Attempts       int
	AvailableAt    time.Time
	LeaseUntil     time.Time
	LockedBy       string
	LastError      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func newJobID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

func jobFromEnt(e *ent.Job) Job {
	return Job{
		ID:             e.ID,
		Kind:           e.Kind,
		Payload:        e.Payload,
		PendingPayload: e.PendingPayload,
		DedupKey:       e.DedupKey,
		Status:         e.Status,
		Attempts:       e.Attempts,
		AvailableAt:    e.AvailableAt,
		LeaseUntil:     e.LeaseUntil,
		LockedBy:       e.LockedBy,
		LastError:      e.LastError,
		CreatedAt:      e.CreatedAt,
		UpdatedAt:      e.UpdatedAt,
	}
}

func insertJobTx(ctx context.Context, tx *ent.Tx, kind, payload, dedupKey string, availableAt time.Time) (string, bool, error) {
	now := time.Now()
	if availableAt.IsZero() {
		availableAt = now
	}
	if dedupKey != "" {
		count, err := tx.Job.Query().
			Where(job.DedupKeyEQ(dedupKey), job.StatusIn("pending", "running")).
			Count(ctx)
		if err != nil {
			return "", false, errgo.Wrap(err, fmt.Sprintf("check pending job %q", dedupKey))
		}
		if count > 0 {
			return "", false, nil
		}
	}
	id := newJobID()
	_, err := tx.Job.Create().
		SetID(id).
		SetKind(kind).
		SetPayload(payload).
		SetDedupKey(dedupKey).
		SetStatus("pending").
		SetAttempts(0).
		SetAvailableAt(availableAt).
		SetLeaseUntil(time.Time{}).
		SetLockedBy("").
		SetLastError("").
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return "", false, errgo.Wrap(err, "insert job")
	}
	return id, true, nil
}

func (s *Store) upsertCoalescedJobTx(ctx context.Context, tx *ent.Tx, kind, payload, dedupKey string, availableAt time.Time, merge func(string, string) (string, error)) (string, bool, error) {
	query := tx.Job.Query().
		Where(job.DedupKeyEQ(dedupKey), job.StatusIn("pending", "running")).
		Order(job.ByCreatedAt(), job.ByID())
	if s.driver == "postgres" {
		query = query.ForUpdate()
	}
	entity, err := query.First(ctx)
	if ent.IsNotFound(err) {
		return insertJobTx(ctx, tx, kind, payload, dedupKey, availableAt)
	}
	if err != nil {
		return "", false, errgo.Wrap(err, fmt.Sprintf("find coalesced job %q", dedupKey))
	}
	now := time.Now()
	switch entity.Status {
	case "pending":
		merged, err := merge(entity.Payload, payload)
		if err != nil {
			return "", false, errgo.Wrap(err, fmt.Sprintf("merge pending job payload %q", dedupKey))
		}
		n, err := tx.Job.Update().
			Where(job.IDEQ(entity.ID), job.StatusEQ("pending")).
			SetPayload(merged).
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			return "", false, errgo.Wrap(err, fmt.Sprintf("coalesce pending job %q", dedupKey))
		}
		if n == 0 {
			return "", false, fmt.Errorf("coalesce pending job %q: state changed", dedupKey)
		}
	case "running":
		next := entity.PendingPayload
		if next == "" {
			next = payload
		} else {
			merged, err := merge(next, payload)
			if err != nil {
				return "", false, errgo.Wrap(err, fmt.Sprintf("merge running job pending payload %q", dedupKey))
			}
			next = merged
		}
		n, err := tx.Job.Update().
			Where(job.IDEQ(entity.ID), job.StatusEQ("running")).
			SetPendingPayload(next).
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			return "", false, errgo.Wrap(err, fmt.Sprintf("coalesce running job %q", dedupKey))
		}
		if n == 0 {
			return "", false, fmt.Errorf("coalesce running job %q: state changed", dedupKey)
		}
	}
	return entity.ID, false, nil
}

type JobInput struct {
	Kind        string
	Payload     string
	DedupKey    string
	AvailableAt time.Time
	// Merge combines an existing pending payload or a running job's
	// pending_payload with a newly arrived event. When nil, duplicate dedup
	// keys are dropped instead of coalesced.
	Merge func(existing, incoming string) (string, error)
}

// AcceptWebhook atomically records a webhook delivery, optional repo update,
// and its durable jobs. It returns false when the delivery was already recorded.
func (s *Store) AcceptWebhook(ctx context.Context, deliveryID string, repo *Repo, jobs []JobInput) (bool, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, errgo.Wrap(err, "begin webhook transaction")
	}
	defer func() { _ = tx.Rollback() }()

	if deliveryID != "" {
		res, err := tx.ExecContext(ctx, s.rebind(
			`INSERT INTO deliveries (id, created_at) VALUES (?, ?) ON CONFLICT (id) DO NOTHING`,
		), deliveryID, time.Now())
		if err != nil {
			return false, errgo.Wrap(err, "insert delivery")
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, errgo.Wrap(err, "delivery rows affected")
		}
		if n == 0 {
			return false, nil
		}
	}
	if repo != nil {
		if err := upsertRepo(ctx, tx.Repo, *repo); err != nil {
			return false, err
		}
	}
	needsCoalesce := false
	for _, j := range jobs {
		if j.Merge != nil && j.DedupKey != "" {
			needsCoalesce = true
			break
		}
	}
	if needsCoalesce && repo != nil && s.driver == "postgres" {
		if _, err := tx.Repo.Query().Where(repoent.IDEQ(repo.FullName)).ForUpdate().Only(ctx); err != nil {
			return false, errgo.Wrap(err, fmt.Sprintf("lock repo %q for coalescing", repo.FullName))
		}
	}
	for _, j := range jobs {
		if j.Merge != nil && j.DedupKey != "" {
			if _, _, err := s.upsertCoalescedJobTx(ctx, tx, j.Kind, j.Payload, j.DedupKey, j.AvailableAt, j.Merge); err != nil {
				return false, err
			}
			continue
		}
		if _, _, err := insertJobTx(ctx, tx, j.Kind, j.Payload, j.DedupKey, j.AvailableAt); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, errgo.Wrap(err, "commit webhook transaction")
	}
	return true, nil
}

func (s *Store) GetJob(ctx context.Context, id string) (*Job, error) {
	e, err := s.client.Job.Query().Where(job.IDEQ(id)).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, errgo.Wrap(err, "get job")
	}
	j := jobFromEnt(e)
	return &j, nil
}

func (s *Store) EnqueueJob(ctx context.Context, kind, payload, dedupKey string, availableAt time.Time) (string, bool, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return "", false, errgo.Wrap(err, "begin enqueue job transaction")
	}
	defer func() { _ = tx.Rollback() }()
	id, inserted, err := insertJobTx(ctx, tx, kind, payload, dedupKey, availableAt)
	if err != nil {
		return "", false, err
	}
	if !inserted {
		return "", false, nil
	}
	if err := tx.Commit(); err != nil {
		return "", false, errgo.Wrap(err, "commit enqueue job")
	}
	return id, true, nil
}

func (s *Store) SetJobAvailableAt(ctx context.Context, id string, at time.Time) error {
	if _, err := s.client.Job.Update().
		Where(job.IDEQ(id)).
		SetAvailableAt(at).
		SetUpdatedAt(time.Now()).
		Save(ctx); err != nil {
		return errgo.Wrap(err, "set job available_at")
	}
	return nil
}

func claimableJobPredicate(now time.Time) predicate.Job {
	return job.Or(
		job.StatusEQ("pending"),
		job.And(job.StatusEQ("running"), job.LeaseUntilLTE(now)),
	)
}

func (s *Store) ClaimJob(ctx context.Context, workerID string, lease time.Duration) (*Job, error) {
	if lease <= 0 {
		lease = 5 * time.Minute
	}
	now := time.Now()
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, errgo.Wrap(err, "begin claim job transaction")
	}
	defer func() { _ = tx.Rollback() }()

	query := tx.Job.Query().
		Where(job.AvailableAtLTE(now), claimableJobPredicate(now)).
		Order(job.ByAvailableAt(), job.ByCreatedAt()).
		Limit(1)
	if s.driver == "postgres" {
		query = query.ForUpdate(sql.WithLockAction(sql.SkipLocked))
	}
	entity, err := query.First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errgo.Wrap(err, "select claimable job")
	}
	lockUntil := now.Add(lease)
	n, err := tx.Job.Update().
		Where(job.IDEQ(entity.ID), claimableJobPredicate(now)).
		SetStatus("running").
		AddAttempts(1).
		SetLeaseUntil(lockUntil).
		SetLockedBy(workerID).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return nil, errgo.Wrap(err, "claim job")
	}
	if n == 0 {
		return nil, nil
	}
	if err := tx.Commit(); err != nil {
		return nil, errgo.Wrap(err, "commit claim job")
	}
	j := jobFromEnt(entity)
	j.Status = "running"
	j.Attempts++
	j.LeaseUntil = lockUntil
	j.LockedBy = workerID
	j.UpdatedAt = now
	return &j, nil
}

func (s *Store) RenewJobLease(ctx context.Context, id, workerID string, lease time.Duration) error {
	if lease <= 0 {
		lease = 2 * time.Minute
	}
	now := time.Now()
	n, err := s.client.Job.Update().
		Where(job.IDEQ(id), job.LockedByEQ(workerID), job.StatusEQ("running")).
		SetLeaseUntil(now.Add(lease)).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return errgo.Wrap(err, "renew job lease")
	}
	if n == 0 {
		return fmt.Errorf("renew job lease %s: lease lost", id)
	}
	return nil
}

func (s *Store) CompleteJob(ctx context.Context, id, workerID string) error {
	n, err := s.client.Job.Delete().
		Where(job.IDEQ(id), job.LockedByEQ(workerID)).
		Exec(ctx)
	if err != nil {
		return errgo.Wrap(err, "complete job")
	}
	if n == 0 {
		return fmt.Errorf("complete job %s: lease lost", id)
	}
	return nil
}

func (s *Store) CompleteJobOrRequeue(ctx context.Context, id, workerID string) (bool, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, errgo.Wrap(err, "begin job completion transaction")
	}
	defer func() { _ = tx.Rollback() }()

	query := tx.Job.Query().
		Where(job.IDEQ(id), job.LockedByEQ(workerID), job.StatusEQ("running"))
	if s.driver == "postgres" {
		query = query.ForUpdate()
	}
	entity, err := query.Only(ctx)
	if ent.IsNotFound(err) {
		return false, fmt.Errorf("complete job %s: lease lost", id)
	}
	if err != nil {
		return false, errgo.Wrap(err, fmt.Sprintf("get running job %s", id))
	}
	if entity.PendingPayload != "" {
		now := time.Now()
		n, err := tx.Job.Update().
			Where(job.IDEQ(id), job.LockedByEQ(workerID), job.StatusEQ("running")).
			SetPayload(entity.PendingPayload).
			SetPendingPayload("").
			SetStatus("pending").
			SetAttempts(0).
			SetAvailableAt(now).
			SetLeaseUntil(time.Time{}).
			SetLockedBy("").
			SetLastError("").
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			return false, errgo.Wrap(err, fmt.Sprintf("requeue job %s", id))
		}
		if n == 0 {
			return false, fmt.Errorf("requeue job %s: lease lost", id)
		}
		if err := tx.Commit(); err != nil {
			return false, errgo.Wrap(err, "commit job requeue")
		}
		return true, nil
	}
	n, err := tx.Job.Delete().
		Where(job.IDEQ(id), job.LockedByEQ(workerID)).
		Exec(ctx)
	if err != nil {
		return false, errgo.Wrap(err, "complete job")
	}
	if n == 0 {
		return false, fmt.Errorf("complete job %s: lease lost", id)
	}
	if err := tx.Commit(); err != nil {
		return false, errgo.Wrap(err, "commit job completion")
	}
	return false, nil
}

func (s *Store) RetryJob(ctx context.Context, id, workerID, lastError string, retryAfter time.Duration) error {
	if retryAfter < 0 {
		retryAfter = 0
	}
	now := time.Now()
	n, err := s.client.Job.Update().
		Where(job.IDEQ(id), job.LockedByEQ(workerID)).
		SetStatus("pending").
		SetAvailableAt(now.Add(retryAfter)).
		SetLeaseUntil(time.Time{}).
		SetLockedBy("").
		SetLastError(lastError).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return errgo.Wrap(err, "retry job")
	}
	if n == 0 {
		return fmt.Errorf("retry job %s: lease lost", id)
	}
	return nil
}

func (s *Store) DeleteJob(ctx context.Context, id, workerID string) error {
	return s.CompleteJob(ctx, id, workerID)
}
