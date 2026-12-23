package store

import (
	"context"
	"fmt"
)

func (s *Store) ListReposByOwner(ctx context.Context, owner string) ([]Repo, error) {
	var repos []Repo
	err := s.db.SelectContext(ctx, &repos, s.rebind(
		`SELECT `+repoColumns+` FROM repos WHERE LOWER(owner) = LOWER(?) ORDER BY repo`,
	), owner)
	if err != nil {
		return nil, fmt.Errorf("list repos by owner: %w", err)
	}
	return repos, nil
}

func (s *Store) ListQueueEntriesByOwner(ctx context.Context, owner string) ([]QueueEntry, error) {
	var entries []QueueEntry
	err := s.db.SelectContext(ctx, &entries, s.rebind(
		`SELECT q.repo, q.queue_name, q.pr_number, q.enqueued_at
		 FROM queue_entries q
		 JOIN repos r ON r.repo = q.repo
		 WHERE LOWER(r.owner) = LOWER(?)
		 ORDER BY q.repo, q.queue_name, q.enqueued_at, q.pr_number`,
	), owner)
	if err != nil {
		return nil, fmt.Errorf("list queue entries by owner: %w", err)
	}
	return entries, nil
}

func (s *Store) ListQueueBlocksByOwner(ctx context.Context, owner string) ([]QueueBlock, error) {
	var blocks []QueueBlock
	err := s.db.SelectContext(ctx, &blocks, s.rebind(
		`SELECT b.repo, b.pr_number, b.head_sha, b.reason, b.updated_at
		 FROM queue_blocks b
		 JOIN repos r ON r.repo = b.repo
		 WHERE LOWER(r.owner) = LOWER(?)
		 ORDER BY b.updated_at DESC, b.repo, b.pr_number`,
	), owner)
	if err != nil {
		return nil, fmt.Errorf("list queue blocks by owner: %w", err)
	}
	return blocks, nil
}

func (s *Store) ListJobs(ctx context.Context) ([]Job, error) {
	var jobs []Job
	err := s.db.SelectContext(ctx, &jobs,
		`SELECT id, kind, payload, dedup_key, status, attempts, available_at, lease_until, locked_by, last_error, created_at, updated_at
		 FROM jobs
		 ORDER BY updated_at DESC, created_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	return jobs, nil
}
