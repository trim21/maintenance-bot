package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
)

type Job struct {
	ID          string `db:"id"`
	Kind        string `db:"kind"`
	Payload     string `db:"payload"`
	DedupKey    string `db:"dedup_key"`
	Status      string `db:"status"`
	Attempts    int    `db:"attempts"`
	AvailableAt int64  `db:"available_at"`
	LeaseUntil  int64  `db:"lease_until"`
	LockedBy    string `db:"locked_by"`
	LastError   string `db:"last_error"`
	CreatedAt   int64  `db:"created_at"`
	UpdatedAt   int64  `db:"updated_at"`
}

func newJobID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

func upsertRepoTx(ctx context.Context, tx *sqlx.Tx, r Repo) error {
	if r.FullName == "" || r.Owner == "" || r.Name == "" {
		return fmt.Errorf("invalid repo %+v", r)
	}
	if r.DefaultBranch == "" {
		r.DefaultBranch = "master"
	}
	r.UpdatedAt = time.Now().Unix()
	_, err := tx.ExecContext(ctx, tx.Rebind(
		`INSERT INTO repos (repo, owner, name, installation_id, default_branch, default_branch_sha, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (repo) DO UPDATE SET
		   owner = excluded.owner,
		   name = excluded.name,
		   installation_id = excluded.installation_id,
		   default_branch = excluded.default_branch,
		   default_branch_sha = CASE WHEN excluded.default_branch_sha <> '' THEN excluded.default_branch_sha ELSE default_branch_sha END,
		   updated_at = excluded.updated_at`,
	), r.FullName, r.Owner, r.Name, r.InstallationID, r.DefaultBranch, r.DefaultBranchSHA, r.UpdatedAt)
	if err != nil {
		return fmt.Errorf("upsert repo: %w", err)
	}
	return nil
}

func insertJobTx(ctx context.Context, tx *sqlx.Tx, kind, payload, dedupKey string, availableAt time.Time) (string, bool, error) {
	now := time.Now()
	if availableAt.IsZero() {
		availableAt = now
	}
	if dedupKey != "" {
		var count int
		if err := tx.GetContext(ctx, &count, tx.Rebind(
			`SELECT COUNT(*) FROM jobs WHERE dedup_key = ? AND status IN ('pending', 'running')`,
		), dedupKey); err != nil {
			return "", false, fmt.Errorf("check pending job %q: %w", dedupKey, err)
		}
		if count > 0 {
			return "", false, nil
		}
	}
	id := newJobID()
	_, err := tx.ExecContext(ctx, tx.Rebind(
		`INSERT INTO jobs (id, kind, payload, dedup_key, status, attempts, available_at, lease_until, locked_by, last_error, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 'pending', 0, ?, 0, '', '', ?, ?)`,
	), id, kind, payload, dedupKey, availableAt.UnixNano(), now.UnixNano(), now.UnixNano())
	if err != nil {
		return "", false, fmt.Errorf("insert job: %w", err)
	}
	return id, true, nil
}

type JobInput struct {
	Kind        string
	Payload     string
	DedupKey    string
	AvailableAt time.Time
}

// AcceptWebhook atomically records a webhook delivery, optional repo update,
// and its durable jobs. It returns false when the delivery was already recorded.
func (s *Store) AcceptWebhook(ctx context.Context, deliveryID string, repo *Repo, jobs []JobInput) (bool, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin webhook transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if deliveryID != "" {
		res, err := tx.ExecContext(ctx, tx.Rebind(
			`INSERT INTO deliveries (delivery_id, created_at) VALUES (?, ?) ON CONFLICT (delivery_id) DO NOTHING`,
		), deliveryID, time.Now().Unix())
		if err != nil {
			return false, fmt.Errorf("insert delivery: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, fmt.Errorf("delivery rows affected: %w", err)
		}
		if n == 0 {
			return false, nil
		}
	}
	if repo != nil {
		if err := upsertRepoTx(ctx, tx, *repo); err != nil {
			return false, err
		}
	}
	for _, job := range jobs {
		if _, _, err := insertJobTx(ctx, tx, job.Kind, job.Payload, job.DedupKey, job.AvailableAt); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit webhook transaction: %w", err)
	}
	return true, nil
}

func (s *Store) GetJob(ctx context.Context, id string) (*Job, error) {
	var job Job
	err := s.db.GetContext(ctx, &job, s.rebind(
		`SELECT id, kind, payload, dedup_key, status, attempts, available_at, lease_until, locked_by, last_error, created_at, updated_at FROM jobs WHERE id = ?`,
	), id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get job: %w", err)
	}
	return &job, nil
}

func (s *Store) EnqueueJob(ctx context.Context, kind, payload, dedupKey string, availableAt time.Time) (string, bool, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return "", false, fmt.Errorf("begin enqueue job transaction: %w", err)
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
		return "", false, fmt.Errorf("commit enqueue job: %w", err)
	}
	return id, true, nil
}

func (s *Store) SetJobAvailableAt(ctx context.Context, id string, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE jobs SET available_at = ?, updated_at = ? WHERE id = ?`), at.UnixNano(), time.Now().UnixNano(), id); err != nil {
		return fmt.Errorf("set job available_at: %w", err)
	}
	return nil
}

func (s *Store) ClaimJob(ctx context.Context, workerID string, lease time.Duration) (*Job, error) {
	if lease <= 0 {
		lease = 5 * time.Minute
	}
	now := time.Now()
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin claim job transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	query := `SELECT id, kind, payload, dedup_key, status, attempts, available_at, lease_until, locked_by, last_error, created_at, updated_at
		FROM jobs
		WHERE available_at <= ? AND (status = 'pending' OR (status = 'running' AND lease_until <= ?))
		ORDER BY available_at ASC, created_at ASC
		LIMIT 1`
	if s.driver == "postgres" {
		query += " FOR UPDATE SKIP LOCKED"
	}
	var job Job
	err = tx.GetContext(ctx, &job, tx.Rebind(query), now.UnixNano(), now.UnixNano())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("select claimable job: %w", err)
	}
	lockUntil := now.Add(lease).UnixNano()
	res, err := tx.ExecContext(ctx, tx.Rebind(
		`UPDATE jobs
		 SET status = 'running', attempts = attempts + 1, lease_until = ?, locked_by = ?, updated_at = ?
		 WHERE id = ? AND (status = 'pending' OR (status = 'running' AND lease_until <= ?))`,
	), lockUntil, workerID, now.UnixNano(), job.ID, now.UnixNano())
	if err != nil {
		return nil, fmt.Errorf("claim job: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	job.Status = "running"
	job.Attempts++
	job.LeaseUntil = lockUntil
	job.LockedBy = workerID
	job.UpdatedAt = now.UnixNano()
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim job: %w", err)
	}
	return &job, nil
}

func (s *Store) RenewJobLease(ctx context.Context, id, workerID string, lease time.Duration) error {
	if lease <= 0 {
		lease = 2 * time.Minute
	}
	now := time.Now()
	res, err := s.db.ExecContext(ctx, s.rebind(
		`UPDATE jobs SET lease_until = ?, updated_at = ? WHERE id = ? AND locked_by = ? AND status = 'running'`,
	), now.Add(lease).UnixNano(), now.UnixNano(), id, workerID)
	if err != nil {
		return fmt.Errorf("renew job lease: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("renew job lease %s: lease lost", id)
	}
	return nil
}

func (s *Store) CompleteJob(ctx context.Context, id, workerID string) error {
	res, err := s.db.ExecContext(ctx, s.rebind(
		`DELETE FROM jobs WHERE id = ? AND locked_by = ?`,
	), id, workerID)
	if err != nil {
		return fmt.Errorf("complete job: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("complete job %s: lease lost", id)
	}
	return nil
}

func (s *Store) RetryJob(ctx context.Context, id, workerID, lastError string, retryAfter time.Duration) error {
	if retryAfter < 0 {
		retryAfter = 0
	}
	now := time.Now()
	res, err := s.db.ExecContext(ctx, s.rebind(
		`UPDATE jobs
		 SET status = 'pending', available_at = ?, lease_until = 0, locked_by = '', last_error = ?, updated_at = ?
		 WHERE id = ? AND locked_by = ?`,
	), now.Add(retryAfter).UnixNano(), lastError, now.UnixNano(), id, workerID)
	if err != nil {
		return fmt.Errorf("retry job: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("retry job %s: lease lost", id)
	}
	return nil
}

func (s *Store) DeleteJob(ctx context.Context, id, workerID string) error {
	return s.CompleteJob(ctx, id, workerID)
}
