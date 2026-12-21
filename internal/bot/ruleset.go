package bot

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/rs/zerolog/log"

	"github.com/trim21/maintenance-bot/internal/store"
)

const branchRequirementsTTL = 30 * time.Second

type branchRequirements struct {
	AllowedMergeMethods      []string
	HasAllowedMergeMethods   bool
	RequiredApprovingReviews int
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

	rules, resp, err := rest.Repositories.ListRulesForBranch(ctx, repo.Owner, repo.Name, branch, nil)
	var req branchRequirements
	if err != nil {
		if resp != nil && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden) {
			log.Debug().Err(err).Str("repo", repo.FullName).Str("branch", branch).Msg("branch rules unavailable, skipping ruleset checks")
		} else {
			log.Warn().Err(err).Str("repo", repo.FullName).Str("branch", branch).Msg("list branch rules failed")
		}
	} else if rules != nil {
		for _, rule := range rules.PullRequest {
			params := rule.Parameters
			if len(params.AllowedMergeMethods) > 0 {
				methods := make([]string, 0, len(params.AllowedMergeMethods))
				for _, method := range params.AllowedMergeMethods {
					methods = append(methods, strings.ToLower(string(method)))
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
		}
	}

	e.reqMu.Lock()
	e.reqCache[key] = cachedRequirements{req: req, fetchedAt: time.Now()}
	e.reqMu.Unlock()
	return req, err
}

func resolveMergeMethod(configured string, req branchRequirements) (string, error) {
	configured = strings.ToLower(strings.TrimSpace(configured))
	if !req.HasAllowedMergeMethods || len(req.AllowedMergeMethods) == 0 {
		if configured == "" {
			return "merge", nil
		}
		return configured, nil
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
