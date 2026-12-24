package bot

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/trim21/maintenance-bot/internal/store"
)

type webhookEnvelope struct {
	Action       string `json:"action"`
	Installation *struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	Repository *struct {
		Name          string `json:"name"`
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
		Owner         struct {
			Login string `json:"login"`
		} `json:"owner"`
	} `json:"repository"`
	Ref         string `json:"ref"`
	Before      string `json:"before"`
	After       string `json:"after"`
	Number      int    `json:"number"`
	PullRequest *struct {
		Number int `json:"number"`
	} `json:"pull_request"`
	CheckRun *struct {
		Name    string `json:"name"`
		HeadSHA string `json:"head_sha"`
		App     *struct {
			ID   int64  `json:"id"`
			Slug string `json:"slug"`
		} `json:"app"`
		PullRequests []struct {
			Number int `json:"number"`
		} `json:"pull_requests"`
	} `json:"check_run"`
	CheckSuite *struct {
		PullRequests []struct {
			Number int `json:"number"`
		} `json:"pull_requests"`
	} `json:"check_suite"`
	Issue *struct {
		Number      int         `json:"number"`
		PullRequest interface{} `json:"pull_request"`
	} `json:"issue"`
	Comment *struct {
		Body              string `json:"body"`
		AuthorAssociation string `json:"author_association"`
		User              *struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"user"`
	} `json:"comment"`
	AuthorAssociation string `json:"author_association"`
	SHA               string `json:"sha"`
	Context           string `json:"context"`
	RepositoriesAdded []struct {
		FullName string `json:"full_name"`
		Name     string `json:"name"`
	} `json:"repositories_added"`
	RepositoriesRemoved []struct {
		FullName string `json:"full_name"`
		Name     string `json:"name"`
	} `json:"repositories_removed"`
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes+1))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	if len(body) > maxWebhookBodyBytes {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !verifySignature(s.secret, r.Header.Get("X-Hub-Signature-256"), body) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	eventType := r.Header.Get("X-GitHub-Event")
	deliveryID := r.Header.Get("X-GitHub-Delivery")

	var env webhookEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if !isRelevantEvent(eventType) {
		w.WriteHeader(http.StatusOK)
		return
	}
	if eventType == "installation" || eventType == "installation_repositories" {
		if env.Installation == nil || env.Installation.ID == 0 {
			w.WriteHeader(http.StatusOK)
			return
		}
		jobs := installationEventJobs(eventType, env)
		s.submitWebhookJobs(w, r, deliveryID, nil, jobs)

		return
	}
	if env.Repository == nil || env.Installation == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	// Ignore check_run events produced by our own Summary check run, otherwise
	// creating the summary would trigger another rescan in a loop.
	if eventType == "check_run" && env.CheckRun != nil && env.CheckRun.App != nil {
		if (s.cfg.AppID != 0 && env.CheckRun.App.ID == s.cfg.AppID) || env.CheckRun.App.Slug == s.appSlug() {
			w.WriteHeader(http.StatusOK)
			return
		}
	}

	fullName := env.Repository.FullName
	if fullName == "" {
		fullName = env.Repository.Owner.Login + "/" + env.Repository.Name
	}
	defaultBranch := env.Repository.DefaultBranch
	if defaultBranch == "" {
		defaultBranch = "master"
	}
	var defaultBranchSHA string
	if eventType == "push" && env.Ref == "refs/heads/"+defaultBranch && env.After != "" && strings.Trim(env.After, "0") != "" {
		defaultBranchSHA = env.After
	}
	repo := store.Repo{
		FullName:         fullName,
		Owner:            env.Repository.Owner.Login,
		Name:             env.Repository.Name,
		InstallationID:   env.Installation.ID,
		DefaultBranch:    defaultBranch,
		DefaultBranchSHA: defaultBranchSHA,
	}
	if repo.Owner == "" || repo.Name == "" {
		parts := strings.SplitN(fullName, "/", 2)
		if len(parts) == 2 {
			repo.Owner, repo.Name = parts[0], parts[1]
		}
	}

	// Webhook events only re-evaluate the PRs they reference. Full repository
	// scans are explicit and scheduled separately.
	job := Job{
		Key:          repo.FullName + "#rescan",
		Repo:         repo,
		DiscoveredAt: time.Now().UnixNano(),
	}
	switch eventType {
	case "pull_request":
		pr := env.Number
		if pr == 0 && env.PullRequest != nil {
			pr = env.PullRequest.Number
		}
		if pr == 0 {
			w.WriteHeader(http.StatusOK)
			return
		}
		job.Targets = []JobTarget{{
			PR:           pr,
			NewCommit:    env.Action == "synchronize",
			DiscoveredAt: job.DiscoveredAt,
		}}
	case "pull_request_review":
		pr := 0
		if env.PullRequest != nil {
			pr = env.PullRequest.Number
		}
		if pr == 0 {
			pr = env.Number
		}
		if pr == 0 {
			w.WriteHeader(http.StatusOK)
			return
		}
		job.Targets = []JobTarget{{
			PR:           pr,
			DiscoveredAt: job.DiscoveredAt,
		}}
	case "check_run":
		if env.Action != "completed" {
			w.WriteHeader(http.StatusOK)
			return
		}
		var checkNames []string
		headSHA := ""
		if env.CheckRun != nil {
			if env.CheckRun.Name != "" {
				checkNames = []string{env.CheckRun.Name}
			}
			headSHA = env.CheckRun.HeadSHA
			for _, pr := range env.CheckRun.PullRequests {
				job.Targets = appendJobTarget(job.Targets, JobTarget{
					PR:           pr.Number,
					DiscoveredAt: job.DiscoveredAt,
					CheckOnly:    true,
					CheckNames:   checkNames,
					HeadSHA:      headSHA,
				})
			}
		}
		if len(job.Targets) == 0 && env.CheckSuite != nil {
			for _, pr := range env.CheckSuite.PullRequests {
				job.Targets = appendJobTarget(job.Targets, JobTarget{
					PR:           pr.Number,
					DiscoveredAt: job.DiscoveredAt,
					CheckOnly:    true,
					CheckNames:   checkNames,
					HeadSHA:      headSHA,
				})
			}
		}
		if len(job.Targets) == 0 && headSHA != "" {
			job.CommitTargets = []CommitTarget{{
				SHA:          headSHA,
				DiscoveredAt: job.DiscoveredAt,
				CheckNames:   checkNames,
			}}
		}
		if len(job.Targets) == 0 && len(job.CommitTargets) == 0 {
			w.WriteHeader(http.StatusOK)
			return
		}
	case "status":
		if env.SHA == "" {
			w.WriteHeader(http.StatusOK)
			return
		}
		var checkNames []string
		if env.Context != "" {
			checkNames = []string{env.Context}
		}
		job.CommitTargets = []CommitTarget{{
			SHA:          env.SHA,
			DiscoveredAt: job.DiscoveredAt,
			CheckNames:   checkNames,
		}}
	case "push":
		if env.Ref != "refs/heads/"+defaultBranch {
			w.WriteHeader(http.StatusOK)
			return
		}
		job.InvalidateConfig = true
		if env.Before != "" && strings.Trim(env.Before, "0") != "" {
			job.PreviousDefaultBranchSHA = env.Before
		} else {
			job.FullRescan = true
		}
	case "issue_comment":
		commandJob, ok := issueCommentJob(env, repo, s.appSlug())
		if !ok {
			w.WriteHeader(http.StatusOK)
			return
		}
		job = commandJob
	}
	s.submitWebhookJobs(w, r, deliveryID, &repo, []Job{job})
}

func isCoalescedRescanJob(job Job) bool {
	return job.Key != "" && job.Repo.FullName != "" && job.Key == job.Repo.FullName+"#rescan"
}

func (s *Server) submitWebhookJobs(w http.ResponseWriter, r *http.Request, deliveryID string, repo *store.Repo, jobs []Job) {
	if len(jobs) == 0 {
		w.WriteHeader(http.StatusOK)
		return
	}
	inputs := make([]store.JobInput, 0, len(jobs))
	for _, job := range jobs {
		payload, err := json.Marshal(job)
		if err != nil {
			log.Warn().Err(err).Msg("marshal webhook job failed")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		input := store.JobInput{
			Kind:        "webhook",
			Payload:     string(payload),
			AvailableAt: time.Now(),
		}
		if isCoalescedRescanJob(job) {
			input.DedupKey = job.Key
			input.Merge = mergeRescanPayloads
		}
		inputs = append(inputs, input)
	}
	inserted, err := s.store.AcceptWebhook(r.Context(), deliveryID, repo, inputs)
	if err != nil {
		log.Warn().Err(err).Str("delivery", deliveryID).Msg("accept webhook failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if inserted {
		s.signalWake()
	}
	w.WriteHeader(http.StatusOK)
}

func installationEventJobs(eventType string, env webhookEnvelope) []Job {
	installationID := env.Installation.ID
	var jobs []Job
	switch eventType {
	case "installation":
		switch env.Action {
		case "created", "unsuspend", "new_permissions_accepted":
			jobs = append(jobs, Job{
				Key:                fmt.Sprintf("installation:%d:sync", installationID),
				InstallationID:     installationID,
				SyncInstallationID: installationID,
				DiscoveredAt:       time.Now().UnixNano(),
			})
		case "deleted":
			jobs = append(jobs, Job{
				Key:                  fmt.Sprintf("installation:%d:remove", installationID),
				InstallationID:       installationID,
				RemoveInstallationID: installationID,
				DiscoveredAt:         time.Now().UnixNano(),
			})
		}
	case "installation_repositories":
		if len(env.RepositoriesAdded) > 0 {
			jobs = append(jobs, Job{
				Key:                fmt.Sprintf("installation:%d:sync", installationID),
				InstallationID:     installationID,
				SyncInstallationID: installationID,
				DiscoveredAt:       time.Now().UnixNano(),
			})
		}
		if len(env.RepositoriesRemoved) > 0 {
			names := make([]string, 0, len(env.RepositoriesRemoved))
			for _, repo := range env.RepositoriesRemoved {
				if repo.FullName != "" {
					names = append(names, repo.FullName)
				}
			}
			if len(names) > 0 {
				jobs = append(jobs, Job{
					Key:            fmt.Sprintf("repos:remove:%s", strings.Join(names, ",")),
					InstallationID: installationID,
					RemoveRepos:    names,
					DiscoveredAt:   time.Now().UnixNano(),
				})
			}
		}
	}
	return jobs
}

func issueCommentJob(env webhookEnvelope, repo store.Repo, appSlug string) (Job, bool) {
	discoveredAt := time.Now().UnixNano()
	if env.Issue == nil || env.Issue.PullRequest == nil || env.Issue.Number <= 0 || env.Comment == nil {
		return Job{}, false
	}
	if env.Comment.User != nil && strings.EqualFold(env.Comment.User.Type, "Bot") {
		return Job{}, false
	}
	association := env.Comment.AuthorAssociation
	if association == "" {
		association = env.AuthorAssociation
	}
	switch strings.ToUpper(association) {
	case "OWNER", "MEMBER", "COLLABORATOR":
	default:
		return Job{}, false
	}
	command := parseBotCommand(env.Comment.Body, appSlug)
	if command == "" {
		return Job{}, false
	}
	switch command {
	case "refresh":
		return Job{
			Key:  repo.FullName + "#rescan",
			Repo: repo,
			Targets: []JobTarget{{
				PR:           env.Issue.Number,
				DiscoveredAt: discoveredAt,
			}},
			DiscoveredAt: discoveredAt,
		}, true
	case "dequeue":
		return Job{
			Key:          fmt.Sprintf("%s#dequeue:%d", repo.FullName, env.Issue.Number),
			Repo:         repo,
			DequeuePR:    env.Issue.Number,
			DiscoveredAt: discoveredAt,
		}, true
	case "requeue":
		return Job{
			Key:          fmt.Sprintf("%s#requeue:%d", repo.FullName, env.Issue.Number),
			Repo:         repo,
			RequeuePR:    env.Issue.Number,
			DiscoveredAt: discoveredAt,
		}, true
	default:
		return Job{}, false
	}
}

func parseBotCommand(body, appSlug string) string {
	fields := strings.Fields(body)
	if len(fields) < 2 {
		return ""
	}
	mention := strings.ToLower(fields[0])
	if mention != "@maintenance-bot" && mention != "@"+strings.ToLower(appSlug) {
		return ""
	}
	switch strings.ToLower(strings.Trim(fields[1], ".,!?")) {
	case "refresh":
		return "refresh"
	case "dequeue":
		return "dequeue"
	case "requeue":
		return "requeue"
	default:
		return ""
	}
}

func isRelevantEvent(eventType string) bool {
	switch eventType {
	case "pull_request", "pull_request_review", "check_run", "status", "push", "issue_comment", "installation", "installation_repositories":
		return true
	default:
		return false
	}
}

func verifySignature(secret []byte, header string, body []byte) bool {
	if len(secret) == 0 {
		return false
	}
	const prefix = "sha256="
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	want, err := hex.DecodeString(strings.TrimPrefix(header, prefix))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	return hmac.Equal(want, mac.Sum(nil))
}
