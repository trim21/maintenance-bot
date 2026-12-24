package bot

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/rs/zerolog/log"
	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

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
