package bot

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"strings"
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

func TestFetchReviewersRequiresWritePermissionOnCurrentHead(t *testing.T) {
	var permissionChecks []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/7/reviews":
			return jsonHTTPResponse(req, http.StatusOK, `[
				{"user":{"login":"alice"},"state":"APPROVED","commit_id":"head-sha"},
				{"user":{"login":"bob"},"state":"APPROVED","commit_id":"head-sha"},
				{"user":{"login":"carol"},"state":"APPROVED","commit_id":"old-sha"},
				{"user":{"login":"dave"},"state":"CHANGES_REQUESTED","commit_id":"head-sha"},
				{"user":{"login":"erin"},"state":"APPROVED","commit_id":"head-sha"},
				{"user":{"login":"frank"},"state":"APPROVED","commit_id":"head-sha"}
			]`), nil
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/r/collaborators/") && strings.HasSuffix(req.URL.Path, "/permission"):
			login := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/repos/o/r/collaborators/"), "/permission")
			permissionChecks = append(permissionChecks, login)
			switch login {
			case "alice":
				return jsonHTTPResponse(req, http.StatusOK, `{"permission":"admin","role_name":"admin"}`), nil
			case "bob":
				return jsonHTTPResponse(req, http.StatusOK, `{"permission":"read","role_name":"read"}`), nil
			case "erin":
				return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
			case "frank":
				return jsonHTTPResponse(req, http.StatusOK, `{"permission":"write","role_name":"maintain"}`), nil
			default:
				t.Errorf("unexpected permission check for %q", login)
				return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
			}
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	approved, changesRequested, err := fetchReviewers(context.Background(), rest, "o", "r", 7, "head-sha")
	if err != nil {
		t.Fatalf("fetchReviewers: %v", err)
	}
	if want := []string{"alice", "frank"}; !slices.Equal(approved, want) {
		t.Fatalf("approved = %v, want %v", approved, want)
	}
	if want := []string{"dave"}; !slices.Equal(changesRequested, want) {
		t.Fatalf("changesRequested = %v, want %v", changesRequested, want)
	}
	sort.Strings(permissionChecks)
	if want := []string{"alice", "bob", "erin", "frank"}; !slices.Equal(permissionChecks, want) {
		t.Fatalf("permission checks = %v, want %v", permissionChecks, want)
	}
}

func TestFetchReviewersPropagatesPermissionError(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/7/reviews":
			return jsonHTTPResponse(req, http.StatusOK, `[
				{"user":{"login":"alice"},"state":"APPROVED","commit_id":"head-sha"}
			]`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/collaborators/alice/permission":
			return jsonHTTPResponse(req, http.StatusForbidden, `{"message":"Forbidden"}`), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fetchReviewers(context.Background(), rest, "o", "r", 7, "head-sha"); err == nil {
		t.Fatal("expected permission error")
	}
}
