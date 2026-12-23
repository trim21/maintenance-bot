package store

import (
	"context"
	"fmt"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/trim21/maintenance-bot/internal/store/ent/job"
	"github.com/trim21/maintenance-bot/internal/store/ent/queueblock"
	"github.com/trim21/maintenance-bot/internal/store/ent/queueentry"
	"github.com/trim21/maintenance-bot/internal/store/ent/repo"
)

func (s *Store) repoIDsByOwner(ctx context.Context, owner string) ([]string, error) {
	entities, err := s.client.Repo.Query().
		Where(repo.OwnerEqualFold(owner)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entities))
	for _, e := range entities {
		names = append(names, e.ID)
	}
	return names, nil
}

func (s *Store) ListReposByOwner(ctx context.Context, owner string) ([]Repo, error) {
	entities, err := s.client.Repo.Query().
		Where(repo.OwnerEqualFold(owner)).
		Order(repo.ByID()).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list repos by owner: %w", err)
	}
	return reposFromEnt(entities), nil
}

func (s *Store) ListQueueEntriesByOwner(ctx context.Context, owner string) ([]QueueEntry, error) {
	names, err := s.repoIDsByOwner(ctx, owner)
	if err != nil {
		return nil, fmt.Errorf("list queue entries by owner: %w", err)
	}
	if len(names) == 0 {
		return nil, nil
	}
	entities, err := s.client.QueueEntry.Query().
		Where(queueentry.RepoIn(names...)).
		Order(
			queueentry.ByRepo(),
			queueentry.ByQueueName(),
			queueentry.ByEnqueuedAt(),
			queueentry.ByPrNumber(),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list queue entries by owner: %w", err)
	}
	entries := make([]QueueEntry, 0, len(entities))
	for _, e := range entities {
		entries = append(entries, queueEntryFromEnt(e))
	}
	return entries, nil
}

func (s *Store) ListQueueBlocksByOwner(ctx context.Context, owner string) ([]QueueBlock, error) {
	names, err := s.repoIDsByOwner(ctx, owner)
	if err != nil {
		return nil, fmt.Errorf("list queue blocks by owner: %w", err)
	}
	if len(names) == 0 {
		return nil, nil
	}
	entities, err := s.client.QueueBlock.Query().
		Where(queueblock.RepoIn(names...)).
		Order(
			queueblock.ByUpdatedAt(entsql.OrderDesc()),
			queueblock.ByRepo(),
			queueblock.ByPrNumber(),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list queue blocks by owner: %w", err)
	}
	blocks := make([]QueueBlock, 0, len(entities))
	for _, e := range entities {
		blocks = append(blocks, queueBlockFromEnt(e))
	}
	return blocks, nil
}

func (s *Store) ListJobs(ctx context.Context) ([]Job, error) {
	entities, err := s.client.Job.Query().
		Order(
			job.ByUpdatedAt(entsql.OrderDesc()),
			job.ByCreatedAt(entsql.OrderDesc()),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	jobs := make([]Job, 0, len(entities))
	for _, e := range entities {
		jobs = append(jobs, jobFromEnt(e))
	}
	return jobs, nil
}
