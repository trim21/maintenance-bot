package bot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/go-githubapp/githubapp"
	"github.com/rs/zerolog/log"
	"github.com/shurcooL/githubv4"

	"github.com/trim21/errgo"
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
	sha       string
	path      string
	cfg       *rules.Config
	configErr *ConfigError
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
		return nil, errgo.Wrap(err, fmt.Sprintf("create installation client %d", installationID))
	}
	v4, err := e.clients.NewInstallationV4Client(installationID)
	if err != nil {
		return nil, errgo.Wrap(err, fmt.Sprintf("create installation graphql client %d", installationID))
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

func (e *Engine) loadConfig(ctx context.Context, rest *github.Client, repo *store.Repo) (*rules.Config, *ConfigError, error) {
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
		return cached.cfg, cached.configErr, nil
	}
	e.cfgMu.Unlock()

	var cfg *rules.Config
	var configErr *ConfigError
	var err error
	if sha != "" && e.store != nil {
		content, ok, cacheErr := e.store.GetConfigCache(ctx, repo.FullName, sha, e.configPath)
		if cacheErr != nil {
			log.Warn().Err(cacheErr).Str("repo", repo.FullName).Str("sha", sha).Msg("read config cache failed")
		} else if ok {
			cfg, configErr = parseConfigContent(content, fmt.Sprintf("parse cached config %s/%s@%s %s", repo.Owner, repo.Name, sha, e.configPath))
		}
	}

	if cfg == nil && configErr == nil && err == nil {
		ref := sha
		if ref == "" {
			ref = repo.DefaultBranch
			if ref == "" {
				ref = "master"
			}
		}
		content, fetchConfigErr, fetchErr := fetchConfigContent(ctx, rest, repo.Owner, repo.Name, ref, e.configPath)
		if fetchErr != nil {
			err = fetchErr
		} else if fetchConfigErr != nil {
			configErr = fetchConfigErr
		} else {
			cfg, configErr = parseConfigContent(content, fmt.Sprintf("parse config %s/%s %s", repo.Owner, repo.Name, e.configPath))
			if configErr == nil && sha != "" && e.store != nil {
				if putErr := e.store.PutConfigCache(ctx, repo.FullName, sha, e.configPath, content); putErr != nil {
					log.Warn().Err(putErr).Str("repo", repo.FullName).Str("sha", sha).Msg("save config cache failed")
				}
			}
		}
	}

	if err == nil && (configErr == nil || configErr.kind == ConfigErrorNotFound) {
		e.cfgMu.Lock()
		e.cfgCache[repo.FullName] = cachedConfig{sha: sha, path: e.configPath, cfg: cfg, configErr: configErr}
		e.cfgMu.Unlock()
	}
	return cfg, configErr, err
}

func parseConfigContent(content, context string) (*rules.Config, *ConfigError) {
	cfg, err := rules.ParseConfig([]byte(content))
	if err != nil {
		return nil, configInvalidError("%s: %v", context, err)
	}
	return cfg, nil
}

func (e *Engine) ProcessPR(ctx context.Context, repo *store.Repo, number int, newCommit bool) error {
	return e.processPR(ctx, repo, number, newCommit, true, time.Now())
}

type PRDebugResult struct {
	Config      *rules.Config
	State       *rules.PRState
	Evaluations []rules.RuleEvaluation
}

func (e *Engine) DebugPR(ctx context.Context, repo *store.Repo, number int) (*PRDebugResult, *ConfigError, error) {
	cp, err := e.getClients(repo.InstallationID)
	if err != nil {
		return nil, nil, err
	}
	cfg, configErr, err := e.loadConfig(ctx, cp.rest, repo)
	if err != nil {
		return nil, nil, err
	}
	if configErr != nil {
		return nil, configErr, nil
	}
	state, _, err := fetchPRState(ctx, cp.rest, cp.v4, cfg, repo.Owner, repo.Name, number)
	if err != nil {
		return nil, nil, err
	}
	return &PRDebugResult{
		Config:      cfg,
		State:       state,
		Evaluations: rules.EvaluateRules(cfg, state),
	}, nil, nil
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
			return synced, errgo.Wrap(err, fmt.Sprintf("list installation %d repositories", installationID))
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
	cfg, configErr, err := e.loadConfig(ctx, cp.rest, repo)
	if err != nil {
		return err
	}
	if configErr != nil {
		if configErr.kind != ConfigErrorNotFound {
			e.reportInvalidConfig(ctx, cp.rest, repo, number, configErr)
		}
		return nil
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
		return errgo.Wrap(err, fmt.Sprintf("get default branch %s/%s %s", repo.Owner, repo.Name, ref))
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
	cfg, configErr, err := e.loadConfig(ctx, cp.rest, repo)
	if err != nil {
		return err
	}
	if configErr != nil {
		if configErr.kind != ConfigErrorNotFound {
			e.reportInvalidConfig(ctx, cp.rest, repo, number, configErr)
		}
		return nil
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

func (e *Engine) reportInvalidConfig(ctx context.Context, rest *github.Client, repo *store.Repo, number int, configErr *ConfigError) {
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

	cfg, configErr, err := e.loadConfig(ctx, cp.rest, repo)
	if err != nil {
		return err
	}
	if configErr != nil {
		if configErr.kind == ConfigErrorNotFound {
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
					return checkErr
				}
			}
			return nil
		}
		e.reportInvalidConfig(ctx, cp.rest, repo, number, configErr)
		return nil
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
			return checkErr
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
					return errgo.Wrap(err, fmt.Sprintf("direct merge %s/%s#%d", owner, name, number))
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
