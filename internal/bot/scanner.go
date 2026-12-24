package bot

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"
)

func (s *Server) RunScanner(ctx context.Context) {
	if s.cfg.ScanInterval <= 0 {
		return
	}
	tick := time.Minute
	if s.cfg.ScanInterval < tick {
		tick = s.cfg.ScanInterval
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cutoff := time.Now().Add(-s.cfg.ScanInterval)
			repos, err := s.store.ListIdleRepos(ctx, cutoff)
			if err != nil {
				log.Warn().Err(err).Msg("scan: list idle repos failed")
				continue
			}
			for _, repo := range repos {
				if err := s.enqueueFullRescan(ctx, repo, true); err != nil {
					log.Warn().Err(err).Str("repo", repo.FullName).Msg("enqueue idle rescan failed")
				}
			}
			_ = s.store.CleanupDeliveries(ctx, 24*time.Hour)
			_ = s.store.CleanupCheckRuns(ctx, 7*24*time.Hour)
		}
	}
}
