package bot

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/go-githubapp/githubapp"
	"github.com/rs/zerolog/log"
	"github.com/shurcooL/githubv4"

	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

const maxQueueLoopSteps = 50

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

type Engine struct {
	store      *store.Store
	clients    githubapp.ClientCreator
	configPath string

	cfgMu    sync.Mutex
	cfgCache map[string]cachedConfig

	clientMu    sync.Mutex
	clientCache map[int64]*clientPair
	tokenClient *clientPair

	locks sync.Map
}

func NewEngine(st *store.Store, clients githubapp.ClientCreator, configPath string) *Engine {
	return &Engine{
		store:       st,
		clients:     clients,
		configPath:  configPath,
		cfgCache:    make(map[string]cachedConfig),
		clientCache: make(map[int64]*clientPair),
	}
}

func (e *Engine) lockRepo(fullName string) func() {
	mu, _ := e.locks.LoadOrStore(fullName, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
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
				err = fmt.Errorf("parse cached config %s/%s@%s %s: %w", repo.Owner, repo.Name, sha, e.configPath, err)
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
				err = fmt.Errorf("parse config %s/%s %s: %w", repo.Owner, repo.Name, e.configPath, err)
			} else if sha != "" && e.store != nil {
				if putErr := e.store.PutConfigCache(ctx, repo.FullName, sha, e.configPath, content); putErr != nil {
					log.Warn().Err(putErr).Str("repo", repo.FullName).Str("sha", sha).Msg("save config cache failed")
				}
			}
		}
	}

	e.cfgMu.Lock()
	e.cfgCache[repo.FullName] = cachedConfig{sha: sha, path: e.configPath, cfg: cfg, err: err}
	e.cfgMu.Unlock()
	return cfg, err
}

func (e *Engine) ProcessPR(ctx context.Context, repo *store.Repo, number int, newCommit bool) error {
	return e.processPR(ctx, repo, number, newCommit, true)
}

func (e *Engine) processPR(ctx context.Context, repo *store.Repo, number int, newCommit bool, runQueues bool) error {
	unlock := e.lockRepo(repo.FullName)
	defer unlock()

	cp, err := e.getClients(repo.InstallationID)
	if err != nil {
		return err
	}
	cfg, err := e.loadConfig(ctx, cp.rest, repo)
	if errors.Is(err, ErrConfigNotFound) {
		log.Debug().Str("repo", repo.FullName).Str("path", e.configPath).Msg("config not found, skip")
		return nil
	}
	if err != nil {
		return err
	}

	owner, name := repo.Owner, repo.Name

	state, pr, err := fetchPRState(ctx, cp.rest, cp.v4, cfg, owner, name, number)
	if err != nil {
		return err
	}

	if state.Closed {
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
	if headSHA := pr.GetHead().GetSHA(); headSHA != "" {
		if err := checkPRConfig(ctx, cp.rest, owner, name, number, headSHA, e.configPath); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("check PR config failed")
		}
		title, summary := rules.RenderSummary(evaluated)
		if err := createSummaryCheck(ctx, cp.rest, owner, name, headSHA, title, summary); err != nil {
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

	if queueAction != nil {
		inserted, err := e.store.Enqueue(ctx, repo.FullName, queueAction.Name, number, time.Now())
		if err != nil {
			return err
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
	} else if mergeAction != nil {
		if state.Conflict || pr.Mergeable == nil || !*pr.Mergeable {
			log.Debug().
				Str("repo", repo.FullName).
				Int("pr", number).
				Bool("conflict", state.Conflict).
				Msg("rule matched but pull request is not mergeable yet")
		} else {
			method := mergeAction.Method
			if method == "" {
				method = "merge"
			}
			if err := mergePR(ctx, cp.rest, owner, name, number, method, pr.GetHead().GetSHA()); err != nil {
				log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("direct merge failed")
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
			}
		}
	}

	if runQueues {
		return e.processQueues(ctx, repo, cp, cfg)
	}
	return nil
}

func (e *Engine) processQueues(ctx context.Context, repo *store.Repo, cp *clientPair, cfg *rules.Config) error {
	names, err := e.store.ListQueueNames(ctx, repo.FullName)
	if err != nil {
		return err
	}
	for _, queueName := range names {
		if err := e.processQueue(ctx, repo, cp, cfg, queueName); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Str("queue", queueName).Msg("process queue failed")
		}
	}
	return nil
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

		if state.Closed {
			if err := e.store.Dequeue(ctx, repo.FullName, queueName, prNumber); err != nil {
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

		if matchedRule == nil {
			if fallbackRule == nil {
				if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, prNumber); err != nil {
					return err
				}
				continue
			}
			if state.Conflict {
				if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, prNumber); err != nil {
					return err
				}
				continue
			}
			checkNames := rules.CollectCheckNames(fallbackRule.Conditions)
			failed := false
			waiting := false
			for _, checkName := range checkNames {
				switch state.Checks[checkName] {
				case rules.CheckFailure:
					failed = true
				case rules.CheckPending, rules.CheckMissing, "":
					waiting = true
				}
			}
			if failed {
				if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, prNumber); err != nil {
					return err
				}
				continue
			}
			if waiting {
				return nil
			}
			if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, prNumber); err != nil {
				return err
			}
			continue
		}

		if state.Conflict {
			if err := e.dequeue(ctx, repo, cp, cfg, queueName, state, prNumber); err != nil {
				return err
			}
			continue
		}
		if state.CommitsBehind > 0 {
			if err := updatePRBranch(ctx, cp.rest, owner, name, prNumber, pr.GetHead().GetSHA()); err != nil {
				log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", prNumber).Msg("update pull request branch failed")
			} else {
				log.Info().Str("repo", repo.FullName).Int("pr", prNumber).Str("queue", queueName).Msg("updated pull request branch, waiting for checks")
			}
			return nil
		}
		if pr.Mergeable == nil || !*pr.Mergeable {
			return nil
		}

		method := qrule.EffectiveMergeMethod()
		if err := mergePR(ctx, cp.rest, owner, name, prNumber, method, pr.GetHead().GetSHA()); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", prNumber).Str("queue", queueName).Msg("queue merge failed")
			return nil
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
	}
	return nil
}

func (e *Engine) dequeue(ctx context.Context, repo *store.Repo, cp *clientPair, cfg *rules.Config, queueName string, state *rules.PRState, prNumber int) error {
	if err := e.store.Dequeue(ctx, repo.FullName, queueName, prNumber); err != nil {
		return err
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
	log.Info().Str("repo", repo.FullName).Int("pr", prNumber).Str("queue", queueName).Msg("pull request dequeued")
	return nil
}

func (e *Engine) Rescan(ctx context.Context, repo *store.Repo, synchronizedPR int) error {
	cp, err := e.getClients(repo.InstallationID)
	if err != nil {
		return err
	}
	numbers, err := listOpenPRNumbers(ctx, cp.rest, repo.Owner, repo.Name)
	if err != nil {
		return err
	}
	for _, number := range numbers {
		if err := e.processPR(ctx, repo, number, number == synchronizedPR, false); err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", number).Msg("rescan pull request failed")
		}
	}

	// Run queues once after all open PRs have been evaluated, so every
	// eligible PR is enqueued before the queue head is processed.
	unlock := e.lockRepo(repo.FullName)
	defer unlock()
	cfg, err := e.loadConfig(ctx, cp.rest, repo)
	if errors.Is(err, ErrConfigNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return e.processQueues(ctx, repo, cp, cfg)
}
