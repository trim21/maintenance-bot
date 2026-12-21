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

	"github.com/trim21/maintenance-bot/internal/rules"
)

var ErrConfigNotFound = errors.New("maintenance-bot config not found")

func isNotFound(err error) bool {
	var ghErr *github.ErrorResponse
	if errors.As(err, &ghErr) && ghErr.Response != nil {
		return ghErr.Response.StatusCode == http.StatusNotFound
	}
	return false
}

func fetchConfigContent(ctx context.Context, rest *github.Client, owner, repo, ref, path string) (string, error) {
	file, _, _, err := rest.Repositories.GetContents(ctx, owner, repo, path, &github.RepositoryContentGetOptions{Ref: ref})
	if err != nil {
		if isNotFound(err) {
			return "", ErrConfigNotFound
		}
		return "", fmt.Errorf("fetch config %s/%s %s: %w", owner, repo, path, err)
	}
	if file == nil {
		return "", ErrConfigNotFound
	}
	if file.GetSize() > rules.MaxConfigBytes {
		return "", fmt.Errorf("config too large: %d bytes", file.GetSize())
	}
	content, err := file.GetContent()
	if err != nil {
		return "", fmt.Errorf("decode config %s/%s %s: %w", owner, repo, path, err)
	}
	return content, nil
}

func fetchPRState(ctx context.Context, rest *github.Client, v4 *githubv4.Client, cfg *rules.Config, owner, repo string, number int) (*rules.PRState, *github.PullRequest, error) {
	pr, _, err := rest.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return nil, nil, fmt.Errorf("get pull request %s/%s#%d: %w", owner, repo, number, err)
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
		BaseBranch: pr.GetBase().GetRef(),
		HeadBranch: pr.GetHead().GetRef(),
		Author:     pr.GetUser().GetLogin(),
		Labels:     make(map[string]bool),
		Draft:      pr.GetDraft(),
		Merged:     pr.GetMerged() || pr.MergedAt != nil,
		Closed:     pr.GetState() == "closed",
		CreatedAt:  pr.GetCreatedAt().Time,
		Now:        time.Now(),
		Checks:     make(map[string]rules.CheckState),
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

	approvedBy, changesRequestedBy, err := fetchReviewers(ctx, rest, owner, repo, number)
	if err != nil {
		return nil, nil, err
	}
	state.ApprovedBy = approvedBy
	state.ChangesRequestedBy = changesRequestedBy

	checks, err := fetchChecks(ctx, rest, owner, repo, pr.GetHead().GetSHA())
	if err != nil {
		return nil, nil, err
	}
	state.Checks = checks

	if cfg != nil && cfg.NeedsReviewThreads() && v4 != nil {
		unresolved, err := fetchUnresolvedThreads(ctx, v4, owner, repo, number)
		if err != nil {
			return nil, nil, err
		}
		state.UnresolvedThreads = unresolved
	}
	return state, pr, nil
}

func fetchCommitsBehind(ctx context.Context, rest *github.Client, owner, repo string, pr *github.PullRequest) (int, error) {
	baseSHA := pr.GetBase().GetSHA()
	headSHA := pr.GetHead().GetSHA()
	if baseSHA == "" || headSHA == "" {
		return 0, nil
	}
	cmp, _, err := rest.Repositories.CompareCommits(ctx, owner, repo, baseSHA, headSHA, &github.ListOptions{PerPage: 1})
	if err != nil {
		return 0, fmt.Errorf("compare %s/%s %s...%s: %w", owner, repo, baseSHA, headSHA, err)
	}
	return cmp.GetBehindBy(), nil
}

func fetchReviewers(ctx context.Context, rest *github.Client, owner, repo string, number int) (approved, changesRequested []string, err error) {
	latest := make(map[string]string)
	opts := &github.ListOptions{PerPage: 100}
	for page := 0; page < 10; page++ {
		reviews, resp, err := rest.PullRequests.ListReviews(ctx, owner, repo, number, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("list reviews %s/%s#%d: %w", owner, repo, number, err)
		}
		for _, review := range reviews {
			login := review.GetUser().GetLogin()
			if login == "" {
				continue
			}
			switch review.GetState() {
			case "APPROVED":
				latest[login] = "APPROVED"
			case "CHANGES_REQUESTED":
				latest[login] = "CHANGES_REQUESTED"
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
	for login, reviewState := range latest {
		switch reviewState {
		case "APPROVED":
			approved = append(approved, login)
		case "CHANGES_REQUESTED":
			changesRequested = append(changesRequested, login)
		}
	}
	sort.Strings(approved)
	sort.Strings(changesRequested)
	return approved, changesRequested, nil
}

func fetchChecks(ctx context.Context, rest *github.Client, owner, repo, sha string) (map[string]rules.CheckState, error) {
	type runInfo struct {
		id    int64
		state rules.CheckState
	}
	runs := make(map[string]runInfo)
	filterAll := "all"
	opts := &github.ListCheckRunsOptions{Filter: &filterAll, ListOptions: github.ListOptions{PerPage: 100}}
	for page := 0; page < 5; page++ {
		res, resp, err := rest.Checks.ListCheckRunsForRef(ctx, owner, repo, sha, opts)
		if err != nil {
			return nil, fmt.Errorf("list check runs %s/%s@%s: %w", owner, repo, sha, err)
		}
		for _, run := range res.CheckRuns {
			name := run.GetName()
			if name == "" {
				continue
			}
			id := run.GetID()
			if old, ok := runs[name]; ok && old.id > id {
				continue
			}
			runs[name] = runInfo{id: id, state: checkRunState(run)}
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	states := make(map[string]rules.CheckState, len(runs))
	for name, info := range runs {
		states[name] = info.state
	}

	statusOpts := &github.ListOptions{PerPage: 100}
	seenStatus := make(map[string]bool)
	for page := 0; page < 3; page++ {
		statuses, resp, err := rest.Repositories.ListStatuses(ctx, owner, repo, sha, statusOpts)
		if err != nil {
			return nil, fmt.Errorf("list statuses %s/%s@%s: %w", owner, repo, sha, err)
		}
		for _, status := range statuses {
			name := status.GetContext()
			if name == "" || seenStatus[name] {
				continue
			}
			seenStatus[name] = true
			if _, exists := states[name]; !exists {
				states[name] = commitStatusState(status.GetState())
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
			ReviewThreads struct {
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

func fetchUnresolvedThreads(ctx context.Context, v4 *githubv4.Client, owner, repo string, number int) (int, error) {
	unresolved := 0
	var cursor *githubv4.String
	for page := 0; page < 5; page++ {
		var q unresolvedThreadsQuery
		vars := map[string]any{
			"owner":  githubv4.String(owner),
			"name":   githubv4.String(repo),
			"number": githubv4.Int(number),
			"cursor": cursor,
		}
		if err := v4.Query(ctx, &q, vars); err != nil {
			return 0, fmt.Errorf("query review threads %s/%s#%d: %w", owner, repo, number, err)
		}
		threads := q.Repository.PullRequest.ReviewThreads
		for _, node := range threads.Nodes {
			if !node.IsResolved {
				unresolved++
			}
		}
		if !threads.PageInfo.HasNextPage {
			break
		}
		cur := threads.PageInfo.EndCursor
		cursor = &cur
	}
	return unresolved, nil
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
		return fmt.Errorf("add labels %v to %s/%s#%d: %w", missing, owner, repo, number, err)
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
			return fmt.Errorf("remove label %q from %s/%s#%d: %w", label, owner, repo, number, err)
		}
		delete(current, label)
	}
	return nil
}

func mergePR(ctx context.Context, rest *github.Client, owner, repo string, number int, method, sha string) error {
	opts := &github.PullRequestOptions{MergeMethod: method, SHA: sha}
	if _, _, err := rest.PullRequests.Merge(ctx, owner, repo, number, "", opts); err != nil {
		return fmt.Errorf("merge %s/%s#%d: %w", owner, repo, number, err)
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
		return fmt.Errorf("update branch %s/%s#%d: %w", owner, repo, number, err)
	}
	return nil
}

func listOpenPRNumbers(ctx context.Context, rest *github.Client, owner, repo string) ([]int, error) {
	opts := &github.PullRequestListOptions{State: "open", ListOptions: github.ListOptions{PerPage: 100}}
	seen := make(map[int]bool)
	var numbers []int
	for page := 0; page < 10; page++ {
		prs, resp, err := rest.PullRequests.List(ctx, owner, repo, opts)
		if err != nil {
			return nil, fmt.Errorf("list open PRs %s/%s: %w", owner, repo, err)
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
	return numbers, nil
}

func createCheckRun(ctx context.Context, rest *github.Client, owner, repo, headSHA, name, title, summary, conclusion string) error {
	status := "completed"
	opts := github.CreateCheckRunOptions{
		Name:       name,
		HeadSHA:    headSHA,
		Status:     &status,
		Conclusion: &conclusion,
		Output: &github.CheckRunOutput{
			Title:   &title,
			Summary: &summary,
		},
	}
	if _, _, err := rest.Checks.CreateCheckRun(ctx, owner, repo, opts); err != nil {
		return fmt.Errorf("create %s check run %s/%s@%s: %w", name, owner, repo, headSHA, err)
	}
	return nil
}

func createSummaryCheck(ctx context.Context, rest *github.Client, owner, repo, headSHA, title, summary string) error {
	return createCheckRun(ctx, rest, owner, repo, headSHA, "Summary", title, summary, "success")
}

func findChangedFile(ctx context.Context, rest *github.Client, owner, repo string, number int, path string) (bool, error) {
	opts := &github.ListOptions{PerPage: 100}
	for page := 0; page < 5; page++ {
		files, resp, err := rest.PullRequests.ListFiles(ctx, owner, repo, number, opts)
		if err != nil {
			return false, fmt.Errorf("list PR files %s/%s#%d: %w", owner, repo, number, err)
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

func checkPRConfig(ctx context.Context, rest *github.Client, owner, repo string, number int, headSHA, configPath string) error {
	changed, err := findChangedFile(ctx, rest, owner, repo, number, configPath)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}

	content, err := fetchConfigContent(ctx, rest, owner, repo, headSHA, configPath)
	if errors.Is(err, ErrConfigNotFound) {
		return createCheckRun(ctx, rest, owner, repo, headSHA, "Configuration", "Configuration file removed", fmt.Sprintf("`%s` was removed in this pull request.", configPath), "neutral")
	}
	if err != nil {
		return createCheckRun(ctx, rest, owner, repo, headSHA, "Configuration", "Invalid configuration file", fmt.Sprintf("Failed to read `%s`:\n\n```\n%s\n```", configPath, err.Error()), "failure")
	}
	if _, parseErr := rules.ParseConfig([]byte(content)); parseErr != nil {
		summary := fmt.Sprintf("`%s` is not a valid maintenance-bot configuration:\n\n```\n%s\n```", configPath, parseErr.Error())
		return createCheckRun(ctx, rest, owner, repo, headSHA, "Configuration", "Invalid configuration file", summary, "failure")
	}
	return createCheckRun(ctx, rest, owner, repo, headSHA, "Configuration", "Configuration file is valid", fmt.Sprintf("`%s` passed validation.", configPath), "success")
}
