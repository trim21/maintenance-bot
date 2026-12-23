package bot

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/rs/zerolog/log"

	"github.com/trim21/maintenance-bot/internal/migrate"
	"github.com/trim21/maintenance-bot/internal/store"
)

const (
	migrationStateNotCreated = "not_created"
	migrationStateCreating   = "creating"
	migrationStateOpen       = "open"
	migrationStateMerged     = "merged"
	migrationStateClosed     = "closed"
	migrationStateFailed     = "failed"
	migrationStateSkipped    = "skipped"

	migrationBranch         = "ci/maintenance-bot-migrate-config"
	migrationFallbackBranch = "maintenance-bot/migrate-config"
	migrationCheckInterval  = 6 * time.Hour
	migrationRetryDelay     = time.Hour
	migrationCreateLease    = 15 * time.Minute
	migrationHashSalt       = ":4323"
)

var migrationNameSalts = map[string]string{
	"trim21/overlay-s3":               ":4323:9",
	"bangumi/frontend":                ":4323:57",
	"bangumi/server":                  ":4323:8",
	"trim21/bangumi-episode-calendar": ":4323:23",
}

func migrationHash(fullName string) [32]byte {
	salt := migrationHashSalt
	if nameSalt, ok := migrationNameSalts[fullName]; ok {
		salt = nameSalt
	}
	return sha256.Sum256([]byte(fullName + salt))
}

const (
	migrationPRTitle           = "ci: migrate Mergify to maintenance-bot"
	migrationConfigPRTitle     = "ci: migrate deprecated maintenance-bot config syntax"
	legacyMigrationPRTitle     = "Migrate .github/mergify.yml to .github/maintenance-bot.yaml"
	previousMigrationPRTitle   = "ci: migrate .github/mergify.yml to .github/maintenance-bot.yaml"
	migrationUnavailableReason = "repository does not allow pull requests"
)

var defaultMigrationStart = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

type permanentMigrationError struct {
	err error
}

func (e *permanentMigrationError) Error() string { return e.err.Error() }
func (e *permanentMigrationError) Unwrap() error { return e.err }

func permanentMigration(err error) error {
	return &permanentMigrationError{err: err}
}

func isPermanentMigrationError(err error) bool {
	var target *permanentMigrationError
	return errors.As(err, &target)
}

func migrationStartFor(cfg Config) time.Time {
	if cfg.MigrationStart.IsZero() {
		return defaultMigrationStart
	}
	t := cfg.MigrationStart.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func migrationWeeksFor(cfg Config) int {
	if cfg.MigrationWeeks <= 0 {
		return 20
	}
	return cfg.MigrationWeeks
}

func migrationDueAt(fullName string, cfg Config) time.Time {
	sum := migrationHash(fullName)
	start := migrationStartFor(cfg)
	weeks := uint64(migrationWeeksFor(cfg))
	weekOffset := binary.BigEndian.Uint64(sum[0:8]) % weeks
	hourOffset := binary.BigEndian.Uint64(sum[8:16]) % 24
	return start.AddDate(0, 0, int(weekOffset)*7).Add(time.Duration(hourOffset) * time.Hour)
}

// InitializeMigrationState clears legacy persisted schedule timestamps. The
// migration due time is derived from the repository name at tick time.
func (e *Engine) InitializeMigrationState(ctx context.Context) error {
	if e.store == nil {
		return nil
	}
	repos, err := e.store.ListRepos(ctx)
	if err != nil {
		return err
	}
	for i := range repos {
		repo := &repos[i]
		if repo.MigrationState != migrationStateNotCreated || repo.MigrationError != "" || repo.MigrationNextAttemptAt == 0 {
			continue
		}
		repo.MigrationNextAttemptAt = 0
		if err := e.store.UpdateRepoMigration(ctx, *repo); err != nil {
			return err
		}
	}
	return nil
}

func migrationCandidateDue(repo store.Repo, now time.Time, cfg Config) bool {
	switch repo.MigrationState {
	case migrationStateCreating:
		return repo.MigrationNextAttemptAt <= now.Unix()
	case "", migrationStateNotCreated:
		if repo.MigrationError != "" || repo.MigrationNextAttemptAt != 0 {
			return repo.MigrationNextAttemptAt <= now.Unix()
		}
		return !now.Before(migrationDueAt(repo.FullName, cfg))
	default:
		return false
	}
}

func (e *Engine) RunMigrationTick(ctx context.Context, now time.Time, cfg Config) error {
	if e.store == nil || !cfg.AutoMigrate {
		return nil
	}
	if err := e.InitializeMigrationState(ctx); err != nil {
		return err
	}
	var firstErr error
	checks, err := e.store.ListReposDueForMigrationCheck(ctx, now.Unix(), 10)
	if err != nil {
		return err
	}
	for _, repo := range checks {
		if err := e.refreshMigrationPR(ctx, repo, now); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", repo.MigrationPRNumber).Msg("refresh migration pull request state failed")
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	due, err := e.store.ListReposForMigrationCreate(ctx)
	if err != nil {
		return err
	}
	for _, candidate := range due {
		if !migrationCandidateDue(candidate, now, cfg) {
			continue
		}
		unlock, err := e.lockRepo(ctx, candidate.FullName)
		if err != nil {
			if errors.Is(err, ErrRepoLocked) {
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		fresh, err := e.store.GetRepo(ctx, candidate.FullName)
		if err != nil {
			unlock()
			if !errors.Is(err, store.ErrNotFound) && firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !migrationCandidateDue(*fresh, now, cfg) {
			unlock()
			continue
		}
		if err := e.attemptMigration(ctx, fresh, now, cfg); err != nil {
			log.Warn().Err(err).Str("repo", fresh.FullName).Msg("automatic migration attempt failed")
			if firstErr == nil {
				firstErr = err
			}
		}
		unlock()
	}
	return firstErr
}

func (e *Engine) attemptMigration(ctx context.Context, repo *store.Repo, now time.Time, cfg Config) error {
	if err := e.setMigrationState(ctx, repo, migrationStateCreating, "", now.Add(migrationCreateLease)); err != nil {
		return err
	}
	fail := func(err error) error {
		return e.recordMigrationFailure(ctx, repo, now, err)
	}
	cp, err := e.getClients(repo.InstallationID)
	if err != nil {
		return fail(err)
	}
	rest := cp.rest
	allowed, err := repositoryAllowsPullRequests(ctx, rest, repo.Owner, repo.Name)
	if err != nil {
		return fail(err)
	}
	if !allowed {
		return e.markMigrationSkipped(ctx, repo, migrationStateSkipped, now, migrationUnavailableReason)
	}
	defaultBranch := repo.DefaultBranch
	if defaultBranch == "" {
		defaultBranch = "master"
	}
	for _, branch := range []string{migrationBranch, migrationFallbackBranch} {
		existing, err := findOpenMigrationPR(ctx, rest, repo, branch)
		if err != nil {
			return fail(err)
		}
		if existing != nil {
			repo.MigrationState = migrationStateOpen
			repo.MigrationPRNumber = existing.GetNumber()
			repo.MigrationPRURL = existing.GetHTMLURL()
			repo.MigrationBranch = branch
			repo.MigrationNextAttemptAt = now.Add(migrationCheckInterval).Unix()
			repo.MigrationLastCheckedAt = now.Unix()
			repo.MigrationError = ""
			return e.store.UpdateRepoMigration(ctx, *repo)
		}
	}

	newFile, _, _, err := rest.Repositories.GetContents(ctx, repo.Owner, repo.Name, ".github/maintenance-bot.yaml", &github.RepositoryContentGetOptions{Ref: defaultBranch})
	if err != nil && !isNotFound(err) {
		return fail(err)
	}
	if newFile != nil {
		content, err := newFile.GetContent()
		if err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Msg("skip deprecated syntax migration: decode .github/maintenance-bot.yaml failed")
			return e.markMigrationSkipped(ctx, repo, migrationStateSkipped, now, "")
		}
		migrated, changed, err := migrate.MigrateDeprecated([]byte(content))
		if err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Msg("skip deprecated syntax migration: migrate .github/maintenance-bot.yaml failed")
			return e.markMigrationSkipped(ctx, repo, migrationStateSkipped, now, "")
		}
		if !changed {
			return e.markMigrationSkipped(ctx, repo, migrationStateSkipped, now, "")
		}
		branchInfo, _, err := rest.Repositories.GetBranch(ctx, repo.Owner, repo.Name, defaultBranch, 0)
		if err != nil {
			return fail(err)
		}
		baseSHA := branchInfo.GetCommit().GetSHA()
		if baseSHA == "" {
			return fail(permanentMigration(fmt.Errorf("default branch %s has no commit SHA", defaultBranch)))
		}
		branch, err := createMigrationBranch(ctx, rest, repo, baseSHA)
		if err != nil {
			return fail(err)
		}
		cleanupBranch := func() {
			deleteMigrationBranch(ctx, rest, repo, branch)
		}
		configSHA := newFile.GetSHA()
		if configSHA == "" {
			cleanupBranch()
			return fail(permanentMigration(fmt.Errorf(".github/maintenance-bot.yaml on %s has no SHA", defaultBranch)))
		}
		message := "Migrate deprecated maintenance-bot config condition syntax"
		if _, _, err := rest.Repositories.UpdateFile(ctx, repo.Owner, repo.Name, ".github/maintenance-bot.yaml", &github.RepositoryContentFileOptions{
			Message: &message,
			Content: migrated,
			SHA:     &configSHA,
			Branch:  &branch,
		}); err != nil {
			cleanupBranch()
			return fail(err)
		}
		title := migrationConfigPRTitle
		body := "This pull request updates `.github/maintenance-bot.yaml` to replace deprecated condition syntax with the current functional condition syntax, validated against the maintenance-bot configuration syntax."
		pr, _, err := rest.PullRequests.Create(ctx, repo.Owner, repo.Name, github.CreatePullRequest{
			Title: &title,
			Head:  branch,
			Base:  defaultBranch,
			Body:  &body,
		})
		if err != nil {
			cleanupBranch()
			return fail(err)
		}
		repo.MigrationState = migrationStateOpen
		repo.MigrationPRNumber = pr.GetNumber()
		repo.MigrationPRURL = pr.GetHTMLURL()
		repo.MigrationBranch = branch
		repo.MigrationCreatedAt = now.Unix()
		repo.MigrationNextAttemptAt = now.Add(migrationCheckInterval).Unix()
		repo.MigrationLastCheckedAt = now.Unix()
		repo.MigrationError = ""
		if err := e.store.UpdateRepoMigration(ctx, *repo); err != nil {
			return err
		}
		log.Info().Str("repo", repo.FullName).Str("branch", branch).Str("pr", repo.MigrationPRURL).Msg("deprecated config syntax migration pull request created")
		return nil
	}
	legacyFile, _, _, err := rest.Repositories.GetContents(ctx, repo.Owner, repo.Name, ".github/mergify.yml", &github.RepositoryContentGetOptions{Ref: defaultBranch})
	if err != nil {
		if isNotFound(err) {
			return e.markMigrationSkipped(ctx, repo, migrationStateSkipped, now, "")
		}
		return fail(err)
	}
	if legacyFile == nil {
		return e.markMigrationSkipped(ctx, repo, migrationStateSkipped, now, "")
	}
	legacySHA := legacyFile.GetSHA()
	repo.MigrationLegacySHA = legacySHA
	legacyContent, err := legacyFile.GetContent()
	if err != nil {
		return fail(permanentMigration(fmt.Errorf("decode .github/mergify.yml: %w", err)))
	}
	converted, err := migrate.Convert([]byte(legacyContent))
	if err != nil {
		return fail(permanentMigration(fmt.Errorf("convert .github/mergify.yml: %w", err)))
	}
	branchInfo, _, err := rest.Repositories.GetBranch(ctx, repo.Owner, repo.Name, defaultBranch, 0)
	if err != nil {
		return fail(err)
	}
	baseSHA := branchInfo.GetCommit().GetSHA()
	if baseSHA == "" {
		return fail(permanentMigration(fmt.Errorf("default branch %s has no commit SHA", defaultBranch)))
	}
	branch, err := createMigrationBranch(ctx, rest, repo, baseSHA)
	if err != nil {
		return fail(err)
	}
	cleanupBranch := func() {
		deleteMigrationBranch(ctx, rest, repo, branch)
	}
	message := "Add .github/maintenance-bot.yaml migrated from Mergify"
	if _, _, err := rest.Repositories.CreateFile(ctx, repo.Owner, repo.Name, ".github/maintenance-bot.yaml", &github.RepositoryContentFileOptions{
		Message: &message,
		Content: converted,
		Branch:  &branch,
	}); err != nil {
		cleanupBranch()
		return fail(err)
	}
	deleteMessage := "Remove .github/mergify.yml after migration"
	if _, _, err := rest.Repositories.DeleteFile(ctx, repo.Owner, repo.Name, ".github/mergify.yml", &github.RepositoryContentFileOptions{
		Message: &deleteMessage,
		SHA:     &legacySHA,
		Branch:  &branch,
	}); err != nil {
		cleanupBranch()
		return fail(err)
	}
	title := migrationPRTitle
	body := "This pull request adds `.github/maintenance-bot.yaml`, converted from `.github/mergify.yml` and validated against the maintenance-bot configuration syntax.\n\nThe old `.github/mergify.yml` is removed after migration."
	pr, _, err := rest.PullRequests.Create(ctx, repo.Owner, repo.Name, github.CreatePullRequest{
		Title: &title,
		Head:  branch,
		Base:  defaultBranch,
		Body:  &body,
	})
	if err != nil {
		cleanupBranch()
		return fail(err)
	}
	repo.MigrationState = migrationStateOpen
	repo.MigrationPRNumber = pr.GetNumber()
	repo.MigrationPRURL = pr.GetHTMLURL()
	repo.MigrationBranch = branch
	repo.MigrationLegacySHA = legacySHA
	repo.MigrationCreatedAt = now.Unix()
	repo.MigrationNextAttemptAt = now.Add(migrationCheckInterval).Unix()
	repo.MigrationLastCheckedAt = now.Unix()
	repo.MigrationError = ""
	if err := e.store.UpdateRepoMigration(ctx, *repo); err != nil {
		return err
	}
	log.Info().Str("repo", repo.FullName).Str("branch", branch).Str("pr", repo.MigrationPRURL).Msg("migration pull request created")
	return nil
}

func (e *Engine) setMigrationState(ctx context.Context, repo *store.Repo, state, errText string, next time.Time) error {
	repo.MigrationState = state
	repo.MigrationError = errText
	repo.MigrationNextAttemptAt = next.Unix()
	return e.store.UpdateRepoMigration(ctx, *repo)
}

func (e *Engine) markMigrationSkipped(ctx context.Context, repo *store.Repo, state string, now time.Time, reason string) error {
	repo.MigrationState = state
	repo.MigrationNextAttemptAt = 0
	repo.MigrationLastCheckedAt = now.Unix()
	repo.MigrationError = reason
	return e.store.UpdateRepoMigration(ctx, *repo)
}

func deleteMigrationBranch(ctx context.Context, rest *github.Client, repo *store.Repo, branch string) {
	if branch == "" {
		return
	}
	if _, err := rest.Git.DeleteRef(ctx, repo.Owner, repo.Name, "heads/"+branch); err != nil && !isNotFound(err) {
		log.Warn().Err(err).Str("repo", repo.FullName).Str("branch", branch).Msg("cleanup migration branch failed")
	}
}

func (e *Engine) recordMigrationFailure(ctx context.Context, repo *store.Repo, now time.Time, err error) error {
	repo.MigrationError = err.Error()
	repo.MigrationLastCheckedAt = now.Unix()
	if isPermanentMigrationError(err) {
		repo.MigrationState = migrationStateFailed
		repo.MigrationNextAttemptAt = 0
	} else {
		// Permission changes and transient GitHub errors should recover without
		// requiring manual state cleanup.
		repo.MigrationState = migrationStateNotCreated
		repo.MigrationNextAttemptAt = now.Add(migrationRetryDelay).Unix()
	}
	if updateErr := e.store.UpdateRepoMigration(ctx, *repo); updateErr != nil {
		return fmt.Errorf("%w (also failed to save migration state: %v)", err, updateErr)
	}
	return err
}

func (e *Engine) refreshMigrationPR(ctx context.Context, repo store.Repo, now time.Time) error {
	if repo.MigrationPRNumber <= 0 {
		repo.MigrationState = migrationStateFailed
		repo.MigrationNextAttemptAt = 0
		repo.MigrationLastCheckedAt = now.Unix()
		repo.MigrationError = "open migration state without pull request number"
		return e.store.UpdateRepoMigration(ctx, repo)
	}
	cp, err := e.getClients(repo.InstallationID)
	if err != nil {
		return err
	}
	allowed, err := repositoryAllowsPullRequests(ctx, cp.rest, repo.Owner, repo.Name)
	if err != nil {
		repo.MigrationLastCheckedAt = now.Unix()
		repo.MigrationError = err.Error()
		if isNotFound(err) {
			repo.MigrationState = migrationStateClosed
			repo.MigrationNextAttemptAt = 0
		} else {
			repo.MigrationNextAttemptAt = now.Add(migrationCheckInterval).Unix()
		}
		if updateErr := e.store.UpdateRepoMigration(ctx, repo); updateErr != nil {
			return updateErr
		}
		return err
	}
	if !allowed {
		deleteMigrationBranch(ctx, cp.rest, &repo, repo.MigrationBranch)
		return e.markMigrationSkipped(ctx, &repo, migrationStateSkipped, now, migrationUnavailableReason)
	}
	pr, _, err := cp.rest.PullRequests.Get(ctx, repo.Owner, repo.Name, repo.MigrationPRNumber)
	if err != nil {
		repo.MigrationLastCheckedAt = now.Unix()
		repo.MigrationError = err.Error()
		if isNotFound(err) {
			repo.MigrationState = migrationStateClosed
			repo.MigrationNextAttemptAt = 0
		} else {
			repo.MigrationNextAttemptAt = now.Add(migrationCheckInterval).Unix()
		}
		if updateErr := e.store.UpdateRepoMigration(ctx, repo); updateErr != nil {
			return updateErr
		}
		return err
	}
	repo.MigrationLastCheckedAt = now.Unix()
	repo.MigrationError = ""
	if pr.GetMerged() || pr.MergedAt != nil {
		repo.MigrationState = migrationStateMerged
		repo.MigrationNextAttemptAt = 0
	} else if pr.GetState() == "closed" {
		repo.MigrationState = migrationStateClosed
		repo.MigrationNextAttemptAt = 0
	} else {
		if pr.GetTitle() == legacyMigrationPRTitle || pr.GetTitle() == previousMigrationPRTitle {
			title := migrationPRTitle
			if _, _, err := cp.rest.PullRequests.Edit(ctx, repo.Owner, repo.Name, repo.MigrationPRNumber, &github.PullRequest{Title: &title}); err != nil {
				repo.MigrationState = migrationStateOpen
				repo.MigrationNextAttemptAt = now.Add(migrationCheckInterval).Unix()
				repo.MigrationError = fmt.Sprintf("update migration pull request title: %v", err)
				if updateErr := e.store.UpdateRepoMigration(ctx, repo); updateErr != nil {
					return updateErr
				}
				return err
			}
		}
		repo.MigrationState = migrationStateOpen
		repo.MigrationNextAttemptAt = now.Add(migrationCheckInterval).Unix()
	}
	return e.store.UpdateRepoMigration(ctx, repo)
}

func findOpenMigrationPR(ctx context.Context, rest *github.Client, repo *store.Repo, branch string) (*github.PullRequest, error) {
	prs, _, err := rest.PullRequests.List(ctx, repo.Owner, repo.Name, &github.PullRequestListOptions{
		State: "open",
		Head:  repo.Owner + ":" + branch,
	})
	if err != nil {
		return nil, fmt.Errorf("list migration pull requests %s/%s: %w", repo.Owner, repo.Name, err)
	}
	for _, pr := range prs {
		if pr.GetHead().GetRef() == branch {
			return pr, nil
		}
	}
	return nil, nil
}

func createMigrationBranch(ctx context.Context, rest *github.Client, repo *store.Repo, baseSHA string) (string, error) {
	var lastErr error
	for _, branch := range []string{migrationBranch, migrationFallbackBranch} {
		if _, _, err := rest.Git.GetRef(ctx, repo.Owner, repo.Name, "heads/"+branch); err == nil {
			lastErr = fmt.Errorf("branch %q already exists", branch)
			continue
		} else if !isNotFound(err) && isTransientGitHubError(err) {
			return "", err
		} else if err != nil && !isNotFound(err) {
			lastErr = err
			continue
		}
		if _, _, err := rest.Git.CreateRef(ctx, repo.Owner, repo.Name, github.CreateRef{
			Ref: "refs/heads/" + branch,
			SHA: baseSHA,
		}); err != nil {
			lastErr = err
			if isTransientGitHubError(err) {
				return "", err
			}
			continue
		}
		return branch, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no available migration branch name")
	}
	return "", permanentMigration(fmt.Errorf("create migration branch: %w", lastErr))
}

func (s *Server) RunMigrationScheduler(ctx context.Context) {
	if !s.cfg.AutoMigrate || s.store == nil || s.engine == nil {
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := s.engine.RunMigrationTick(ctx, time.Now(), s.cfg); err != nil {
			log.Warn().Err(err).Msg("migration scheduler tick failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
