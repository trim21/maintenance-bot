package bot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/trim21/maintenance-bot/internal/store"
)

const (
	jobLeaseTTL       = 2 * time.Minute
	jobPollInterval   = 2 * time.Second
	jobLockRetryDelay = 2 * time.Second
	jobMaxBackoff     = 30 * time.Minute
)

func randomWorkerID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "worker-" + hex.EncodeToString(buf[:])
}

func jobRetryDelay(attempts int) time.Duration {
	if attempts <= 0 {
		attempts = 1
	}
	delay := 15 * time.Second
	for i := 1; i < attempts && delay < jobMaxBackoff; i++ {
		delay *= 2
	}
	if delay > jobMaxBackoff {
		delay = jobMaxBackoff
	}
	return delay
}

func (s *Server) startWorkers(workers int) {
	if workers <= 0 {
		workers = 1
	}
	for i := 0; i < workers; i++ {
		s.workerWG.Add(1)
		go s.workerLoop()
	}
}

func (s *Server) signalWake() {
	if s.wake == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Server) workerLoop() {
	defer s.workerWG.Done()
	workerID := randomWorkerID()
	ticker := time.NewTicker(jobPollInterval)
	defer ticker.Stop()
	for {
		s.drainJobs(workerID)
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		case <-ticker.C:
		}
	}
}

func (s *Server) drainJobs(workerID string) {
	for {
		select {
		case <-s.ctx.Done():
			return
		default:
		}
		record, err := s.store.ClaimJob(s.ctx, workerID, jobLeaseTTL)
		if err != nil {
			log.Warn().Err(err).Str("worker", workerID).Msg("claim job failed")
			return
		}
		if record == nil {
			return
		}
		s.runClaimedJob(workerID, record)
	}
}

func (s *Server) runClaimedJob(workerID string, record *store.Job) {
	var job Job
	if err := json.Unmarshal([]byte(record.Payload), &job); err != nil {
		log.Warn().Err(err).Str("job", record.ID).Str("kind", record.Kind).Msg("unmarshal job payload failed")
		if delErr := s.store.CompleteJob(s.ctx, record.ID, workerID); delErr != nil {
			log.Warn().Err(delErr).Str("job", record.ID).Msg("delete malformed job failed")
		}
		return
	}
	if job.DiscoveredAt == 0 {
		job.DiscoveredAt = record.CreatedAt.UnixNano()
	}
	if job.Repo.FullName != "" {
		stored, err := s.store.GetRepo(s.ctx, job.Repo.FullName)
		if errors.Is(err, store.ErrNotFound) {
			if delErr := s.store.CompleteJob(context.Background(), record.ID, workerID); delErr != nil {
				log.Warn().Err(delErr).Str("job", record.ID).Msg("delete job for missing repo failed")
			}
			return
		}
		if err != nil {
			log.Warn().Err(err).Str("job", record.ID).Str("repo", job.Repo.FullName).Msg("reload job repo failed")
		} else {
			job.Repo = *stored
		}
	}
	handler := s.jobHandler
	if handler == nil {
		handler = s.handleJob
	}
	leaseCtx, stopLease := context.WithCancel(s.ctx)
	defer stopLease()
	go func() {
		ticker := time.NewTicker(jobLeaseTTL / 3)
		defer ticker.Stop()
		for {
			select {
			case <-leaseCtx.Done():
				return
			case <-ticker.C:
				if err := s.store.RenewJobLease(leaseCtx, record.ID, workerID, jobLeaseTTL); err != nil {
					log.Warn().Err(err).Str("job", record.ID).Msg("renew job lease failed")
					return
				}
			}
		}
	}()
	err := handler(s.ctx, job)
	stopLease()
	if err != nil {
		if errors.Is(err, ErrRepoLocked) {
			lastError := record.LastError
			if lastError == ErrRepoLocked.Error() {
				lastError = ""
			}
			log.Debug().Err(err).
				Str("job", record.ID).
				Int("attempt", record.Attempts).
				Dur("retry_after", jobLockRetryDelay).
				Msg("repository locked by another worker, retrying job later")
			if retryErr := s.store.RetryJob(context.Background(), record.ID, workerID, lastError, jobLockRetryDelay); retryErr != nil {
				log.Warn().Err(retryErr).Str("job", record.ID).Msg("schedule job retry failed")
			}
			return
		}
		delay := jobRetryDelay(record.Attempts)
		log.Warn().Err(err).
			Str("job", record.ID).
			Int("attempt", record.Attempts).
			Dur("retry_after", delay).
			Msg("job failed, retrying")
		if retryErr := s.store.RetryJob(context.Background(), record.ID, workerID, err.Error(), delay); retryErr != nil {
			log.Warn().Err(retryErr).Str("job", record.ID).Msg("schedule job retry failed")
		}
		return
	}
	requeued, err := s.store.CompleteJobOrRequeue(context.Background(), record.ID, workerID)
	if err != nil {
		log.Warn().Err(err).Str("job", record.ID).Msg("complete job failed")
		return
	}
	if requeued {
		log.Debug().Str("job", record.ID).Msg("job requeued with coalesced events")
	}
}

func (s *Server) enqueueRepoJob(ctx context.Context, repo store.Repo, focusPR, newCommitPR int, refreshDefaultBranch bool) error {
	job := Job{
		Key:                  repo.FullName + "#rescan",
		Repo:                 repo,
		FocusPR:              focusPR,
		NewCommitPR:          newCommitPR,
		RefreshDefaultBranch: refreshDefaultBranch,
		DiscoveredAt:         time.Now().UnixNano(),
	}
	payload, err := json.Marshal(job)
	if err != nil {
		return err
	}
	_, _, err = s.store.EnqueueJob(ctx, "rescan", string(payload), repo.FullName+"#rescan", time.Now())
	if err != nil {
		return err
	}
	s.signalWake()
	return nil
}
