package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/go-github/v94/github"
	"github.com/rs/zerolog/log"

	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

const branchRequirementsTTL = 30 * time.Second

type branchRequirements struct {
	AllowedMergeMethods           []string
	HasAllowedMergeMethods        bool
	RequiredApprovingReviews      int
	RequireCodeOwnerReview        bool
	RequireReviewers              bool
	RequireReviewThreadResolution bool
	RequireExtraApproval          bool
	RequiredStatusChecks          []string
}

type rawBranchRule struct {
	Type       string          `json:"type"`
	Parameters json.RawMessage `json:"parameters"`
}

type rawPullRequestParameters struct {
	AllowedMergeMethods                        []string          `json:"allowed_merge_methods"`
	RequiredApprovingReviewCount               int               `json:"required_approving_review_count"`
	RequireCodeOwnerReview                     bool              `json:"require_code_owner_review"`
	RequiredReviewers                          []json.RawMessage `json:"required_reviewers"`
	RequireReviewThreadResolution              bool              `json:"required_review_thread_resolution"`
	RequireExtraApprovalForUnattributedChanges bool              `json:"require_extra_approval_for_unattributed_changes"`
}

type rawRequiredStatusChecksParameters struct {
	RequiredStatusChecks []struct {
		Context string `json:"context"`
	} `json:"required_status_checks"`
}

type cachedRequirements struct {
	req       branchRequirements
	fetchedAt time.Time
}

func intersectMergeMethods(current, next []string) []string {
	if current == nil {
		return next
	}
	allowed := make(map[string]bool, len(next))
	for _, m := range next {
		allowed[m] = true
	}
	merged := make([]string, 0, len(current))
	for _, m := range current {
		if allowed[m] {
			merged = append(merged, m)
		}
	}
	if merged == nil {
		return []string{}
	}
	return merged
}

func (e *Engine) getBranchRequirements(ctx context.Context, rest *github.Client, repo *store.Repo, branch string) (branchRequirements, error) {
	if branch == "" {
		branch = repo.DefaultBranch
		if branch == "" {
			branch = "master"
		}
	}
	key := repo.FullName + "#" + branch
	e.reqMu.Lock()
	if cached, ok := e.reqCache[key]; ok && time.Since(cached.fetchedAt) < branchRequirementsTTL {
		e.reqMu.Unlock()
		return cached.req, nil
	}
	e.reqMu.Unlock()

	var req branchRequirements
	repoInfo, _, repoErr := rest.Repositories.Get(ctx, repo.Owner, repo.Name)
	if repoErr != nil {
		log.Warn().Err(repoErr).Str("repo", repo.FullName).Msg("get repository merge settings failed")
	} else if repoInfo != nil {
		methods := make([]string, 0, 3)
		if repoInfo.GetAllowMergeCommit() {
			methods = append(methods, "merge")
		}
		if repoInfo.GetAllowSquashMerge() {
			methods = append(methods, "squash")
		}
		if repoInfo.GetAllowRebaseMerge() {
			methods = append(methods, "rebase")
		}
		req.AllowedMergeMethods = methods
		req.HasAllowedMergeMethods = true
	}

	path := fmt.Sprintf("repos/%s/%s/rules/branches/%s", url.PathEscape(repo.Owner), url.PathEscape(repo.Name), url.PathEscape(branch))
	rawReq, reqErr := rest.NewRequest(ctx, http.MethodGet, path, nil)
	var resp *github.Response
	var err error
	if reqErr != nil {
		err = reqErr
	} else {
		var rawRules []rawBranchRule
		resp, err = rest.Do(rawReq, &rawRules)
		if err == nil {
			for _, rule := range rawRules {
				switch rule.Type {
				case "pull_request":
					var params rawPullRequestParameters
					if json.Unmarshal(rule.Parameters, &params) != nil {
						continue
					}
					if len(params.AllowedMergeMethods) > 0 {
						methods := make([]string, 0, len(params.AllowedMergeMethods))
						for _, method := range params.AllowedMergeMethods {
							methods = append(methods, strings.ToLower(method))
						}
						if !req.HasAllowedMergeMethods {
							req.AllowedMergeMethods = methods
							req.HasAllowedMergeMethods = true
						} else {
							req.AllowedMergeMethods = intersectMergeMethods(req.AllowedMergeMethods, methods)
						}
					}
					if params.RequiredApprovingReviewCount > req.RequiredApprovingReviews {
						req.RequiredApprovingReviews = params.RequiredApprovingReviewCount
					}
					if params.RequireCodeOwnerReview {
						req.RequireCodeOwnerReview = true
					}
					if len(params.RequiredReviewers) > 0 {
						req.RequireReviewers = true
					}
					if params.RequireReviewThreadResolution {
						req.RequireReviewThreadResolution = true
					}
					if params.RequireExtraApprovalForUnattributedChanges {
						req.RequireExtraApproval = true
					}
				case "required_status_checks":
					var params rawRequiredStatusChecksParameters
					if json.Unmarshal(rule.Parameters, &params) != nil {
						continue
					}
					for _, check := range params.RequiredStatusChecks {
						if check.Context == "" {
							continue
						}
						found := false
						for _, existing := range req.RequiredStatusChecks {
							if existing == check.Context {
								found = true
								break
							}
						}
						if !found {
							req.RequiredStatusChecks = append(req.RequiredStatusChecks, check.Context)
						}
					}
				}
			}
		}
	}
	if err != nil {
		if resp != nil && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden) {
			log.Debug().Err(err).Str("repo", repo.FullName).Str("branch", branch).Msg("branch rules unavailable, skipping ruleset checks")
		} else {
			log.Warn().Err(err).Str("repo", repo.FullName).Str("branch", branch).Msg("list branch rules failed")
		}
	}

	e.reqMu.Lock()
	e.reqCache[key] = cachedRequirements{req: req, fetchedAt: time.Now()}
	e.reqMu.Unlock()
	return req, err
}

func branchRequirementBlockers(state *rules.PRState, req branchRequirements) string {
	if req.RequiredApprovingReviews > len(state.ApprovedBy) {
		return fmt.Sprintf("Branch ruleset requires %d approving review(s), current %d.", req.RequiredApprovingReviews, len(state.ApprovedBy))
	}
	if req.RequireReviewThreadResolution && state.UnresolvedThreads > 0 {
		return fmt.Sprintf("Branch ruleset requires all review threads resolved (%d unresolved).", state.UnresolvedThreads)
	}
	if (req.RequireCodeOwnerReview || req.RequireReviewers) && state.ReviewDecision != "" && state.ReviewDecision != "APPROVED" {
		return fmt.Sprintf("Branch ruleset requires code owner or required reviewer approval (review decision: %s).", state.ReviewDecision)
	}
	if req.RequireExtraApproval && state.ReviewDecision == "REVIEW_REQUIRED" {
		return "Branch ruleset requires extra approval for unattributed changes."
	}
	var failedChecks, pendingChecks []string
	for _, name := range req.RequiredStatusChecks {
		if state.HasCheckState(name, rules.CheckSuccess) || state.HasCheckState(name, rules.CheckNeutral) || state.HasCheckState(name, rules.CheckSkipped) {
			continue
		}
		if state.HasCheckState(name, rules.CheckFailure) {
			failedChecks = append(failedChecks, name)
		} else {
			pendingChecks = append(pendingChecks, name)
		}
	}
	if len(failedChecks) > 0 {
		return fmt.Sprintf("Required status checks failed: %s.", strings.Join(failedChecks, ", "))
	}
	if len(pendingChecks) > 0 {
		return fmt.Sprintf("Required status checks pending: %s.", strings.Join(pendingChecks, ", "))
	}
	return ""
}

func resolveMergeMethod(configured string, req branchRequirements) (string, error) {
	configured = strings.ToLower(strings.TrimSpace(configured))
	if !req.HasAllowedMergeMethods {
		if configured == "" {
			return "merge", nil
		}
		return configured, nil
	}
	if len(req.AllowedMergeMethods) == 0 {
		return "", fmt.Errorf("no merge method is allowed by repository settings and branch ruleset")
	}
	contains := func(method string) bool {
		for _, allowed := range req.AllowedMergeMethods {
			if allowed == method {
				return true
			}
		}
		return false
	}
	if configured != "" {
		if contains(configured) {
			return configured, nil
		}
		return "", fmt.Errorf("configured merge method %q is not allowed by branch ruleset (allowed: %s)", configured, strings.Join(req.AllowedMergeMethods, ", "))
	}
	for _, preferred := range []string{"merge", "squash", "rebase"} {
		if contains(preferred) {
			return preferred, nil
		}
	}
	return "", fmt.Errorf("no supported merge method is allowed by branch ruleset (allowed: %s)", strings.Join(req.AllowedMergeMethods, ", "))
}
