package bot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/shurcooL/githubv4"
	"github.com/trim21/errgo"

	"github.com/trim21/maintenance-bot/internal/rules"
)

func isNotFound(err error) bool {
	var ghErr *github.ErrorResponse
	if errors.As(err, &ghErr) && ghErr.Response != nil {
		return ghErr.Response.StatusCode == http.StatusNotFound
	}
	return false
}

func repositoryAllowsPullRequests(ctx context.Context, rest *github.Client, owner, name string) (bool, error) {
	ghRepo, _, err := rest.Repositories.Get(ctx, owner, name)
	if err != nil {
		return false, errgo.Wrap(err, fmt.Sprintf("get repository %s/%s", owner, name))
	}
	if ghRepo.GetArchived() || ghRepo.GetDisabled() {
		return false, nil
	}
	return ghRepo.HasPullRequests == nil || ghRepo.GetHasPullRequests(), nil
}

func isTransientGitHubError(err error) bool {
	if err == nil {
		return false
	}
	var ghErr *github.ErrorResponse
	if errors.As(err, &ghErr) && ghErr.Response != nil {
		code := ghErr.Response.StatusCode
		return code >= 500 || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout
	}
	return true
}

func fetchConfigContent(ctx context.Context, rest *github.Client, owner, repo, ref, path string) (string, *ConfigError, error) {
	file, _, _, err := rest.Repositories.GetContents(ctx, owner, repo, path, &github.RepositoryContentGetOptions{Ref: ref})
	if err != nil {
		if isNotFound(err) {
			return "", configNotFoundError(), nil
		}
		return "", nil, errgo.Wrap(err, fmt.Sprintf("fetch config %s/%s %s", owner, repo, path))
	}
	if file == nil {
		return "", configNotFoundError(), nil
	}
	if file.GetSize() > rules.MaxConfigBytes {
		return "", configInvalidError("config too large: %d bytes", file.GetSize()), nil
	}
	content, err := file.GetContent()
	if err != nil {
		return "", configInvalidError("decode config %s/%s %s: %v", owner, repo, path, err), nil
	}
	return content, nil, nil
}

func fetchPRState(ctx context.Context, rest *github.Client, v4 *githubv4.Client, cfg *rules.Config, owner, repo string, number int) (*rules.PRState, *github.PullRequest, error) {
	pr, _, err := rest.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return nil, nil, errgo.Wrap(err, fmt.Sprintf("get pull request %s/%s#%d", owner, repo, number))
	}
	if pr.Mergeable == nil {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		if fresh, _, err := rest.PullRequests.Get(ctx, owner, repo, number); err == nil {
			pr = fresh
		}
	}

	state := &rules.PRState{
		Owner:      owner,
		Repo:       repo,
		Number:     number,
		Title:      pr.GetTitle(),
		HeadSHA:    pr.GetHead().GetSHA(),
		BaseBranch: pr.GetBase().GetRef(),
		HeadBranch: pr.GetHead().GetRef(),
		HeadRepo:   pr.GetHead().GetRepo().GetFullName(),
		Author:     pr.GetUser().GetLogin(),
		Labels:     make(map[string]bool),
		Draft:      pr.GetDraft(),
		Merged:     pr.GetMerged() || pr.MergedAt != nil,
		Closed:     pr.GetState() == "closed",
		CreatedAt:  pr.GetCreatedAt().Time,
		Now:        time.Now(),
	}
	for _, l := range pr.Labels {
		if name := l.GetName(); name != "" {
			state.Labels[name] = true
		}
	}
	state.Conflict = (pr.Mergeable != nil && !*pr.Mergeable) || pr.GetMergeableState() == "dirty"

	if state.Closed {
		return state, pr, nil
	}

	commitsBehind, err := fetchCommitsBehind(ctx, rest, owner, repo, pr)
	if err != nil {
		return nil, nil, err
	}
	state.CommitsBehind = commitsBehind

	approvedBy, changesRequestedBy, err := fetchReviewers(ctx, rest, owner, repo, number, state.HeadSHA)
	if err != nil {
		return nil, nil, err
	}
	state.ApprovedBy = approvedBy
	state.ChangesRequestedBy = changesRequestedBy

	checks, err := fetchChecks(ctx, rest, owner, repo, pr.GetHead().GetSHA())
	if err != nil {
		return nil, nil, err
	}
	state.AllChecks = checks

	if v4 != nil {
		unresolved, decision, err := fetchReviewThreads(ctx, v4, owner, repo, number)
		if err != nil {
			return nil, nil, err
		}
		state.UnresolvedThreads = unresolved
		state.ReviewDecision = decision
	}
	_ = cfg
	return state, pr, nil
}

func fetchCommitsBehind(ctx context.Context, rest *github.Client, owner, repo string, pr *github.PullRequest) (int, error) {
	baseRef := pr.GetBase().GetRef()
	baseSHA := pr.GetBase().GetSHA()
	headSHA := pr.GetHead().GetSHA()
	if baseRef != "" {
		branch, _, err := rest.Repositories.GetBranch(ctx, owner, repo, baseRef, 0)
		if err != nil {
			return 0, errgo.Wrap(err, fmt.Sprintf("get base branch %s/%s %s", owner, repo, baseRef))
		}
		if sha := branch.GetCommit().GetSHA(); sha != "" {
			baseSHA = sha
		}
	}
	if baseSHA == "" || headSHA == "" {
		return 0, nil
	}
	cmp, _, err := rest.Repositories.CompareCommits(ctx, owner, repo, baseSHA, headSHA, &github.ListOptions{PerPage: 1})
	if err != nil {
		return 0, errgo.Wrap(err, fmt.Sprintf("compare %s/%s %s...%s", owner, repo, baseSHA, headSHA))
	}
	return cmp.GetBehindBy(), nil
}

type reviewerDecision struct {
	state    string
	commitID string
}

func fetchReviewers(ctx context.Context, rest *github.Client, owner, repo string, number int, headSHA string) (approved, changesRequested []string, err error) {
	latest := make(map[string]reviewerDecision)
	opts := &github.ListOptions{PerPage: 100}
	for {
		reviews, resp, err := rest.PullRequests.ListReviews(ctx, owner, repo, number, opts)
		if err != nil {
			return nil, nil, errgo.Wrap(err, fmt.Sprintf("list reviews %s/%s#%d", owner, repo, number))
		}
		for _, review := range reviews {
			login := review.GetUser().GetLogin()
			if login == "" {
				continue
			}
			switch review.GetState() {
			case "APPROVED":
				latest[login] = reviewerDecision{state: "APPROVED", commitID: review.GetCommitID()}
			case "CHANGES_REQUESTED":
				latest[login] = reviewerDecision{state: "CHANGES_REQUESTED"}
			case "DISMISSED":
				delete(latest, login)
			case "COMMENTED", "PENDING":
			}
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	for login, decision := range latest {
		switch decision.state {
		case "APPROVED":
			if decision.commitID != headSHA {
				continue
			}
			allowed, permErr := reviewerHasWriteAccess(ctx, rest, owner, repo, login)
			if permErr != nil {
				return nil, nil, permErr
			}
			if allowed {
				approved = append(approved, login)
			}
		case "CHANGES_REQUESTED":
			changesRequested = append(changesRequested, login)
		}
	}
	sort.Strings(approved)
	sort.Strings(changesRequested)
	return approved, changesRequested, nil
}

func reviewerHasWriteAccess(ctx context.Context, rest *github.Client, owner, repo, login string) (bool, error) {
	level, _, err := rest.Repositories.GetPermissionLevel(ctx, owner, repo, login)
	if err != nil {
		if isNotFound(err) {
			return false, nil
		}
		return false, errgo.Wrap(err, fmt.Sprintf("get repository permission %s/%s %s", owner, repo, login))
	}
	switch strings.ToLower(level.GetPermission()) {
	case "admin", "maintain", "write":
		return true, nil
	default:
		return false, nil
	}
}

func fetchChecks(ctx context.Context, rest *github.Client, owner, repo, sha string) (map[string][]rules.CheckState, error) {
	states := make(map[string][]rules.CheckState)
	filterAll := "all"
	opts := &github.ListCheckRunsOptions{Filter: &filterAll, ListOptions: github.ListOptions{PerPage: 100}}
	for {
		res, resp, err := rest.Checks.ListCheckRunsForRef(ctx, owner, repo, sha, opts)
		if err != nil {
			return nil, errgo.Wrap(err, fmt.Sprintf("list check runs %s/%s@%s", owner, repo, sha))
		}
		for _, run := range res.CheckRuns {
			name := run.GetName()
			if name == "" {
				continue
			}
			states[name] = append(states[name], checkRunState(run))
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	statusOpts := &github.ListOptions{PerPage: 100}
	seenStatus := make(map[string]bool)
	for {
		statuses, resp, err := rest.Repositories.ListStatuses(ctx, owner, repo, sha, statusOpts)
		if err != nil {
			return nil, errgo.Wrap(err, fmt.Sprintf("list statuses %s/%s@%s", owner, repo, sha))
		}
		for _, status := range statuses {
			name := status.GetContext()
			if name == "" || seenStatus[name] {
				continue
			}
			seenStatus[name] = true
			if len(states[name]) == 0 {
				states[name] = []rules.CheckState{commitStatusState(status.GetState())}
			}
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		statusOpts.Page = resp.NextPage
	}
	return states, nil
}

func checkRunState(run *github.CheckRun) rules.CheckState {
	if run.GetStatus() != "completed" {
		return rules.CheckPending
	}
	switch strings.ToLower(run.GetConclusion()) {
	case "success":
		return rules.CheckSuccess
	case "neutral":
		return rules.CheckNeutral
	case "skipped":
		return rules.CheckSkipped
	case "failure", "timed_out", "cancelled", "action_required", "startup_failure", "stale":
		return rules.CheckFailure
	case "":
		return rules.CheckPending
	default:
		return rules.CheckFailure
	}
}

func commitStatusState(state string) rules.CheckState {
	switch strings.ToLower(state) {
	case "success":
		return rules.CheckSuccess
	case "pending":
		return rules.CheckPending
	case "failure", "error":
		return rules.CheckFailure
	default:
		return rules.CheckFailure
	}
}

type unresolvedThreadsQuery struct {
	Repository struct {
		PullRequest struct {
			ReviewDecision githubv4.PullRequestReviewDecision
			ReviewThreads  struct {
				PageInfo struct {
					HasNextPage bool
					EndCursor   githubv4.String
				}
				Nodes []struct {
					IsResolved bool
				}
			} `graphql:"reviewThreads(first: 100, after: $cursor)"`
		} `graphql:"pullRequest(number: $number)"`
	} `graphql:"repository(owner: $owner, name: $name)"`
}

func fetchReviewThreads(ctx context.Context, v4 *githubv4.Client, owner, repo string, number int) (int, string, error) {
	unresolved := 0
	decision := ""
	var cursor *githubv4.String
	for {
		var q unresolvedThreadsQuery
		vars := map[string]any{
			"owner":  githubv4.String(owner),
			"name":   githubv4.String(repo),
			"number": githubv4.Int(number),
			"cursor": cursor,
		}
		if err := v4.Query(ctx, &q, vars); err != nil {
			return 0, "", errgo.Wrap(err, fmt.Sprintf("query review threads %s/%s#%d", owner, repo, number))
		}
		if q.Repository.PullRequest.ReviewDecision != "" {
			decision = string(q.Repository.PullRequest.ReviewDecision)
		}
		threads := q.Repository.PullRequest.ReviewThreads
		for _, node := range threads.Nodes {
			if !node.IsResolved {
				unresolved++
			}
		}
		if !threads.PageInfo.HasNextPage || threads.PageInfo.EndCursor == "" {
			break
		}
		cur := threads.PageInfo.EndCursor
		cursor = &cur
	}
	return unresolved, decision, nil
}

func addLabels(ctx context.Context, rest *github.Client, owner, repo string, number int, labels []string, current map[string]bool) error {
	var missing []string
	for _, label := range labels {
		if label != "" && !current[label] {
			missing = append(missing, label)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if _, _, err := rest.Issues.AddLabelsToIssue(ctx, owner, repo, number, missing); err != nil {
		return errgo.Wrap(err, fmt.Sprintf("add labels %v to %s/%s#%d", missing, owner, repo, number))
	}
	for _, label := range missing {
		current[label] = true
	}
	return nil
}

func removeLabels(ctx context.Context, rest *github.Client, owner, repo string, number int, labels []string, current map[string]bool) error {
	for _, label := range labels {
		if label == "" || !current[label] {
			continue
		}
		if _, err := rest.Issues.RemoveLabelForIssue(ctx, owner, repo, number, label); err != nil && !isNotFound(err) {
			return errgo.Wrap(err, fmt.Sprintf("remove label %q from %s/%s#%d", label, owner, repo, number))
		}
		delete(current, label)
	}
	return nil
}

func mergePR(ctx context.Context, rest *github.Client, owner, repo string, number int, method, sha string) error {
	opts := &github.PullRequestOptions{MergeMethod: method, SHA: sha}
	if _, _, err := rest.PullRequests.Merge(ctx, owner, repo, number, "", opts); err != nil {
		return errgo.Wrap(err, fmt.Sprintf("merge %s/%s#%d", owner, repo, number))
	}
	return nil
}

func updatePRBranch(ctx context.Context, rest *github.Client, owner, repo string, number int, sha string) error {
	body := github.UpdatePullRequestBranchRequest{}
	if sha != "" {
		body.ExpectedHeadSHA = &sha
	}
	_, _, err := rest.PullRequests.UpdateBranch(ctx, owner, repo, number, body)
	if err != nil {
		var accepted *github.AcceptedError
		if errors.As(err, &accepted) {
			return nil
		}
		return errgo.Wrap(err, fmt.Sprintf("update branch %s/%s#%d", owner, repo, number))
	}
	return nil
}

func listOpenPRNumbers(ctx context.Context, rest *github.Client, owner, repo string) ([]int, error) {
	opts := &github.PullRequestListOptions{State: "open", ListOptions: github.ListOptions{PerPage: 100}}
	seen := make(map[int]bool)
	var numbers []int
	for {
		prs, resp, err := rest.PullRequests.List(ctx, owner, repo, opts)
		if err != nil {
			return nil, errgo.Wrap(err, fmt.Sprintf("list open PRs %s/%s", owner, repo))
		}
		for _, pr := range prs {
			n := pr.GetNumber()
			if n != 0 && !seen[n] {
				seen[n] = true
				numbers = append(numbers, n)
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

func findChangedFile(ctx context.Context, rest *github.Client, owner, repo string, number int, path string) (bool, error) {
	opts := &github.ListOptions{PerPage: 100}
	for {
		files, resp, err := rest.PullRequests.ListFiles(ctx, owner, repo, number, opts)
		if err != nil {
			return false, errgo.Wrap(err, fmt.Sprintf("list PR files %s/%s#%d", owner, repo, number))
		}
		for _, file := range files {
			if file.GetFilename() == path || file.GetPreviousFilename() == path {
				return true, nil
			}
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return false, nil
}
