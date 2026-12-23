package bot

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/shurcooL/githubv4"

	"github.com/trim21/maintenance-bot/internal/rules"
)

func jsonHTTPResponseWithNextPage(req *http.Request, body string, nextPage int) *http.Response {
	resp := jsonHTTPResponse(req, http.StatusOK, body)
	next := *req.URL
	query := next.Query()
	query.Set("page", strconv.Itoa(nextPage))
	next.RawQuery = query.Encode()
	resp.Header.Set("Link", "<"+next.String()+">; rel=\"next\"")
	return resp
}

func requestPage(t *testing.T, req *http.Request) int {
	t.Helper()
	raw := req.URL.Query().Get("page")
	if raw == "" {
		return 1
	}
	page, err := strconv.Atoi(raw)
	if err != nil {
		t.Errorf("invalid page %q: %v", raw, err)
		return 1
	}
	return page
}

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

func TestFetchPRStateSetsHeadRepo(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/7":
			return jsonHTTPResponse(req, http.StatusOK, `{"number":7,"state":"open","title":"Fork PR","head":{"sha":"head-sha","ref":"feature","repo":{"full_name":"fork/r"}},"base":{"sha":"base-sha","ref":"master"},"user":{"login":"alice"},"mergeable":true,"mergeable_state":"clean"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/branches/master":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"master","commit":{"sha":"base-sha"}}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/compare/base-sha...head-sha":
			return jsonHTTPResponse(req, http.StatusOK, `{"behind_by":0}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/7/reviews":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/commits/head-sha/check-runs":
			return jsonHTTPResponse(req, http.StatusOK, `{"total_count":0,"check_runs":[]}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/commits/head-sha/statuses":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		default:
			t.Logf("unexpected request %s %s", req.Method, req.URL.Path)
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	state, _, err := fetchPRState(context.Background(), rest, nil, nil, "o", "r", 7)
	if err != nil {
		t.Fatalf("fetchPRState: %v", err)
	}
	if state.HeadRepo != "fork/r" {
		t.Fatalf("HeadRepo = %q, want %q", state.HeadRepo, "fork/r")
	}
	if state.SameRepo() {
		t.Fatal("fork PR should not be SameRepo")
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

func TestFetchReviewersFetchesAllPages(t *testing.T) {
	permissionCalls := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/7/reviews":
			page := requestPage(t, req)
			switch page {
			case 1:
				return jsonHTTPResponseWithNextPage(req, `[{"user":{"login":"alice"},"state":"APPROVED","commit_id":"head-sha"}]`, 2), nil
			case 11:
				return jsonHTTPResponse(req, http.StatusOK, `[{"user":{"login":"alice"},"state":"CHANGES_REQUESTED","commit_id":"head-sha"}]`), nil
			default:
				return jsonHTTPResponseWithNextPage(req, `[]`, page+1), nil
			}
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/collaborators/alice/permission":
			permissionCalls++
			return jsonHTTPResponse(req, http.StatusOK, `{"permission":"write"}`), nil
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
	if len(approved) != 0 {
		t.Fatalf("approved = %v, want empty", approved)
	}
	if want := []string{"alice"}; !slices.Equal(changesRequested, want) {
		t.Fatalf("changesRequested = %v, want %v", changesRequested, want)
	}
	if permissionCalls != 0 {
		t.Fatalf("permission calls = %d, want 0", permissionCalls)
	}
}

func TestFetchChecksFetchesAllPages(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/commits/head-sha/check-runs":
			page := requestPage(t, req)
			if page < 6 {
				return jsonHTTPResponseWithNextPage(req, `{"total_count":0,"check_runs":[]}`, page+1), nil
			}
			return jsonHTTPResponse(req, http.StatusOK, `{"total_count":1,"check_runs":[{"name":"lint","status":"completed","conclusion":"failure"}]}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/commits/head-sha/statuses":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	states, err := fetchChecks(context.Background(), rest, "o", "r", "head-sha")
	if err != nil {
		t.Fatalf("fetchChecks: %v", err)
	}
	if want := []rules.CheckState{rules.CheckFailure}; !slices.Equal(states["lint"], want) {
		t.Fatalf("lint states = %v, want %v", states["lint"], want)
	}
}

func TestFetchReviewThreadsFetchesAllPages(t *testing.T) {
	calls := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		hasNext := calls < 6
		endCursor := ""
		if hasNext {
			endCursor = "cursor-" + strconv.Itoa(calls+1)
		}
		body := `{"data":{"repository":{"pullRequest":{"reviewDecision":"APPROVED","reviewThreads":{"pageInfo":{"hasNextPage":` +
			strconv.FormatBool(hasNext) + `,"endCursor":` + strconv.Quote(endCursor) + `},"nodes":[{"isResolved":false}]}}}}}`
		return jsonHTTPResponse(req, http.StatusOK, body), nil
	})
	v4 := githubv4.NewClient(&http.Client{Transport: transport})
	unresolved, decision, err := fetchReviewThreads(context.Background(), v4, "o", "r", 7)
	if err != nil {
		t.Fatalf("fetchReviewThreads: %v", err)
	}
	if unresolved != 6 || decision != "APPROVED" {
		t.Fatalf("unresolved = %d, decision = %q", unresolved, decision)
	}
	if calls != 6 {
		t.Fatalf("calls = %d, want 6", calls)
	}
}

func TestFindChangedFileFetchesAllPages(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/repos/o/r/pulls/7/files" {
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
		page := requestPage(t, req)
		if page < 6 {
			return jsonHTTPResponseWithNextPage(req, `[]`, page+1), nil
		}
		return jsonHTTPResponse(req, http.StatusOK, `[{"filename":".github/maintenance-bot.yaml"}]`), nil
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	changed, err := findChangedFile(context.Background(), rest, "o", "r", 7, ".github/maintenance-bot.yaml")
	if err != nil {
		t.Fatalf("findChangedFile: %v", err)
	}
	if !changed {
		t.Fatal("expected changed file to be found")
	}
}

func TestListOpenPRNumbersFetchesAllPages(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/repos/o/r/pulls" {
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
		page := requestPage(t, req)
		body := `[{"number":` + strconv.Itoa(page) + `}]`
		if page < 11 {
			return jsonHTTPResponseWithNextPage(req, body, page+1), nil
		}
		return jsonHTTPResponse(req, http.StatusOK, body), nil
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	numbers, err := listOpenPRNumbers(context.Background(), rest, "o", "r")
	if err != nil {
		t.Fatalf("listOpenPRNumbers: %v", err)
	}
	if len(numbers) != 11 || numbers[0] != 1 || numbers[10] != 11 {
		t.Fatalf("numbers = %v, want 1..11", numbers)
	}
}
