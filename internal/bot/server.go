package bot

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/trim21/maintenance-bot/internal/store"
)

const maxWebhookBodyBytes = 5 << 20

type Job struct {
	Key                  string
	Repo                 store.Repo
	FocusPR              int
	NewCommitPR          int
	DequeuePR            int
	RequeuePR            int
	RefreshDefaultBranch bool
	InstallationID       int64
	SyncInstallationID   int64
	RemoveInstallationID int64
	RemoveRepos          []string
}

type Dispatcher struct {
	ctx     context.Context
	handler func(context.Context, Job)

	mu      sync.Mutex
	cond    *sync.Cond
	queue   []Job
	pending map[string]bool
	active  map[string]bool
	rerun   map[string]Job
	stopped bool
	wg      sync.WaitGroup
}

func NewDispatcher(ctx context.Context, workers int, handler func(context.Context, Job)) *Dispatcher {
	if workers <= 0 {
		workers = 1
	}
	d := &Dispatcher{
		ctx:     ctx,
		handler: handler,
		pending: make(map[string]bool),
		active:  make(map[string]bool),
		rerun:   make(map[string]Job),
	}
	d.cond = sync.NewCond(&d.mu)
	d.wg.Add(workers)
	for i := 0; i < workers; i++ {
		go d.worker()
	}
	return d
}

func (d *Dispatcher) Enqueue(job Job) {
	if job.Key == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if d.active[job.Key] {
		d.rerun[job.Key] = job
		return
	}
	if d.pending[job.Key] {
		return
	}
	d.pending[job.Key] = true
	d.queue = append(d.queue, job)
	d.cond.Signal()
}

func (d *Dispatcher) worker() {
	defer d.wg.Done()
	for {
		d.mu.Lock()
		for len(d.queue) == 0 && !d.stopped {
			d.cond.Wait()
		}
		if len(d.queue) == 0 && d.stopped {
			d.mu.Unlock()
			return
		}
		job := d.queue[0]
		d.queue = d.queue[1:]
		delete(d.pending, job.Key)
		d.active[job.Key] = true
		d.mu.Unlock()

		d.handler(d.ctx, job)

		d.mu.Lock()
		delete(d.active, job.Key)
		if next, ok := d.rerun[job.Key]; ok {
			delete(d.rerun, job.Key)
			if !d.pending[next.Key] && !d.stopped {
				d.pending[next.Key] = true
				d.queue = append(d.queue, next)
			}
		}
		d.cond.Broadcast()
		d.mu.Unlock()
	}
}

func (d *Dispatcher) Stop() {
	d.mu.Lock()
	d.stopped = true
	d.cond.Broadcast()
	d.mu.Unlock()
	d.wg.Wait()
}

type Server struct {
	cfg        Config
	store      *store.Store
	engine     *Engine
	dispatcher *Dispatcher
	cancel     context.CancelFunc
	secret     []byte
}

func NewServer(cfg Config, st *store.Store, engine *Engine) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:    cfg,
		store:  st,
		engine: engine,
		cancel: cancel,
		secret: []byte(cfg.WebhookSecret),
	}
	s.dispatcher = NewDispatcher(ctx, cfg.Concurrency, s.handleJob)
	return s
}

var (
	indexPage = template.Must(template.New("index").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>maintenance-bot</title>
</head>
<body>
  <h1>maintenance-bot</h1>
  <p>GitHub pull request automation: labels, auto-merge and a custom merge queue.</p>
  <p><a href="https://github.com/apps/{{.Slug}}/installations/new">Install on GitHub</a></p>
  <p>After installing, add <code>.github/maintenance-bot.yml</code> to the repositories you want to manage.</p>
</body>
</html>
`))
	setupPage = template.Must(template.New("setup").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>maintenance-bot installed</title>
</head>
<body>
  <h1>maintenance-bot installed</h1>
  {{if .InstallationID}}<p>Installation ID: <code>{{.InstallationID}}</code></p>{{end}}
  <p>Next step: add <code>.github/maintenance-bot.yml</code> to the repositories you want to manage.</p>
  <p>See the <a href="https://github.com/trim21/maintenance-bot">README</a> for configuration and permissions.</p>
</body>
</html>
`))
)

func (s *Server) appSlug() string {
	if s.cfg.AppSlug != "" {
		return s.cfg.AppSlug
	}
	return "maintenance-bot"
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = indexPage.Execute(w, map[string]string{"Slug": s.appSlug()})
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	installationID := r.URL.Query().Get("installation_id")
	if installationID != "" {
		log.Info().Str("installation_id", installationID).Str("action", r.URL.Query().Get("setup_action")).Msg("github app installed")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = setupPage.Execute(w, map[string]string{"InstallationID": installationID})
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/webhook", s.handleWebhook)
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/setup", s.handleSetup)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

func (s *Server) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.dispatcher.Stop()
}

func (s *Server) handleJob(ctx context.Context, job Job) {
	var err error
	switch {
	case job.SyncInstallationID > 0:
		var repos []store.Repo
		repos, err = s.engine.SyncInstallation(ctx, job.SyncInstallationID)
		if err == nil {
			for _, repo := range repos {
				s.enqueueRescan(repo, 0, 0)
			}
		}
	case job.RemoveInstallationID > 0:
		err = s.engine.RemoveInstallation(ctx, job.RemoveInstallationID)
	case len(job.RemoveRepos) > 0:
		err = s.engine.RemoveRepos(ctx, job.RemoveRepos)
	case job.DequeuePR > 0:
		err = s.engine.DequeuePR(ctx, &job.Repo, job.DequeuePR)
	case job.RequeuePR > 0:
		err = s.engine.RequeuePR(ctx, &job.Repo, job.RequeuePR)
	default:
		if job.RefreshDefaultBranch {
			if refreshErr := s.engine.RefreshDefaultBranch(ctx, &job.Repo); refreshErr != nil {
				log.Warn().Err(refreshErr).Str("repo", job.Repo.FullName).Msg("refresh default branch failed")
			}
		}
		err = s.engine.Rescan(ctx, &job.Repo, job.FocusPR, job.NewCommitPR)
	}
	if err != nil {
		log.Warn().Err(err).
			Str("repo", job.Repo.FullName).
			Int("focus_pr", job.FocusPR).
			Int("new_commit_pr", job.NewCommitPR).
			Int("dequeue_pr", job.DequeuePR).
			Int("requeue_pr", job.RequeuePR).
			Int64("installation_id", job.InstallationID).
			Msg("job failed")
	}
}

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
	After       string `json:"after"`
	Number      int    `json:"number"`
	PullRequest *struct {
		Number int `json:"number"`
	} `json:"pull_request"`
	CheckRun *struct {
		HeadSHA string `json:"head_sha"`
		App     *struct {
			ID   int64  `json:"id"`
			Slug string `json:"slug"`
		} `json:"app"`
		PullRequests []struct {
			Number int `json:"number"`
		} `json:"pull_requests"`
	} `json:"check_run"`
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
	isNew, err := s.store.MarkDelivery(r.Context(), deliveryID)
	if err != nil {
		log.Warn().Err(err).Str("delivery", deliveryID).Msg("delivery dedup failed")
	}
	if !isNew {
		w.WriteHeader(http.StatusOK)
		return
	}
	if eventType == "installation" || eventType == "installation_repositories" {
		if env.Installation == nil || env.Installation.ID == 0 {
			w.WriteHeader(http.StatusOK)
			return
		}
		s.handleInstallationEvents(eventType, env)
		w.WriteHeader(http.StatusOK)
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
	if err := s.store.UpsertRepo(r.Context(), repo); err != nil {
		log.Warn().Err(err).Str("repo", fullName).Msg("upsert repo failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// PR-scoped events only re-evaluate the affected PR; repository-wide
	// events (push, status, scheduled idle scans) scan all open PRs in
	// ascending PR number order.
	focusPR := 0
	newCommitPR := 0
	switch eventType {
	case "pull_request":
		focusPR = env.Number
		if focusPR == 0 && env.PullRequest != nil {
			focusPR = env.PullRequest.Number
		}
		if env.Action == "synchronize" {
			newCommitPR = focusPR
		}
	case "pull_request_review":
		if env.PullRequest != nil {
			focusPR = env.PullRequest.Number
		}
		if focusPR == 0 {
			focusPR = env.Number
		}
	case "check_run":
		if env.Action != "completed" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if env.CheckRun != nil && len(env.CheckRun.PullRequests) > 0 {
			focusPR = env.CheckRun.PullRequests[0].Number
		}
	case "push":
		if env.Ref != "refs/heads/"+defaultBranch {
			w.WriteHeader(http.StatusOK)
			return
		}
		s.engine.InvalidateConfig(repo.FullName)
	case "issue_comment":
		s.handleIssueComment(env, repo)
		w.WriteHeader(http.StatusOK)
		return
	}
	if s.engine != nil {
		s.enqueueRescan(repo, focusPR, newCommitPR)
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleInstallationEvents(eventType string, env webhookEnvelope) {
	installationID := env.Installation.ID
	switch eventType {
	case "installation":
		switch env.Action {
		case "created", "unsuspend", "new_permissions_accepted":
			s.dispatcher.Enqueue(Job{
				Key:                fmt.Sprintf("installation:%d:sync", installationID),
				InstallationID:     installationID,
				SyncInstallationID: installationID,
			})
		case "deleted":
			s.dispatcher.Enqueue(Job{
				Key:                  fmt.Sprintf("installation:%d:remove", installationID),
				InstallationID:       installationID,
				RemoveInstallationID: installationID,
			})
		}
	case "installation_repositories":
		if len(env.RepositoriesAdded) > 0 {
			s.dispatcher.Enqueue(Job{
				Key:                fmt.Sprintf("installation:%d:sync", installationID),
				InstallationID:     installationID,
				SyncInstallationID: installationID,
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
				s.dispatcher.Enqueue(Job{
					Key:            fmt.Sprintf("repos:remove:%s", strings.Join(names, ",")),
					InstallationID: installationID,
					RemoveRepos:    names,
				})
			}
		}
	}
}

func (s *Server) handleIssueComment(env webhookEnvelope, repo store.Repo) {
	if env.Issue == nil || env.Issue.PullRequest == nil || env.Issue.Number <= 0 || env.Comment == nil {
		return
	}
	if env.Comment.User != nil && strings.EqualFold(env.Comment.User.Type, "Bot") {
		return
	}
	association := env.Comment.AuthorAssociation
	if association == "" {
		association = env.AuthorAssociation
	}
	switch strings.ToUpper(association) {
	case "OWNER", "MEMBER", "COLLABORATOR":
	default:
		return
	}
	command := parseBotCommand(env.Comment.Body, s.appSlug())
	if command == "" || s.engine == nil {
		return
	}
	switch command {
	case "refresh":
		s.enqueueRescan(repo, env.Issue.Number, 0)
	case "dequeue":
		s.dispatcher.Enqueue(Job{
			Key:       fmt.Sprintf("%s#dequeue:%d", repo.FullName, env.Issue.Number),
			Repo:      repo,
			DequeuePR: env.Issue.Number,
		})
	case "requeue":
		s.dispatcher.Enqueue(Job{
			Key:       fmt.Sprintf("%s#requeue:%d", repo.FullName, env.Issue.Number),
			Repo:      repo,
			RequeuePR: env.Issue.Number,
		})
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

func (s *Server) enqueueRescan(repo store.Repo, focusPR, newCommitPR int) {
	s.dispatcher.Enqueue(Job{
		Key:         fmt.Sprintf("%s#rescan", repo.FullName),
		Repo:        repo,
		FocusPR:     focusPR,
		NewCommitPR: newCommitPR,
	})
}

func (s *Server) RunScanner(ctx context.Context) {
	if s.cfg.ScanInterval <= 0 {
		return
	}
	tick := time.Minute
	if s.cfg.ScanInterval < tick {
		tick = s.cfg.ScanInterval
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cutoff := time.Now().Add(-s.cfg.ScanInterval).Unix()
			repos, err := s.store.ListIdleRepos(ctx, cutoff)
			if err != nil {
				log.Warn().Err(err).Msg("scan: list idle repos failed")
				continue
			}
			for _, repo := range repos {
				s.dispatcher.Enqueue(Job{
					Key:                  fmt.Sprintf("%s#rescan", repo.FullName),
					Repo:                 repo,
					RefreshDefaultBranch: true,
				})
			}
			_ = s.store.CleanupDeliveries(ctx, 24*time.Hour)
			_ = s.store.CleanupCheckRuns(ctx, 7*24*time.Hour)
		}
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
