package bot

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/rs/zerolog/log"
	"github.com/trim21/errgo"
	"github.com/trim21/maintenance-bot/internal/store"
)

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
			return nil, errgo.Wrap(err, fmt.Sprintf("list pull requests for commit %s/%s@%s", repo.Owner, repo.Name, sha))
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
	oldResult, oldConfigErr, err := e.readConfigAt(ctx, rest, repo, oldSHA)
	if err != nil {
		return false, err
	}
	if oldConfigErr != nil {
		return true, nil
	}
	newResult, newConfigErr, err := e.readConfigAt(ctx, rest, repo, newSHA)
	if err != nil {
		return false, err
	}
	if newConfigErr != nil {
		return true, nil
	}
	if oldResult.exists != newResult.exists {
		return true, nil
	}
	return oldResult.exists && oldResult.content != newResult.content, nil
}

type configAtResult struct {
	content string
	exists  bool
}

func (e *Engine) readConfigAt(ctx context.Context, rest *github.Client, repo *store.Repo, sha string) (*configAtResult, *ConfigError, error) {
	if e.store != nil {
		content, ok, err := e.store.GetConfigCache(ctx, repo.FullName, sha, e.configPath)
		if err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Str("sha", sha).Msg("read config cache failed")
		} else if ok {
			return &configAtResult{content: content, exists: true}, nil, nil
		}
	}
	content, configErr, err := fetchConfigContent(ctx, rest, repo.Owner, repo.Name, sha, e.configPath)
	if err != nil {
		return nil, nil, err
	}
	if configErr != nil {
		if configErr.kind == ConfigErrorNotFound {
			return &configAtResult{}, nil, nil
		}
		return nil, configErr, nil
	}
	if e.store != nil {
		if putErr := e.store.PutConfigCache(ctx, repo.FullName, sha, e.configPath, content); putErr != nil {
			log.Warn().Err(putErr).Str("repo", repo.FullName).Str("sha", sha).Msg("save config cache failed")
		}
	}
	return &configAtResult{content: content, exists: true}, nil, nil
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
	cfg, configErr, err := e.loadConfig(ctx, cp.rest, repo)
	if err != nil {
		if firstErr != nil {
			return firstErr
		}
		return err
	}
	if configErr != nil {
		return firstErr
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
