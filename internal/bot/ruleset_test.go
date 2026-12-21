package bot

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-github/v93/github"

	"github.com/trim21/maintenance-bot/internal/store"
)

func TestGetBranchRequirementsAndResolveMergeMethod(t *testing.T) {
	ctx := context.Background()
	var requests atomic.Int32
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/rules/branches/master" {
			requests.Add(1)
			body := `[
				{"type":"pull_request","ruleset_id":1,"ruleset_source":"o/r","ruleset_source_type":"Repository","parameters":{"allowed_merge_methods":["squash"],"required_approving_review_count":2}}
			]`
			return jsonHTTPResponse(req, http.StatusOK, body), nil
		}
		return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(nil, nil, ".github/maintenance-bot.yml")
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
	if method, err := resolveMergeMethod("merge", req); err != nil || method != "merge" {
		t.Fatalf("unrestricted method = %q, %v", method, err)
	}
}
