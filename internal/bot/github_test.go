package bot

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/go-github/v93/github"
)

func TestFetchCommitsBehindUsesCurrentBaseBranch(t *testing.T) {
	var comparePath string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/branches/master":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"master","commit":{"sha":"new-base-sha"}}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/compare/new-base-sha...head-sha":
			comparePath = req.URL.Path
			return jsonHTTPResponse(req, http.StatusOK, `{"behind_by":3}`), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	staleBaseSHA := "stale-base-sha"
	baseRef := "master"
	headSHA := "head-sha"
	headRef := "feature"
	pr := &github.PullRequest{
		Base: &github.PullRequestBranch{SHA: &staleBaseSHA, Ref: &baseRef},
		Head: &github.PullRequestBranch{SHA: &headSHA, Ref: &headRef},
	}
	behind, err := fetchCommitsBehind(context.Background(), rest, "o", "r", pr)
	if err != nil {
		t.Fatalf("fetchCommitsBehind: %v", err)
	}
	if behind != 3 || comparePath == "" {
		t.Fatalf("behind = %d, compare path = %q", behind, comparePath)
	}
}
