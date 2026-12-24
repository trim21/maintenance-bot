package bot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/go-github/v94/github"
	"github.com/palantir/go-githubapp/githubapp"
	"github.com/rs/zerolog/log"
	"github.com/shurcooL/githubv4"

	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

const (
	maxQueueLoopSteps = 50
	repoLockTTL       = 10 * time.Minute
	queueHeadPlanTTL  = 10 * time.Minute
)

var ErrRepoLocked = errors.New("repository is locked by another worker")

type clientPair struct {
	rest *github.Client
	v4   *githubv4.Client
}

type cachedConfig struct {
	sha  string
	path string
	cfg  *rules.Config
	err  error
}

type queuePlanKey struct {
	repo  string
	queue string
}

type queueHeadPlan struct {
	cfg             *rules.Config
	pr              int
	headSHA         string
	requiredChecks  map[string]struct{}
	waitingOnChecks bool
	updatedAt       time.Time
}

type Engine struct {
	store      *store.Store
	clients    githubapp.ClientCreator
	configPath string

	cfgMu    sync.Mutex
	cfgCache map[string]cachedConfig

	reqMu    sync.Mutex
	reqCache map[string]cachedRequirements

	queuePlanMu sync.Mutex
	queuePlans  map[queuePlanKey]queueHeadPlan

	clientMu    sync.Mutex
	clientCache map[int64]*clientPair
	tokenClient *clientPair

	locks     sync.Map
	lockOwner string
}

func NewEngine(st *store.Store, clients githubapp.ClientCreator, configPath string) *Engine {
	var random [8]byte
	_, _ = rand.Read(random[:])
	return &Engine{
		store:       st,
		clients:     clients,
		configPath:  configPath,
		cfgCache:    make(map[string]cachedConfig),
		reqCache:    make(map[string]cachedRequirements),
		queuePlans:  make(map[queuePlanKey]queueHeadPlan),
		clientCache: make(map[int64]*clientPair),
		lockOwner:   hex.EncodeToString(random[:]),
	}
}

func (e *Engine) lockRepo(ctx context.Context, fullName string) (func(), error) {
	if e.store != nil {
		acquired, err := e.store.AcquireRepoLock(ctx, fullName, e.lockOwner, repoLockTTL)
		if err != nil {
			return nil, err
		}
		if !acquired {
			return nil, ErrRepoLocked
		}
		return func() {
			if err := e.store.ReleaseRepoLock(context.Background(), fullName, e.lockOwner); err != nil {
				log.Warn().Err(err).Str("repo", fullName).Msg("release repository lock failed")
			}
		}, nil
	}
	mu, _ := e.locks.LoadOrStore(fullName, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock, nil
}

func (e *Engine) getClients(installationID int64) (*clientPair, error) {
	if e.tokenClient != nil {
		return e.tokenClient, nil
	}
	e.clientMu.Lock()
	defer e.clientMu.Unlock()
	if cp, ok := e.clientCache[installationID]; ok {
		return cp, nil
	}
	rest, err := e.clients.NewInstallationClient(installationID)
	if err != nil {
		return nil, fmt.Errorf("create installation client %d: %w", installationID, err)
	}
	v4, err := e.clients.NewInstallationV4Client(installationID)
	if err != nil {
		return nil, fmt.Errorf("create installation graphql client %d: %w", installationID, err)
	}
	cp := &clientPair{rest: rest, v4: v4}
	e.clientCache[installationID] = cp
	return cp, nil
}

func (e *Engine) InvalidateConfig(fullName string) {
	e.cfgMu.Lock()
	delete(e.cfgCache, fullName)
	e.cfgMu.Unlock()
	e.reqMu.Lock()
	clear(e.reqCache)
	e.reqMu.Unlock()
	e.queuePlanMu.Lock()
	for key := range e.queuePlans {
		if key.repo == fullName {
			delete(e.queuePlans, key)
		}
	}
	e.queuePlanMu.Unlock()
}

func (e *Engine) loadConfig(ctx context.Context, rest *github.Client, repo *store.Repo) (*rules.Config, error) {
	sha := repo.DefaultBranchSHA
	if sha == "" {
		ref := repo.DefaultBranch
		if ref == "" {
			ref = "master"
		}
		branch, _, err := rest.Repositories.GetBranch(ctx, repo.Owner, repo.Name, ref, 0)
		if err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Str("branch", ref).Msg("resolve default branch head")
		} else if branchSHA := branch.GetCommit().GetSHA(); branchSHA != "" {
			sha = branchSHA
			repo.DefaultBranchSHA = sha
			if e.store != nil {
				if err := e.store.UpdateRepoDefaultBranchSHA(ctx, repo.FullName, sha); err != nil {
					log.Warn().Err(err).Str("repo", repo.FullName).Msg("save default branch sha")
				}
			}
		}
	}

	e.cfgMu.Lock()
	if cached, ok := e.cfgCache[repo.FullName]; ok && cached.sha == sha && cached.path == e.configPath {
		e.cfgMu.Unlock()
		return cached.cfg, cached.err
	}
	e.cfgMu.Unlock()

	var cfg *rules.Config
	var err error
	if sha != "" && e.store != nil {
		content, ok, cacheErr := e.store.GetConfigCache(ctx, repo.FullName, sha, e.configPath)
		if cacheErr != nil {
			log.Warn().Err(cacheErr).Str("repo", repo.FullName).Str("sha", sha).Msg("read config cache failed")
		} else if ok {
			cfg, err = rules.ParseConfig([]byte(content))
			if err != nil {
				err = fmt.Errorf("%w: parse cached config %s/%s@%s %s: %w", ErrInvalidConfig, repo.Owner, repo.Name, sha, e.configPath, err)
			}
		}
	}

	if cfg == nil && err == nil {
		ref := sha
		if ref == "" {
			ref = repo.DefaultBranch
			if ref == "" {
				ref = "master"
			}
		}
		content, fetchErr := fetchConfigContent(ctx, rest, repo.Owner, repo.Name, ref, e.configPath)
		if fetchErr != nil {
			err = fetchErr
		} else {
			cfg, err = rules.ParseConfig([]byte(content))
			if err != nil {
				err = fmt.Errorf("%w: parse config %s/%s %s: %w", ErrInvalidConfig, repo.Owner, repo.Name, e.configPath, err)
			} else if sha != "" && e.store != nil {
				if putErr := e.store.PutConfigCache(ctx, repo.FullName, sha, e.configPath, content); putErr != nil {
					log.Warn().Err(putErr).Str("repo", repo.FullName).Str("sha", sha).Msg("save config cache failed")
				}
			}
		}
	}

	if err == nil || errors.Is(err, ErrConfigNotFound) {
		e.cfgMu.Lock()
		e.cfgCache[repo.FullName] = cachedConfig{sha: sha, path: e.configPath, cfg: cfg, err: err}
		e.cfgMu.Unlock()
	}
	return cfg, err
}

func (e *Engine) ProcessPR(ctx context.Context, repo *store.Repo, number int, newCommit bool) error {
	return e.processPR(ctx, repo, number, newCommit, true, time.Now())
}

type PRDebugResult struct {
	Config      *rules.Config
	State       *rules.PRState
	Evaluations []rules.RuleEvaluation
}

func (e *Engine) DebugPR(ctx context.Context, repo *store.Repo, number int) (*PRDebugResult, error) {
	cp, err := e.getClients(repo.InstallationID)
	if err != nil {
		return nil, err
	}
	cfg, err := e.loadConfig(ctx, cp.rest, repo)
	if err != nil {
		return nil, err
	}
	state, _, err := fetchPRState(ctx, cp.rest, cp.v4, cfg, repo.Owner, repo.Name, number)
	if err != nil {
		return nil, err
	}
	return &PRDebugResult{
		Config:      cfg,
		State:       state,
		Evaluations: rules.EvaluateRules(cfg, state),
	}, nil
}

func (e *Engine) SyncInstallation(ctx context.Context, installationID int64) ([]store.Repo, error) {
	cp, err := e.getClients(installationID)
	if err != nil {
		return nil, err
	}
	opts := &github.ListOptions{PerPage: 100}
	var synced []store.Repo
	for {
		result, resp, err := cp.rest.Apps.ListRepos(ctx, opts)
		if err != nil {
			return synced, fmt.Errorf("list installation %d repositories: %w", installationID, err)
		}
		if result != nil {
			for _, ghRepo := range result.Repositories {
				fullName := ghRepo.GetFullName()
				if fullName == "" {
					continue
				}
				owner := ghRepo.GetOwner().GetLogin()
				name := ghRepo.GetName()
				if owner == "" || name == "" {
					parts := strings.SplitN(fullName, "/", 2)
					if len(parts) == 2 {
						owner, name = parts[0], parts[1]
					}
				}
				defaultBranch := ghRepo.GetDefaultBranch()
				if defaultBranch == "" {
					defaultBranch = "master"
				}
				repo := store.Repo{
					FullName:       fullName,
					Owner:          owner,
					Name:           name,
					InstallationID: installationID,
					DefaultBranch:  defaultBranch,
				}
				if err := e.store.UpsertRepo(ctx, repo); err != nil {
					return synced, err
				}
				synced = append(synced, repo)
			}
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return synced, nil
}

func (e *Engine) RemoveRepos(ctx context.Context, fullNames []string) error {
	return e.store.DeleteRepos(ctx, fullNames)
}

func (e *Engine) RemoveInstallation(ctx context.Context, installationID int64) error {
	return e.store.DeleteReposByInstallation(ctx, installationID)
}

func (e *Engine) RequeuePR(ctx context.Context, repo *store.Repo, number int) error {
	cp, err := e.getClients(repo.InstallationID)
	if err != nil {
		return err
	}
	cfg, err := e.loadConfig(ctx, cp.rest, repo)
	if errors.Is(err, ErrConfigNotFound) {
		return nil
	}
	if errors.Is(err, ErrInvalidConfig) {
		e.reportInvalidConfig(ctx, cp.rest, repo, number, err)
		return nil
	}
	if err != nil {
		return err
	}
	state, _, err := fetchPRState(ctx, cp.rest, cp.v4, cfg, repo.Owner, repo.Name, number)
	if err != nil {
		return err
	}
	if cfg.MergeQueue.DequeuedLabel != "" && state.Labels[cfg.MergeQueue.DequeuedLabel] {
		if err := removeLabels(ctx, cp.rest, repo.Owner, repo.Name, number, []string{cfg.MergeQueue.DequeuedLabel}, state.Labels); err != nil {
			return err
		}
	}
	if err := e.store.ClearQueueBlock(ctx, repo.FullName, number); err != nil {
		log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("clear queue block failed")
	}
	return e.Rescan(ctx, repo, number, 0)
}

func (e *Engine) RefreshDefaultBranch(ctx context.Context, repo *store.Repo) error {
	cp, err := e.getClients(repo.InstallationID)
	if err != nil {
		return err
	}
	ref := repo.DefaultBranch
	if ref == "" {
		ref = "master"
	}
	branch, _, err := cp.rest.Repositories.GetBranch(ctx, repo.Owner, repo.Name, ref, 0)
	if err != nil {
		return fmt.Errorf("get default branch %s/%s %s: %w", repo.Owner, repo.Name, ref, err)
	}
	sha := branch.GetCommit().GetSHA()
	if sha == "" || sha == repo.DefaultBranchSHA {
		return nil
	}
	repo.DefaultBranchSHA = sha
	if err := e.store.UpdateRepoDefaultBranchSHA(ctx, repo.FullName, sha); err != nil {
		return err
	}
	e.InvalidateConfig(repo.FullName)
	return nil
}

func (e *Engine) DequeuePR(ctx context.Context, repo *store.Repo, number int) error {
	unlock, err := e.lockRepo(ctx, repo.FullName)
	if err != nil {
		return err
	}
	defer unlock()
	cp, err := e.getClients(repo.InstallationID)
	if err != nil {
		return err
	}
	cfg, err := e.loadConfig(ctx, cp.rest, repo)
	if errors.Is(err, ErrConfigNotFound) {
		return nil
	}
	if errors.Is(err, ErrInvalidConfig) {
		e.reportInvalidConfig(ctx, cp.rest, repo, number, err)
		return nil
	}
	if err != nil {
		return err
	}
	state, pr, err := fetchPRState(ctx, cp.rest, cp.v4, cfg, repo.Owner, repo.Name, number)
	if err != nil {
		return err
	}
	removed, err := e.removeFromQueues(ctx, repo, cp, cfg, pr, state, number, "Dequeued by maintainer command.")
	if err != nil {
		return err
	}
	if !removed {
		e.updateQueueCheck(ctx, cp.rest, repo, state.HeadSHA, "Not queued", "This pull request is not in a merge queue.", "neutral")
	}
	return nil
}

func (e *Engine) reportInvalidConfig(ctx context.Context, rest *github.Client, repo *store.Repo, number int, configErr error) {
	pr, _, err := rest.PullRequests.Get(ctx, repo.Owner, repo.Name, number)
	if err != nil {
		if !isNotFound(err) {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("get pull request for invalid config check failed")
		}
		return
	}
	headSHA := pr.GetHead().GetSHA()
	if headSHA == "" {
		return
	}
	removed := false
	if e.store != nil {
		entries, err := e.store.ListPRQueueEntries(ctx, repo.FullName, number)
		if err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("list PR queue entries failed")
		} else if len(entries) > 0 {
			if restored, rolledBack, rollbackErr := e.rollbackQueueEntries(ctx, rest, repo, pr, entries); rollbackErr != nil {
				log.Warn().Err(rollbackErr).Str("repo", repo.FullName).Int("pr", number).Msg("revert queue merge commit failed")
			} else if rolledBack {
				headSHA = restored
			}
			if err := e.store.RemovePR(ctx, repo.FullName, number); err != nil {
				log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("remove PR from queues failed")
			} else {
				removed = true
			}
		}
	}
	if err := upsertCheckRun(ctx, rest, e.store, repo.FullName, repo.Owner, repo.Name, headSHA, checkRunConfiguration,
		"Invalid configuration on default branch",
		fmt.Sprintf("`%s` on the default branch is not a valid maintenance-bot configuration:\n\n```\n%s\n```", e.configPath, configErr.Error()),
		"failure"); err != nil {
		log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("create invalid config check run failed")
	}
	if removed {
		e.updateQueueCheck(ctx, rest, repo, headSHA, "Removed from queue", "Configuration check failed.", "neutral")
	}
}

func (e *Engine) processPR(ctx context.Context, repo *store.Repo, number int, newCommit bool, runQueues bool, enqueuedAt time.Time) error {
	unlock, err := e.lockRepo(ctx, repo.FullName)
	if err != nil {
		return err
	}
	defer unlock()

	cp, err := e.getClients(repo.InstallationID)
	if err != nil {
		return err
	}
	owner, name := repo.Owner, repo.Name

	cfg, err := e.loadConfig(ctx, cp.rest, repo)
	if errors.Is(err, ErrConfigNotFound) {
		log.Debug().Str("repo", repo.FullName).Str("path", e.configPath).Msg("config not found, skip rule evaluation")
		// A repository may not have a config on its default branch yet. PRs that
		// introduce or modify the config still need configuration validation.
		pr, _, getErr := cp.rest.PullRequests.Get(ctx, owner, name, number)
		if getErr != nil {
			if !isNotFound(getErr) {
				log.Warn().Err(getErr).Str("repo", repo.FullName).Int("pr", number).Msg("get pull request for config check failed")
			}
			return nil
		}
		if headSHA := pr.GetHead().GetSHA(); headSHA != "" {
			if _, checkErr := checkPRConfig(ctx, cp.rest, e.store, repo.FullName, owner, name, number, headSHA, e.configPath); checkErr != nil {
				log.Warn().Err(checkErr).Str("repo", repo.FullName).Int("pr", number).Msg("check PR config failed")
			}
		}
		return nil
	}
	if err != nil {
		if errors.Is(err, ErrInvalidConfig) {
			e.reportInvalidConfig(ctx, cp.rest, repo, number, err)
			return nil
		}
		return err
	}

	state, pr, err := fetchPRState(ctx, cp.rest, cp.v4, cfg, owner, name, number)
	if err != nil {
		return err
	}

	if state.Closed {
		if entries, err := e.store.ListPRQueueEntries(ctx, repo.FullName, number); err != nil {
			return err
		} else if len(entries) > 0 {
			if restored, rolledBack, err := e.rollbackQueueEntries(ctx, cp.rest, repo, pr, entries); err != nil {
				return err
			} else if rolledBack {
				state.HeadSHA = restored
			}
		}
		if err := e.store.RemovePR(ctx, repo.FullName, number); err != nil {
			return err
		}
		if cfg.MergeQueue.QueuedLabel != "" && state.Labels[cfg.MergeQueue.QueuedLabel] {
			_ = removeLabels(ctx, cp.rest, owner, name, number, []string{cfg.MergeQueue.QueuedLabel}, state.Labels)
		}
		if runQueues {
			return e.processQueues(ctx, repo, cp, cfg)
		}
		return nil
	}

	if newCommit && cfg.MergeQueue.DequeuedLabel != "" && state.Labels[cfg.MergeQueue.DequeuedLabel] {
		if err := removeLabels(ctx, cp.rest, owner, name, number, []string{cfg.MergeQueue.DequeuedLabel}, state.Labels); err != nil {
			return err
		}
	}

	evaluated := rules.EvaluateRules(cfg, state)
	headSHA := pr.GetHead().GetSHA()
	configStatus := configCheckNotChanged
	if headSHA != "" {
		var checkErr error
		configStatus, checkErr = checkPRConfig(ctx, cp.rest, e.store, repo.FullName, owner, name, number, headSHA, e.configPath)
		if checkErr != nil {
			log.Warn().Err(checkErr).Str("repo", repo.FullName).Int("pr", number).Msg("check PR config failed")
		}
		title, summary := rules.RenderSummary(evaluated)
		if err := createSummaryCheck(ctx, cp.rest, e.store, repo.FullName, owner, name, headSHA, title, summary); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("create summary check run failed")
		}
	}

	// Label actions run on every evaluation. A matched rule applies add/remove/toggle;
	// an unmatched rule only removes its toggle labels, so toggle holds state.
	for _, item := range evaluated {
		la := item.Rule.Actions.Label
		if la == nil {
			continue
		}
		if !item.Result.Matched {
			if err := removeLabels(ctx, cp.rest, owner, name, number, la.Toggle, state.Labels); err != nil {
				return err
			}
			continue
		}
		if la.RemoveAll {
			all := make([]string, 0, len(state.Labels))
			for label := range state.Labels {
				all = append(all, label)
			}
			if err := removeLabels(ctx, cp.rest, owner, name, number, all, state.Labels); err != nil {
				return err
			}
		}
		if err := removeLabels(ctx, cp.rest, owner, name, number, la.Remove, state.Labels); err != nil {
			return err
		}
		if err := addLabels(ctx, cp.rest, owner, name, number, la.Add, state.Labels); err != nil {
			return err
		}
		if err := addLabels(ctx, cp.rest, owner, name, number, la.Toggle, state.Labels); err != nil {
			return err
		}
	}

	var queueAction *rules.QueueAction
	var mergeAction *rules.MergeAction
	for _, item := range evaluated {
		if !item.Result.Matched {
			continue
		}
		if item.Rule.Actions.Queue != nil && queueAction == nil {
			queueAction = item.Rule.Actions.Queue
		}
		if item.Rule.Actions.Merge != nil && mergeAction == nil {
			mergeAction = item.Rule.Actions.Merge
		}
		if item.Rule.Actions.Backport != nil {
			log.Warn().
				Str("repo", repo.FullName).
				Int("pr", number).
				Str("rule", item.Rule.Name).
				Msg("backport action is not implemented yet, skipping")
		}
	}

	blockedReason := ""
	if configStatus == configCheckInvalid {
		blockedReason = "Configuration check failed; fix `.github/maintenance-bot.yaml` before merging."
	}
	if blockedReason == "" && state.Draft {
		blockedReason = "Pull request is a draft."
	}
	var requirements branchRequirements
	if blockedReason == "" && (queueAction != nil || mergeAction != nil) {
		req, reqErr := e.getBranchRequirements(ctx, cp.rest, repo, state.BaseBranch)
		if reqErr != nil {
			log.Warn().Err(reqErr).Str("repo", repo.FullName).Str("branch", state.BaseBranch).Msg("read branch requirements failed")
		}
		requirements = req
		blockedReason = branchRequirementBlockers(state, req)
	}

	if queueAction != nil {
		if blockedReason != "" {
			if err := e.store.ClearQueueBlock(ctx, repo.FullName, number); err != nil {
				log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("clear queue block failed")
			}
			removed, err := e.removeFromQueues(ctx, repo, cp, cfg, pr, state, number, blockedReason)
			if err != nil {
				return err
			}
			if !removed {
				e.updateQueueCheck(ctx, cp.rest, repo, headSHA, "Not queued", blockedReason, "neutral")
			}
		} else {
			blockedByRecord := false
			if block, ok, err := e.store.GetQueueBlock(ctx, repo.FullName, number); err != nil {
				log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("read queue block failed")
			} else if ok {
				if block.HeadSHA == headSHA {
					blockedByRecord = true
					e.updateQueueCheck(ctx, cp.rest, repo, headSHA, "Blocked", block.Reason, "neutral")
				} else if err := e.store.ClearQueueBlock(ctx, repo.FullName, number); err != nil {
					log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("clear stale queue block failed")
				}
			}
			if !blockedByRecord {
				inserted, err := e.store.Enqueue(ctx, repo.FullName, queueAction.Name, number, enqueuedAt, headSHA)
				if err != nil {
					return err
				}
				if err := e.store.ClearQueueBlock(ctx, repo.FullName, number); err != nil {
					log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("clear queue block failed")
				}
				if inserted {
					log.Info().
						Str("repo", repo.FullName).
						Int("pr", number).
						Str("queue", queueAction.Name).
						Msg("pull request enqueued")
				}
				mq := cfg.MergeQueue
				if mq.DequeuedLabel != "" {
					if err := removeLabels(ctx, cp.rest, owner, name, number, []string{mq.DequeuedLabel}, state.Labels); err != nil {
						return err
					}
				}
				if mq.QueuedLabel != "" {
					if err := addLabels(ctx, cp.rest, owner, name, number, []string{mq.QueuedLabel}, state.Labels); err != nil {
						return err
					}
				}
				position := e.queuePosition(ctx, repo.FullName, queueAction.Name, number)
				summary := fmt.Sprintf("Queued in `%s`", queueAction.Name)
				if position != "" {
					summary += fmt.Sprintf(" at position %s", position)
				}
				e.updateQueueCheck(ctx, cp.rest, repo, headSHA, "Queued", summary+".", "neutral")
			}
		}
	} else if mergeAction != nil {
		switch {
		case blockedReason != "":
			log.Debug().
				Str("repo", repo.FullName).
				Int("pr", number).
				Str("reason", blockedReason).
				Msg("rule matched but pull request is blocked")
			e.updateQueueCheck(ctx, cp.rest, repo, headSHA, "Not merged", blockedReason, "neutral")
		case state.Conflict || pr.Mergeable == nil || !*pr.Mergeable:
			log.Debug().
				Str("repo", repo.FullName).
				Int("pr", number).
				Bool("conflict", state.Conflict).
				Msg("rule matched but pull request is not mergeable yet")
			e.updateQueueCheck(ctx, cp.rest, repo, headSHA, "Waiting for mergeability", "Pull request is not currently mergeable.", "neutral")
		default:
			method, methodErr := resolveMergeMethod(mergeAction.Method, requirements)
			if methodErr != nil {
				log.Warn().Err(methodErr).Str("repo", repo.FullName).Int("pr", number).Msg("cannot merge pull request")
				e.updateQueueCheck(ctx, cp.rest, repo, headSHA, "Not merged", methodErr.Error(), "neutral")
			} else if err := mergePR(ctx, cp.rest, owner, name, number, method, headSHA); err != nil {
				log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("direct merge failed")
				e.updateQueueCheck(ctx, cp.rest, repo, headSHA, "Merge failed", err.Error(), "neutral")
				if isTransientGitHubError(err) {
					return fmt.Errorf("direct merge %s/%s#%d: %w", owner, name, number, err)
				}
			} else {
				log.Info().
					Str("repo", repo.FullName).
					Int("pr", number).
					Str("method", method).
					Msg("pull request merged")
				if err := e.store.RemovePR(ctx, repo.FullName, number); err != nil {
					return err
				}
				if cfg.MergeQueue.QueuedLabel != "" && state.Labels[cfg.MergeQueue.QueuedLabel] {
					_ = removeLabels(ctx, cp.rest, owner, name, number, []string{cfg.MergeQueue.QueuedLabel}, state.Labels)
				}
				e.updateQueueCheck(ctx, cp.rest, repo, headSHA, "Merged", fmt.Sprintf("Merged with merge method `%s`.", method), "neutral")
			}
		}
	} else if headSHA != "" {
		if e.store != nil {
			if err := e.store.ClearQueueBlock(ctx, repo.FullName, number); err != nil {
				log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("clear queue block failed")
			}
		}
		e.updateQueueCheck(ctx, cp.rest, repo, headSHA, "Not queued", "No matching rule with a queue action or direct merge action.", "neutral")
	}

	if runQueues {
		return e.processQueues(ctx, repo, cp, cfg)
	}
	return nil
}

func (e *Engine) updateQueueCheck(ctx context.Context, rest *github.Client, repo *store.Repo, headSHA, title, summary, conclusion string) {
	if headSHA == "" {
		return
	}
	if err := upsertCheckRun(ctx, rest, e.store, repo.FullName, repo.Owner, repo.Name, headSHA, checkRunMergeQueue, title, summary, conclusion); err != nil {
		log.Warn().Err(err).Str("repo", repo.FullName).Str("sha", headSHA).Msg("update merge queue check run failed")
	}
}

func (e *Engine) queuePosition(ctx context.Context, repoFullName, queue string, pr int) string {
	entries, err := e.store.ListQueueEntries(ctx, repoFullName, queue)
	if err != nil {
		return ""
	}
	for i, entry := range entries {
		if entry.PRNumber == pr {
			return fmt.Sprintf("%d of %d", i+1, len(entries))
		}
	}
	return ""
}

func isBotMergeCommit(ctx context.Context, rest *github.Client, owner, repo, headSHA, rollbackSHA string) (bool, error) {
	if rest == nil || headSHA == "" || rollbackSHA == "" {
		return true, nil
	}
	commit, _, err := rest.Git.GetCommit(ctx, owner, repo, headSHA)
	if err != nil {
		if isNotFound(err) {
			return true, nil
		}
		return false, err
	}
	if len(commit.Parents) < 2 {
		return false, nil
	}
	for _, parent := range commit.Parents {
		if parent.GetSHA() == rollbackSHA {
			return true, nil
		}
	}
	return false, nil
}

func (e *Engine) syncQueueEntryHead(ctx context.Context, rest *github.Client, repo *store.Repo, entry *store.QueueEntry, headSHA string) error {
	if entry.RollbackSHA == "" {
		return nil
	}
	switch {
	case entry.MergeHeadSHA == "":
		if headSHA == "" || headSHA == entry.RollbackSHA {
			return nil
		}
		isMerge, err := isBotMergeCommit(ctx, rest, repo.Owner, repo.Name, headSHA, entry.RollbackSHA)
		if err != nil {
			return err
		}
		if !isMerge {
			entry.RollbackSHA = ""
			entry.MergeHeadSHA = ""
			return e.store.SetQueueEntryRollback(ctx, repo.FullName, entry.QueueName, entry.PRNumber, "", "")
		}
		entry.MergeHeadSHA = headSHA
		if err := e.store.SetQueueEntryRollback(ctx, repo.FullName, entry.QueueName, entry.PRNumber, entry.RollbackSHA, entry.MergeHeadSHA); err != nil {
			return err
		}
	case headSHA != "" && headSHA != entry.MergeHeadSHA:
		entry.RollbackSHA = ""
		entry.MergeHeadSHA = ""
		if err := e.store.SetQueueEntryRollback(ctx, repo.FullName, entry.QueueName, entry.PRNumber, "", ""); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) rollbackQueueEntries(ctx context.Context, rest *github.Client, repo *store.Repo, pr *github.PullRequest, entries []store.QueueEntry) (string, bool, error) {
	if pr == nil || pr.GetMerged() {
		return "", false, nil
	}
	headSHA := pr.GetHead().GetSHA()
	headBranch := pr.GetHead().GetRef()
	headRepo := pr.GetHead().GetRepo().GetFullName()
	if headRepo != "" && !strings.EqualFold(headRepo, repo.FullName) {
		for _, entry := range entries {
			if entry.RollbackSHA != "" {
				log.Warn().
					Str("repo", repo.FullName).
					Int("pr", entry.PRNumber).
					Str("head_repo", headRepo).
					Msg("skip reverting merge commit on fork pull request branch")
				break
			}
		}
		return "", false, nil
	}
	for _, entry := range entries {
		if entry.RollbackSHA == "" {
			continue
		}
		if entry.MergeHeadSHA == "" {
			if headSHA == "" || headSHA == entry.RollbackSHA {
				continue
			}
			isMerge, err := isBotMergeCommit(ctx, rest, repo.Owner, repo.Name, headSHA, entry.RollbackSHA)
			if err != nil {
				return "", false, err
			}
			if !isMerge {
				continue
			}
			entry.MergeHeadSHA = headSHA
		} else if headSHA != entry.MergeHeadSHA {
			continue
		}
		if headSHA == entry.RollbackSHA {
			continue
		}
		if headBranch == "" {
			return "", false, fmt.Errorf("revert merge commit %s/%s#%d: pull request head branch is empty", repo.Owner, repo.Name, entry.PRNumber)
		}
		force := true
		if _, _, err := rest.Git.UpdateRef(ctx, repo.Owner, repo.Name, "heads/"+headBranch, github.UpdateRef{
			SHA:   entry.RollbackSHA,
			Force: &force,
		}); err != nil {
			return "", false, fmt.Errorf("revert merge commit %s/%s#%d on branch %s to %s: %w", repo.Owner, repo.Name, entry.PRNumber, headBranch, entry.RollbackSHA, err)
		}
		log.Info().
			Str("repo", repo.FullName).
			Int("pr", entry.PRNumber).
			Str("branch", headBranch).
			Str("from", headSHA).
			Str("to", entry.RollbackSHA).
			Msg("reverted merge commit on pull request branch")
		return entry.RollbackSHA, true, nil
	}
	return "", false, nil
}

func (e *Engine) removeFromQueues(ctx context.Context, repo *store.Repo, cp *clientPair, cfg *rules.Config, pr *github.PullRequest, state *rules.PRState, prNumber int, reason string) (bool, error) {
	entries, err := e.store.ListPRQueueEntries(ctx, repo.FullName, prNumber)
	if err != nil {
		return false, err
	}
	if len(entries) == 0 {
		return false, nil
	}
	if restored, rolledBack, err := e.rollbackQueueEntries(ctx, cp.rest, repo, pr, entries); err != nil {
		return false, err
	} else if rolledBack {
		state.HeadSHA = restored
	}
	if err := e.store.RemovePR(ctx, repo.FullName, prNumber); err != nil {
		return false, err
	}
	if cfg.MergeQueue.QueuedLabel != "" && state.Labels[cfg.MergeQueue.QueuedLabel] {
		if err := removeLabels(ctx, cp.rest, repo.Owner, repo.Name, prNumber, []string{cfg.MergeQueue.QueuedLabel}, state.Labels); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", prNumber).Msg("failed to remove queued label")
		}
	}
	if cfg.MergeQueue.DequeuedLabel != "" {
		if err := addLabels(ctx, cp.rest, repo.Owner, repo.Name, prNumber, []string{cfg.MergeQueue.DequeuedLabel}, state.Labels); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", prNumber).Msg("failed to add dequeued label")
		}
	}
	e.updateQueueCheck(ctx, cp.rest, repo, state.HeadSHA, "Removed from queue", reason, "neutral")
	return true, nil
}

type queueHeadRef struct {
	pr int
}

type queueEventTarget struct {
	PR         int
	CheckOnly  bool
	CheckNames []string
	HeadSHA    string
}

type queueTriggerState struct {
	targets     []queueEventTarget
	beforeHeads map[string]queueHeadRef
	afterHeads  map[string]queueHeadRef
}

func buildQueueDecisions(trigger *queueTriggerState) map[string]*queueEventTarget {
	affects := make(map[string]*queueEventTarget)
	if trigger == nil {
		return affects
	}
	for _, target := range trigger.targets {
		if target.PR <= 0 {
			continue
		}
		for queueName, before := range trigger.beforeHeads {
			if before.pr != target.PR {
				continue
			}
			after, stillHead := trigger.afterHeads[queueName]
			eligible := stillHead && after.pr == target.PR &&
				target.CheckOnly && len(target.CheckNames) > 0 && target.HeadSHA != ""
			addQueueDecision(affects, queueName, target, eligible)
		}
		for queueName, after := range trigger.afterHeads {
			if after.pr != target.PR {
				continue
			}
			if before, wasHead := trigger.beforeHeads[queueName]; wasHead && before.pr == target.PR {
				continue
			}
			addQueueDecision(affects, queueName, target, false)
		}
	}
	return affects
}

func addQueueDecision(affects map[string]*queueEventTarget, queueName string, target queueEventTarget, eligible bool) {
	existing, ok := affects[queueName]
	if !ok {
		if !eligible {
			affects[queueName] = nil
			return
		}
		copied := target
		copied.CheckNames = mergeCheckNames(nil, target.CheckNames)
		affects[queueName] = &copied
		return
	}
	if existing == nil || !eligible || existing.PR != target.PR {
		affects[queueName] = nil
		return
	}
	existing.CheckOnly = existing.CheckOnly && target.CheckOnly
	existing.CheckNames = mergeCheckNames(existing.CheckNames, target.CheckNames)
	if existing.HeadSHA != target.HeadSHA {
		existing.HeadSHA = ""
	}
}

func (e *Engine) queuesToProcess(cfg *rules.Config, repoName string, affects map[string]*queueEventTarget) []string {
	names := make([]string, 0, len(affects))
	for queueName, target := range affects {
		if target == nil || e.queueHeadNeedsCheck(cfg, repoName, queueName, *target) {
			names = append(names, queueName)
		}
	}
	sort.Strings(names)
	return names
}

func (e *Engine) queueHeadNeedsCheck(cfg *rules.Config, repoName, queueName string, target queueEventTarget) bool {
	if !target.CheckOnly || len(target.CheckNames) == 0 || target.HeadSHA == "" {
		return true
	}
	plan, ok := e.getQueueHeadPlan(repoName, queueName)
	if !ok || plan.cfg != cfg || plan.pr != target.PR || plan.headSHA != target.HeadSHA ||
		!plan.waitingOnChecks || time.Since(plan.updatedAt) > queueHeadPlanTTL {
		return true
	}
	for _, name := range target.CheckNames {
		if _, ok := plan.requiredChecks[name]; ok {
			return true
		}
	}
	return false
}

func (e *Engine) getQueueHeadPlan(repoName, queueName string) (queueHeadPlan, bool) {
	e.queuePlanMu.Lock()
	defer e.queuePlanMu.Unlock()
	plan, ok := e.queuePlans[queuePlanKey{repo: repoName, queue: queueName}]
	return plan, ok
}

func (e *Engine) markQueueHeadWaitingChecks(repoName, queueName string, pr int, headSHA string) {
	e.queuePlanMu.Lock()
	defer e.queuePlanMu.Unlock()
	key := queuePlanKey{repo: repoName, queue: queueName}
	plan, ok := e.queuePlans[key]
	if !ok || plan.pr != pr || plan.headSHA != headSHA {
		return
	}
	plan.waitingOnChecks = true
	e.queuePlans[key] = plan
}

func (e *Engine) clearQueueHeadPlan(repoName, queueName string) {
	e.queuePlanMu.Lock()
	delete(e.queuePlans, queuePlanKey{repo: repoName, queue: queueName})
	e.queuePlanMu.Unlock()
}

func (e *Engine) recordQueueHeadPlan(repoName, queueName string, cfg *rules.Config, pr int, state *rules.PRState, requirements branchRequirements, requirementsKnown bool) {
	if cfg == nil || state == nil || !requirementsKnown {
		e.clearQueueHeadPlan(repoName, queueName)
		return
	}
	required := make(map[string]struct{})
	for _, rule := range cfg.PullRequestRules {
		if rule.Actions.Queue == nil || rule.Actions.Queue.Name != queueName {
			continue
		}
		for _, checkName := range rules.CollectCheckNames(rule.Conditions) {
			required[checkName] = struct{}{}
		}
	}
	for _, checkName := range requirements.RequiredStatusChecks {
		required[checkName] = struct{}{}
	}
	e.queuePlanMu.Lock()
	e.queuePlans[queuePlanKey{repo: repoName, queue: queueName}] = queueHeadPlan{
		cfg:            cfg,
		pr:             pr,
		headSHA:        state.HeadSHA,
		requiredChecks: required,
		updatedAt:      time.Now(),
	}
	e.queuePlanMu.Unlock()
}

func (e *Engine) snapshotQueueHeads(ctx context.Context, repo *store.Repo) (map[string]queueHeadRef, error) {
	heads, err := e.store.ListQueueHeads(ctx, repo.FullName)
	if err != nil {
		return nil, err
	}
	refs := make(map[string]queueHeadRef, len(heads))
	for _, head := range heads {
		refs[head.QueueName] = queueHeadRef{pr: head.PRNumber}
	}
	return refs, nil
}

func (e *Engine) processQueues(ctx context.Context, repo *store.Repo, cp *clientPair, cfg *rules.Config) error {
	names, err := e.store.ListQueueNames(ctx, repo.FullName)
	if err != nil {
		return err
	}
	return e.processQueueNames(ctx, repo, cp, cfg, names)
}

func (e *Engine) processQueueNames(ctx context.Context, repo *store.Repo, cp *clientPair, cfg *rules.Config, names []string) error {
	var firstErr error
	for _, queueName := range names {
		if err := e.processQueue(ctx, repo, cp, cfg, queueName); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Str("queue", queueName).Msg("process queue failed")
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (e *Engine) processQueue(ctx context.Context, repo *store.Repo, cp *clientPair, cfg *rules.Config, queueName string) error {
	owner, name := repo.Owner, repo.Name
	qrule, _ := cfg.QueueRule(queueName)

	for step := 0; step < maxQueueLoopSteps; step++ {
		entries, err := e.store.ListQueueEntries(ctx, repo.FullName, queueName)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			e.clearQueueHeadPlan(repo.FullName, queueName)
			return nil
		}
		entry := entries[0]
		prNumber := entry.PRNumber

		state, pr, err := fetchPRState(ctx, cp.rest, cp.v4, cfg, owner, name, prNumber)
		if err != nil {
			if isNotFound(err) {
				if err := e.store.Dequeue(ctx, repo.FullName, queueName, prNumber); err != nil {
					return err
				}
				continue
			}
			return err
		}
		if err := e.syncQueueEntryHead(ctx, cp.rest, repo, &entry, state.HeadSHA); err != nil {
			return err
		}

		if state.Closed {
			if restored, rolledBack, err := e.rollbackQueueEntries(ctx, cp.rest, repo, pr, []store.QueueEntry{entry}); err != nil {
				return err
			} else if rolledBack {
				state.HeadSHA = restored
			}
			if err := e.store.Dequeue(ctx, repo.FullName, queueName, prNumber); err != nil {
				return err
			}
			e.updateQueueCheck(ctx, cp.rest, repo, state.HeadSHA, "Removed from queue", "Pull request was closed.", "neutral")
			continue
		}

		if state.Draft {
			if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, pr, entry, prNumber, "Pull request is a draft.", true); err != nil {
				return err
			}
			continue
		}

		configStatus, checkErr := checkPRConfig(ctx, cp.rest, e.store, repo.FullName, owner, name, prNumber, state.HeadSHA, e.configPath)
		if checkErr != nil {
			log.Warn().Err(checkErr).Str("repo", repo.FullName).Int("pr", prNumber).Msg("check PR config failed")
		}
		if configStatus == configCheckInvalid {
			if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, pr, entry, prNumber, "Configuration check failed.", true); err != nil {
				return err
			}
			continue
		}

		requirements, reqErr := e.getBranchRequirements(ctx, cp.rest, repo, state.BaseBranch)
		if reqErr != nil {
			log.Warn().Err(reqErr).Str("repo", repo.FullName).Str("branch", state.BaseBranch).Msg("read branch requirements failed")
		}
		e.recordQueueHeadPlan(repo.FullName, queueName, cfg, prNumber, state, requirements, reqErr == nil || isNotFound(reqErr))
		if reason := branchRequirementBlockers(state, requirements); reason != "" {
			if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, pr, entry, prNumber, reason, true); err != nil {
				return err
			}
			continue
		}

		var matchedRule *rules.PullRequestRule
		var fallbackRule *rules.PullRequestRule
		for i := range cfg.PullRequestRules {
			rule := &cfg.PullRequestRules[i]
			if rule.Actions.Queue == nil || rule.Actions.Queue.Name != queueName {
				continue
			}
			if fallbackRule == nil {
				fallbackRule = rule
			}
			if rule.Conditions.Evaluate(state) {
				matchedRule = rule
				break
			}
		}

		if state.Conflict {
			if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, pr, entry, prNumber, "Pull request has conflicts.", false); err != nil {
				return err
			}
			continue
		}

		if matchedRule == nil {
			if fallbackRule == nil {
				if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, pr, entry, prNumber, "No rule for this queue matches anymore.", false); err != nil {
					return err
				}
				continue
			}
			checkNames := rules.CollectCheckNames(fallbackRule.Conditions)
			var failedChecks, waitingChecks []string
			for _, checkName := range checkNames {
				if state.HasCheckState(checkName, rules.CheckSuccess) {
					continue
				}
				if state.HasCheckState(checkName, rules.CheckFailure) {
					failedChecks = append(failedChecks, checkName)
					continue
				}
				if state.HasCheckState(checkName, rules.CheckPending) || state.HasCheckState(checkName, rules.CheckMissing) {
					waitingChecks = append(waitingChecks, checkName)
				}
			}
			if len(failedChecks) > 0 {
				reason := fmt.Sprintf("Checks failed: %s.", strings.Join(failedChecks, ", "))
				if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, pr, entry, prNumber, reason, true); err != nil {
					return err
				}
				continue
			}
			if len(waitingChecks) > 0 {
				e.markQueueHeadWaitingChecks(repo.FullName, queueName, prNumber, state.HeadSHA)
				e.updateQueueCheck(ctx, cp.rest, repo, state.HeadSHA, "Waiting for checks", fmt.Sprintf("Waiting for checks: %s.", strings.Join(waitingChecks, ", ")), "neutral")
				return nil
			}
			if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, pr, entry, prNumber, "Queue conditions are not satisfied.", false); err != nil {
				return err
			}
			continue
		}

		if state.CommitsBehind > 0 {
			rollbackSHA := entry.RollbackSHA
			if rollbackSHA == "" {
				rollbackSHA = state.HeadSHA
			}
			if err := e.store.SetQueueEntryRollback(ctx, repo.FullName, queueName, prNumber, rollbackSHA, ""); err != nil {
				return err
			}
			entry.RollbackSHA = rollbackSHA
			entry.MergeHeadSHA = ""
			if err := updatePRBranch(ctx, cp.rest, owner, name, prNumber, state.HeadSHA); err != nil {
				log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", prNumber).Msg("update pull request branch failed")
				if isTransientGitHubError(err) {
					e.updateQueueCheck(ctx, cp.rest, repo, state.HeadSHA, "Updating branch", fmt.Sprintf("Failed to update branch, will retry: %v", err), "neutral")
					return fmt.Errorf("update branch %s/%s#%d: %w", repo.Owner, repo.Name, prNumber, err)
				}
				if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, pr, entry, prNumber, fmt.Sprintf("Failed to update branch: %v", err), false); err != nil {
					return err
				}
				continue
			}
			if latest, _, getErr := cp.rest.PullRequests.Get(ctx, owner, name, prNumber); getErr == nil {
				if newHead := latest.GetHead().GetSHA(); newHead != "" && newHead != state.HeadSHA {
					if err := e.store.SetQueueEntryRollback(ctx, repo.FullName, queueName, prNumber, rollbackSHA, newHead); err != nil {
						return err
					}
					entry.MergeHeadSHA = newHead
				}
			}
			log.Info().Str("repo", repo.FullName).Int("pr", prNumber).Str("queue", queueName).Msg("updated pull request branch, waiting for checks")
			e.updateQueueCheck(ctx, cp.rest, repo, state.HeadSHA, "Updating branch", "Merged base branch into the pull request branch; waiting for checks.", "neutral")
			return nil
		}
		if pr.Mergeable == nil || !*pr.Mergeable {
			e.updateQueueCheck(ctx, cp.rest, repo, state.HeadSHA, "Waiting for mergeability", "GitHub has not confirmed that the pull request is mergeable yet.", "neutral")
			return nil
		}

		method, methodErr := resolveMergeMethod(qrule.MergeMethod, requirements)
		if methodErr != nil {
			log.Warn().Err(methodErr).Str("repo", repo.FullName).Int("pr", prNumber).Str("queue", queueName).Msg("cannot resolve merge method")
			if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, pr, entry, prNumber, methodErr.Error(), true); err != nil {
				return err
			}
			continue
		}
		if err := mergePR(ctx, cp.rest, owner, name, prNumber, method, state.HeadSHA); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", prNumber).Str("queue", queueName).Msg("queue merge failed")
			if isTransientGitHubError(err) {
				e.updateQueueCheck(ctx, cp.rest, repo, state.HeadSHA, "Merge retry pending", fmt.Sprintf("Merge API error, will retry: %v", err), "neutral")
				return fmt.Errorf("merge %s/%s#%d: %w", repo.Owner, repo.Name, prNumber, err)
			}
			if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, pr, entry, prNumber, fmt.Sprintf("Merge failed: %v", err), true); err != nil {
				return err
			}
			continue
		}
		log.Info().
			Str("repo", repo.FullName).
			Int("pr", prNumber).
			Str("queue", queueName).
			Str("method", method).
			Msg("pull request merged from queue")
		if err := e.store.Dequeue(ctx, repo.FullName, queueName, prNumber); err != nil {
			return err
		}
		if cfg.MergeQueue.QueuedLabel != "" && state.Labels[cfg.MergeQueue.QueuedLabel] {
			if err := removeLabels(ctx, cp.rest, owner, name, prNumber, []string{cfg.MergeQueue.QueuedLabel}, state.Labels); err != nil {
				log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", prNumber).Msg("failed to remove queued label")
			}
		}
		e.updateQueueCheck(ctx, cp.rest, repo, state.HeadSHA, "Merged", fmt.Sprintf("Merged with merge method `%s`.", method), "neutral")
	}
	return nil
}

func (e *Engine) dequeue(ctx context.Context, repo *store.Repo, cp *clientPair, cfg *rules.Config, queueName string, state *rules.PRState, pr *github.PullRequest, entry store.QueueEntry, prNumber int, reason string, recordBlock bool) error {
	if restored, rolledBack, err := e.rollbackQueueEntries(ctx, cp.rest, repo, pr, []store.QueueEntry{entry}); err != nil {
		return err
	} else if rolledBack {
		state.HeadSHA = restored
	}
	if err := e.store.Dequeue(ctx, repo.FullName, queueName, prNumber); err != nil {
		return err
	}
	if recordBlock {
		if err := e.store.SetQueueBlock(ctx, repo.FullName, prNumber, state.HeadSHA, reason); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", prNumber).Msg("save queue block failed")
		}
	}
	if cfg.MergeQueue.QueuedLabel != "" && state.Labels[cfg.MergeQueue.QueuedLabel] {
		if err := removeLabels(ctx, cp.rest, repo.Owner, repo.Name, prNumber, []string{cfg.MergeQueue.QueuedLabel}, state.Labels); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", prNumber).Msg("failed to remove queued label")
		}
	}
	if cfg.MergeQueue.DequeuedLabel != "" {
		if err := addLabels(ctx, cp.rest, repo.Owner, repo.Name, prNumber, []string{cfg.MergeQueue.DequeuedLabel}, state.Labels); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", prNumber).Msg("failed to add dequeued label")
		}
	}
	log.Info().Str("repo", repo.FullName).Int("pr", prNumber).Str("queue", queueName).Str("reason", reason).Msg("pull request dequeued")
	summary := fmt.Sprintf("Removed from `%s`: %s", queueName, reason)
	e.updateQueueCheck(ctx, cp.rest, repo, state.HeadSHA, "Removed from queue", summary, "neutral")
	return nil
}

func buildScanOrder(numbers []int, focusPR int) []int {
	ordered := make([]int, 0, len(numbers)+1)
	if focusPR > 0 {
		ordered = append(ordered, focusPR)
	}
	for _, number := range numbers {
		if number != focusPR {
			ordered = append(ordered, number)
		}
	}
	return ordered
}

type RescanTarget struct {
	PR           int
	NewCommit    bool
	DiscoveredAt time.Time
	CheckOnly    bool
	CheckNames   []string
	HeadSHA      string
}

type RescanCommitTarget struct {
	SHA          string
	DiscoveredAt time.Time
	CheckNames   []string
}

type RescanOptions struct {
	FullRescan    bool
	Targets       []RescanTarget
	CommitTargets []RescanCommitTarget
	ConfigBaseSHA string
	DiscoveredAt  time.Time
}

func (e *Engine) Rescan(ctx context.Context, repo *store.Repo, focusPR, newCommitPR int) error {
	return e.RescanAt(ctx, repo, focusPR, newCommitPR, time.Now())
}

func (e *Engine) RescanAt(ctx context.Context, repo *store.Repo, focusPR, newCommitPR int, discoveredAt time.Time) error {
	if focusPR > 0 {
		return e.RescanWithOptions(ctx, repo, RescanOptions{
			Targets: []RescanTarget{{
				PR:           focusPR,
				NewCommit:    focusPR == newCommitPR,
				DiscoveredAt: discoveredAt,
			}},
			DiscoveredAt: discoveredAt,
		})
	}
	return e.RescanWithOptions(ctx, repo, RescanOptions{
		FullRescan:   true,
		DiscoveredAt: discoveredAt,
	})
}

func (e *Engine) RescanWithOptions(ctx context.Context, repo *store.Repo, opts RescanOptions) error {
	batchTime := opts.DiscoveredAt
	if batchTime.IsZero() {
		batchTime = time.Now()
	}
	cp, err := e.getClients(repo.InstallationID)
	if err != nil {
		return err
	}

	configUnchanged := false
	if opts.ConfigBaseSHA != "" && !opts.FullRescan {
		changed, err := e.defaultBranchConfigChanged(ctx, cp.rest, repo, opts.ConfigBaseSHA, repo.DefaultBranchSHA)
		if err != nil {
			return err
		}
		if changed {
			opts.FullRescan = true
		} else {
			configUnchanged = true
		}
	}
	hasPRTargets := len(opts.Targets) > 0 || len(opts.CommitTargets) > 0
	if !opts.FullRescan && len(opts.CommitTargets) > 0 {
		for _, target := range opts.CommitTargets {
			numbers, err := resolveCommitPRNumbers(ctx, cp.rest, repo, target.SHA)
			if err != nil {
				return err
			}
			at := target.DiscoveredAt
			if at.IsZero() {
				at = batchTime
			}
			for _, number := range numbers {
				opts.Targets = appendRescanTarget(opts.Targets, RescanTarget{
					PR:           number,
					DiscoveredAt: at,
					CheckOnly:    true,
					CheckNames:   target.CheckNames,
					HeadSHA:      target.SHA,
				})
			}
		}
	}
	if !opts.FullRescan && len(opts.Targets) == 0 {
		if !configUnchanged && hasPRTargets {
			return nil
		}
	}
	if e.store != nil {
		if err := e.store.TouchRepo(ctx, repo.FullName); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Msg("touch repo activity failed")
		}
	}
	if !opts.FullRescan && len(opts.Targets) == 0 {
		return e.finishRescanQueues(ctx, repo, cp, nil, nil)
	}

	var queueTrigger *queueTriggerState
	if !opts.FullRescan && e.store != nil {
		beforeHeads, err := e.snapshotQueueHeads(ctx, repo)
		if err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Msg("snapshot queue heads failed")
		} else {
			queueTrigger = &queueTriggerState{beforeHeads: beforeHeads}
		}
	}

	var firstErr error
	if opts.FullRescan {
		numbers, err := listOpenPRNumbers(ctx, cp.rest, repo.Owner, repo.Name)
		if err != nil {
			allowed, checkErr := repositoryAllowsPullRequests(ctx, cp.rest, repo.Owner, repo.Name)
			if checkErr != nil {
				log.Warn().Err(checkErr).Str("repo", repo.FullName).Msg("check repository pull request availability failed")
			} else if !allowed {
				log.Info().Str("repo", repo.FullName).Msg("skip rescan: repository does not allow pull requests")
				return nil
			}
			return err
		}
		newCommitPRs := make(map[int]bool, len(opts.Targets))
		for _, target := range opts.Targets {
			if target.PR > 0 && target.NewCommit {
				newCommitPRs[target.PR] = true
			}
		}
		for i, number := range buildScanOrder(numbers, 0) {
			enqueueAt := batchTime.Add(time.Duration(i))
			if err := e.processPR(ctx, repo, number, newCommitPRs[number], false, enqueueAt); err != nil {
				log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("rescan pull request failed")
				if firstErr == nil {
					firstErr = err
				}
			}
		}
	} else {
		for _, target := range mergeRescanTargets(opts.Targets) {
			if e.store != nil {
				if err := e.store.ClearQueueBlock(ctx, repo.FullName, target.PR); err != nil {
					log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", target.PR).Msg("clear queue block failed")
				}
			}
			at := target.DiscoveredAt
			if at.IsZero() {
				at = batchTime
			}
			if err := e.processPR(ctx, repo, target.PR, target.NewCommit, false, at); err != nil {
				log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", target.PR).Msg("rescan pull request failed")
				if firstErr == nil {
					firstErr = err
				}
			}
		}
	}
	if queueTrigger != nil {
		afterHeads, err := e.snapshotQueueHeads(ctx, repo)
		if err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Msg("snapshot queue heads failed")
			queueTrigger = nil
		} else {
			queueTrigger.afterHeads = afterHeads
			for _, target := range mergeRescanTargets(opts.Targets) {
				queueTrigger.targets = append(queueTrigger.targets, queueEventTarget{
					PR:         target.PR,
					CheckOnly:  target.CheckOnly,
					CheckNames: target.CheckNames,
					HeadSHA:    target.HeadSHA,
				})
			}
		}
	}
	return e.finishRescanQueues(ctx, repo, cp, firstErr, queueTrigger)
}

func appendRescanTarget(targets []RescanTarget, target RescanTarget) []RescanTarget {
	if target.PR <= 0 {
		return targets
	}
	target.CheckNames = mergeCheckNames(nil, target.CheckNames)
	for i := range targets {
		if targets[i].PR != target.PR {
			continue
		}
		if !target.DiscoveredAt.IsZero() && (targets[i].DiscoveredAt.IsZero() || target.DiscoveredAt.Before(targets[i].DiscoveredAt)) {
			targets[i].DiscoveredAt = target.DiscoveredAt
		}
		targets[i].NewCommit = targets[i].NewCommit || target.NewCommit
		targets[i].CheckNames = mergeCheckNames(targets[i].CheckNames, target.CheckNames)
		if targets[i].CheckOnly && target.CheckOnly {
			if targets[i].HeadSHA == "" {
				targets[i].HeadSHA = target.HeadSHA
			} else if target.HeadSHA == "" || targets[i].HeadSHA != target.HeadSHA {
				targets[i].HeadSHA = ""
			}
		} else {
			targets[i].CheckOnly = false
			targets[i].HeadSHA = ""
			targets[i].CheckNames = nil
		}
		return targets
	}
	return append(targets, target)
}

func mergeRescanTargets(targets []RescanTarget) []RescanTarget {
	merged := make([]RescanTarget, 0, len(targets))
	for _, target := range targets {
		merged = appendRescanTarget(merged, target)
	}
	sort.SliceStable(merged, func(i, j int) bool {
		if !merged[i].DiscoveredAt.Equal(merged[j].DiscoveredAt) {
			if merged[i].DiscoveredAt.IsZero() {
				return false
			}
			if merged[j].DiscoveredAt.IsZero() {
				return true
			}
			return merged[i].DiscoveredAt.Before(merged[j].DiscoveredAt)
		}
		return merged[i].PR < merged[j].PR
	})
	return merged
}

func resolveCommitPRNumbers(ctx context.Context, rest *github.Client, repo *store.Repo, sha string) ([]int, error) {
	if sha == "" {
		return nil, nil
	}
	opts := &github.ListOptions{PerPage: 100}
	seen := make(map[int]bool)
	var numbers []int
	for {
		prs, resp, err := rest.PullRequests.ListPullRequestsWithCommit(ctx, repo.Owner, repo.Name, sha, opts)
		if err != nil {
			if isNotFound(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("list pull requests for commit %s/%s@%s: %w", repo.Owner, repo.Name, sha, err)
		}
		for _, pr := range prs {
			if pr.GetState() != "open" {
				continue
			}
			number := pr.GetNumber()
			if number != 0 && !seen[number] {
				seen[number] = true
				numbers = append(numbers, number)
			}
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	sort.Ints(numbers)
	return numbers, nil
}

func (e *Engine) defaultBranchConfigChanged(ctx context.Context, rest *github.Client, repo *store.Repo, oldSHA, newSHA string) (bool, error) {
	if oldSHA == newSHA {
		return false, nil
	}
	if oldSHA == "" || newSHA == "" {
		return true, nil
	}
	oldContent, oldExists, err := e.readConfigAt(ctx, rest, repo, oldSHA)
	if err != nil {
		if errors.Is(err, ErrInvalidConfig) {
			return true, nil
		}
		return false, err
	}
	newContent, newExists, err := e.readConfigAt(ctx, rest, repo, newSHA)
	if err != nil {
		if errors.Is(err, ErrInvalidConfig) {
			return true, nil
		}
		return false, err
	}
	if oldExists != newExists {
		return true, nil
	}
	return oldExists && oldContent != newContent, nil
}

func (e *Engine) readConfigAt(ctx context.Context, rest *github.Client, repo *store.Repo, sha string) (string, bool, error) {
	if e.store != nil {
		content, ok, err := e.store.GetConfigCache(ctx, repo.FullName, sha, e.configPath)
		if err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Str("sha", sha).Msg("read config cache failed")
		} else if ok {
			return content, true, nil
		}
	}
	content, err := fetchConfigContent(ctx, rest, repo.Owner, repo.Name, sha, e.configPath)
	if errors.Is(err, ErrConfigNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if e.store != nil {
		if putErr := e.store.PutConfigCache(ctx, repo.FullName, sha, e.configPath, content); putErr != nil {
			log.Warn().Err(putErr).Str("repo", repo.FullName).Str("sha", sha).Msg("save config cache failed")
		}
	}
	return content, true, nil
}

func (e *Engine) finishRescanQueues(ctx context.Context, repo *store.Repo, cp *clientPair, firstErr error, trigger *queueTriggerState) error {
	var affects map[string]*queueEventTarget
	if trigger != nil {
		affects = buildQueueDecisions(trigger)
		if len(affects) == 0 {
			return firstErr
		}
	}
	// Run queues after the affected PRs have been evaluated, so every
	// eligible PR is enqueued before the queue head is processed.
	unlock, err := e.lockRepo(ctx, repo.FullName)
	if err != nil {
		return err
	}
	defer unlock()
	cfg, err := e.loadConfig(ctx, cp.rest, repo)
	if errors.Is(err, ErrConfigNotFound) {
		return firstErr
	}
	if err != nil {
		if errors.Is(err, ErrInvalidConfig) {
			return firstErr
		}
		if firstErr != nil {
			return firstErr
		}
		return err
	}
	if trigger == nil {
		if err := e.processQueues(ctx, repo, cp, cfg); err != nil && firstErr == nil {
			firstErr = err
		}
		return firstErr
	}
	names := e.queuesToProcess(cfg, repo.FullName, affects)
	if len(names) == 0 {
		return firstErr
	}
	if err := e.processQueueNames(ctx, repo, cp, cfg, names); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}
