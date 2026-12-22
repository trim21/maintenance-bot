package bot

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-github/v93/github"

	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

func TestGetBranchRequirementsAndResolveMergeMethod(t *testing.T) {
	ctx := context.Background()
	var requests atomic.Int32
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/repos/o/r" {
			return jsonHTTPResponse(req, http.StatusOK, `{"allow_merge_commit":true,"allow_squash_merge":true,"allow_rebase_merge":false}`), nil
		}
		if req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/rules/branches/master" {
			requests.Add(1)
			body := `[
				{"type":"pull_request","ruleset_id":1,"ruleset_source":"o/r","ruleset_source_type":"Repository","parameters":{"allowed_merge_methods":["squash"],"required_approving_review_count":2,"require_code_owner_review":true,"required_reviewers":[{"reviewer":{"id":1,"type":"User"}}],"required_review_thread_resolution":true,"require_extra_approval_for_unattributed_changes":true}},
				{"type":"required_status_checks","ruleset_id":1,"ruleset_source":"o/r","ruleset_source_type":"Repository","parameters":{"required_status_checks":[{"context":"lint"},{"context":"test"}]}}
			]`
			return jsonHTTPResponse(req, http.StatusOK, body), nil
		}
		return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(nil, nil, ".github/maintenance-bot.yaml")
	repo := &store.Repo{FullName: "o/r", Owner: "o", Name: "r", DefaultBranch: "master"}
	req, err := engine.getBranchRequirements(ctx, rest, repo, "master")
	if err != nil {
		t.Fatalf("getBranchRequirements: %v", err)
	}
	if !req.HasAllowedMergeMethods || len(req.AllowedMergeMethods) != 1 || req.AllowedMergeMethods[0] != "squash" {
		t.Fatalf("requirements = %+v", req)
	}
	if req.RequiredApprovingReviews != 2 {
		t.Fatalf("required approvals = %d", req.RequiredApprovingReviews)
	}
	if !req.RequireCodeOwnerReview || !req.RequireReviewers || !req.RequireReviewThreadResolution || !req.RequireExtraApproval {
		t.Fatalf("review requirements = %+v", req)
	}
	if len(req.RequiredStatusChecks) != 2 || req.RequiredStatusChecks[0] != "lint" || req.RequiredStatusChecks[1] != "test" {
		t.Fatalf("required status checks = %v", req.RequiredStatusChecks)
	}
	if method, err := resolveMergeMethod("", req); err != nil || method != "squash" {
		t.Fatalf("default method = %q, %v", method, err)
	}
	if method, err := resolveMergeMethod("squash", req); err != nil || method != "squash" {
		t.Fatalf("explicit allowed method = %q, %v", method, err)
	}
	if _, err := resolveMergeMethod("merge", req); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("expected explicit disallowed method error, got %v", err)
	}
	// The second call should hit the in-memory cache.
	if _, err := engine.getBranchRequirements(ctx, rest, repo, "master"); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("rules API requests = %d, want 1", requests.Load())
	}
}

func TestBranchRequirementBlockers(t *testing.T) {
	base := &rules.PRState{
		ApprovedBy:     []string{"alice", "bob"},
		ReviewDecision: "APPROVED",
		AllChecks: map[string][]rules.CheckState{
			"lint": {rules.CheckSuccess},
			"test": {rules.CheckFailure, rules.CheckSuccess},
		},
	}
	req := branchRequirements{
		AllowedMergeMethods:           []string{"squash"},
		HasAllowedMergeMethods:        true,
		RequiredApprovingReviews:      2,
		RequireCodeOwnerReview:        true,
		RequireReviewers:              true,
		RequireReviewThreadResolution: true,
		RequireExtraApproval:          true,
		RequiredStatusChecks:          []string{"lint", "test"},
	}
	if reason := branchRequirementBlockers(base, req); reason != "" {
		t.Fatalf("unexpected block: %s", reason)
	}
	// Same-name check success satisfies required status checks.
	st := *base
	st.ApprovedBy = []string{"alice"}
	if reason := branchRequirementBlockers(&st, req); !strings.Contains(reason, "approving review") {
		t.Fatalf("missing approval reason = %q", reason)
	}
	st = *base
	st.UnresolvedThreads = 2
	if reason := branchRequirementBlockers(&st, req); !strings.Contains(reason, "review threads resolved") {
		t.Fatalf("unresolved threads reason = %q", reason)
	}
	st = *base
	st.ReviewDecision = "REVIEW_REQUIRED"
	if reason := branchRequirementBlockers(&st, req); !strings.Contains(reason, "code owner") {
		t.Fatalf("review decision reason = %q", reason)
	}
	st = *base
	st.ReviewDecision = "REVIEW_REQUIRED"
	extraReq := req
	extraReq.RequireCodeOwnerReview = false
	extraReq.RequireReviewers = false
	if reason := branchRequirementBlockers(&st, extraReq); !strings.Contains(reason, "extra approval") {
		t.Fatalf("extra approval reason = %q", reason)
	}
	st = *base
	st.AllChecks = map[string][]rules.CheckState{"lint": {rules.CheckSuccess}, "test": {rules.CheckFailure}}
	if reason := branchRequirementBlockers(&st, req); !strings.Contains(reason, "failed: test") {
		t.Fatalf("failed check reason = %q", reason)
	}
	st = *base
	st.AllChecks = map[string][]rules.CheckState{"lint": {rules.CheckSuccess}, "test": {rules.CheckPending}}
	if reason := branchRequirementBlockers(&st, req); !strings.Contains(reason, "pending: test") {
		t.Fatalf("pending check reason = %q", reason)
	}
	st = *base
	st.AllChecks = map[string][]rules.CheckState{"lint": {rules.CheckSuccess}, "test": {rules.CheckNeutral}}
	if reason := branchRequirementBlockers(&st, req); reason != "" {
		t.Fatalf("neutral check should satisfy required status check, reason = %q", reason)
	}
}

func TestResolveMergeMethodIntersection(t *testing.T) {
	req := branchRequirements{
		HasAllowedMergeMethods:   true,
		AllowedMergeMethods:      []string{"rebase", "squash"},
		RequiredApprovingReviews: 0,
	}
	if method, err := resolveMergeMethod("", req); err != nil || method != "squash" {
		t.Fatalf("default method = %q, %v", method, err)
	}
	if method, err := resolveMergeMethod("rebase", req); err != nil || method != "rebase" {
		t.Fatalf("rebase method = %q, %v", method, err)
	}
	if _, err := resolveMergeMethod("merge", req); err == nil {
		t.Fatal("expected merge method error")
	}
	req.AllowedMergeMethods = nil
	if _, err := resolveMergeMethod("", req); err == nil {
		t.Fatal("expected error when no merge method is allowed")
	}
	req.HasAllowedMergeMethods = false
	if method, err := resolveMergeMethod("merge", req); err != nil || method != "merge" {
		t.Fatalf("unrestricted method = %q, %v", method, err)
	}
}

func TestGetBranchRequirementsUsesRepositoryMergeSettings(t *testing.T) {
	ctx := context.Background()
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/repos/o/r" {
			return jsonHTTPResponse(req, http.StatusOK, `{"allow_merge_commit":false,"allow_squash_merge":true,"allow_rebase_merge":false}`), nil
		}
		if req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/rules/branches/master" {
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		}
		return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(nil, nil, ".github/maintenance-bot.yaml")
	repo := &store.Repo{FullName: "o/r", Owner: "o", Name: "r", DefaultBranch: "master"}
	req, err := engine.getBranchRequirements(ctx, rest, repo, "master")
	if err != nil {
		t.Fatalf("getBranchRequirements: %v", err)
	}
	if method, err := resolveMergeMethod("", req); err != nil || method != "squash" {
		t.Fatalf("repository-only merge method = %q, %v", method, err)
	}
}
