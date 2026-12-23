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

type JobTarget struct {
	PR           int
	NewCommit    bool
	DiscoveredAt int64
	CheckOnly    bool
	CheckNames   []string
	HeadSHA      string
}

type CommitTarget struct {
	SHA          string
	DiscoveredAt int64
	CheckNames   []string
}

type Job struct {
	Key                      string
	Repo                     store.Repo
	Targets                  []JobTarget
	CommitTargets            []CommitTarget
	FullRescan               bool
	PreviousDefaultBranchSHA string
	DequeuePR                int
	RequeuePR                int
	RefreshDefaultBranch     bool
	InvalidateConfig         bool
	DiscoveredAt             int64
	InstallationID           int64
	SyncInstallationID       int64
	RemoveInstallationID     int64
	RemoveRepos              []string
}

func (j *Job) UnmarshalJSON(data []byte) error {
	type jobAlias Job
	var decoded jobAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var legacy struct {
		FocusPR     int
		NewCommitPR int
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return err
	}
	*j = Job(decoded)
	if legacy.FocusPR > 0 {
		j.Targets = appendJobTarget(j.Targets, JobTarget{
			PR:           legacy.FocusPR,
			NewCommit:    legacy.NewCommitPR == legacy.FocusPR,
			DiscoveredAt: j.DiscoveredAt,
		})
		return nil
	}
	if legacy.NewCommitPR > 0 {
		return nil
	}
	if !j.FullRescan && len(j.Targets) == 0 && len(j.CommitTargets) == 0 &&
		j.PreviousDefaultBranchSHA == "" && j.DequeuePR == 0 && j.RequeuePR == 0 &&
		j.SyncInstallationID == 0 && j.RemoveInstallationID == 0 && len(j.RemoveRepos) == 0 {
		j.FullRescan = true
	}
	return nil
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
	ctx        context.Context
	cancel     context.CancelFunc
	secret     []byte
	wake       chan struct{}
	workerWG   sync.WaitGroup
	jobHandler func(context.Context, Job) error
}

func NewServer(cfg Config, st *store.Store, engine *Engine) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:    cfg,
		store:  st,
		engine: engine,
		ctx:    ctx,
		cancel: cancel,
		secret: []byte(cfg.WebhookSecret),
		wake:   make(chan struct{}, 1),
	}
	s.jobHandler = s.handleJob
	s.startWorkers(cfg.Concurrency)
	return s
}

type landingPageView struct {
	Slug             string
	DashboardEnabled bool
	Login            string
}

type setupPageView struct {
	InstallationID   string
	DashboardEnabled bool
	Login            string
}

var (
	indexPage = template.Must(template.New("index").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>maintenance-bot - GitHub pull request automation</title>
  <link rel="stylesheet" href="/dashboard/static/style.css">
</head>
<body>
<header>
  <nav><strong>maintenance-bot</strong></nav>
  <nav>
  {{if .DashboardEnabled}}
    {{if .Login}}
    <span class="muted">Signed in as <strong>{{.Login}}</strong></span>
    <a href="/dashboard">Open dashboard</a>
    <a href="/dashboard/logout">Logout</a>
    {{else}}
    <a href="/dashboard/login">Sign in with GitHub</a>
    {{end}}
  {{end}}
  </nav>
</header>
<main>
  <h1>GitHub pull request automation</h1>
  <p class="lead">maintenance-bot manages pull requests in the repositories where you install its GitHub App:</p>
  <ul class="features">
    <li><strong>Labels</strong> &mdash; automatically add, remove, or switch labels based on repository rules.</li>
    <li><strong>Auto-merge</strong> &mdash; merge pull requests (merge, squash, or rebase) once your conditions match.</li>
    <li><strong>Merge queue</strong> &mdash; a built-in serial merge queue that merges PRs one at a time without GitHub's native merge queue.</li>
    <li><strong>PR checks</strong> &mdash; reports rule evaluation in <code>Summary</code>, <code>Configuration</code>, and <code>Merge Queue</code> check runs.</li>
  </ul>
  <div class="actions">
    <a class="button primary" href="https://github.com/apps/{{.Slug}}/installations/new">Install on GitHub</a>
    {{if .DashboardEnabled}}
      {{if .Login}}<a class="button" href="/dashboard">Open dashboard</a>{{else}}<a class="button" href="/dashboard/login">Sign in to dashboard</a>{{end}}
    {{end}}
  </div>
  <h2>Getting started</h2>
  <ol class="steps">
    <li>Install the GitHub App on your account or organization and choose the repositories to manage.</li>
    <li>Add <code>.github/maintenance-bot.yaml</code> to each repository to define label, auto-merge, and merge queue rules.</li>
    <li>Open a pull request: maintenance-bot reports its evaluation in check runs and reacts to <code>@{{.Slug}} refresh</code>, <code>dequeue</code>, and <code>requeue</code> comments.</li>
    {{if .DashboardEnabled}}<li>Sign in to the dashboard with GitHub to review repositories, merge queues, jobs, and PR rule evaluation.</li>{{end}}
  </ol>
  <p class="muted">See the <a href="https://github.com/trim21/maintenance-bot#readme">documentation</a> for configuration syntax and deployment details.</p>
</main>
</body>
</html>
`))
	setupPage = template.Must(template.New("setup").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>maintenance-bot installed</title>
  <link rel="stylesheet" href="/dashboard/static/style.css">
</head>
<body>
<header>
  <nav><strong>maintenance-bot</strong></nav>
  <nav>
  {{if .DashboardEnabled}}
    {{if .Login}}
    <span class="muted">Signed in as <strong>{{.Login}}</strong></span>
    <a href="/dashboard">Open dashboard</a>
    <a href="/dashboard/logout">Logout</a>
    {{else}}
    <a href="/dashboard/login">Sign in with GitHub</a>
    {{end}}
  {{end}}
  </nav>
</header>
<main>
  <h1>maintenance-bot installed</h1>
  {{if .InstallationID}}<p>Installation ID: <code>{{.InstallationID}}</code></p>{{end}}
  <p>maintenance-bot is now managing the repositories you selected. Next steps:</p>
  <ol class="steps">
    <li>Add <code>.github/maintenance-bot.yaml</code> to each repository you want to manage.</li>
    <li>Open a pull request and check the <code>Summary</code>, <code>Configuration</code>, and <code>Merge Queue</code> check runs.</li>
    {{if .DashboardEnabled}}<li>Sign in to the dashboard with GitHub to review repositories, merge queues, jobs, and PR rule evaluation.</li>{{end}}
  </ol>
  <div class="actions">
    {{if .DashboardEnabled}}
      {{if .Login}}<a class="button primary" href="/dashboard">Open dashboard</a>{{else}}<a class="button primary" href="/dashboard/login">Sign in to dashboard</a>{{end}}
    {{end}}
    <a class="button" href="/">Home</a>
    <a class="button" href="https://github.com/trim21/maintenance-bot">README</a>
  </div>
</main>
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

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request, dash *dashboard) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	view := landingPageView{
		Slug:             s.appSlug(),
		DashboardEnabled: dash != nil,
	}
	if dash != nil {
		if login, ok := dash.currentLogin(r); ok {
			view.Login = login
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = indexPage.Execute(w, view)
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request, dash *dashboard) {
	installationID := r.URL.Query().Get("installation_id")
	if installationID != "" {
		log.Info().Str("installation_id", installationID).Str("action", r.URL.Query().Get("setup_action")).Msg("github app installed")
	}
	view := setupPageView{
		InstallationID:   installationID,
		DashboardEnabled: dash != nil,
	}
	if dash != nil {
		if login, ok := dash.currentLogin(r); ok {
			view.Login = login
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = setupPage.Execute(w, view)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	dash := newDashboard(s.cfg, s.store, s.engine)
	mux.HandleFunc("/webhook", s.handleWebhook)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.handleIndex(w, r, dash)
	})
	mux.HandleFunc("/setup", func(w http.ResponseWriter, r *http.Request) {
		s.handleSetup(w, r, dash)
	})
	mux.HandleFunc("/dashboard/static/style.css", handleStyle)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	if dash != nil {
		dash.register(mux)
	}
	return mux
}

func (s *Server) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.workerWG.Wait()
}

func (s *Server) handleJob(ctx context.Context, job Job) error {
	var err error
	switch {
	case job.SyncInstallationID > 0:
		var repos []store.Repo
		repos, err = s.engine.SyncInstallation(ctx, job.SyncInstallationID)
		if err == nil {
			for _, repo := range repos {
				if enqueueErr := s.enqueueFullRescan(ctx, repo, false); enqueueErr != nil {
					log.Warn().Err(enqueueErr).Str("repo", repo.FullName).Msg("enqueue installation rescan failed")
				}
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
		if job.InvalidateConfig && s.engine != nil {
			s.engine.InvalidateConfig(job.Repo.FullName)
		}
		if job.RefreshDefaultBranch {
			if refreshErr := s.engine.RefreshDefaultBranch(ctx, &job.Repo); refreshErr != nil {
				log.Warn().Err(refreshErr).Str("repo", job.Repo.FullName).Msg("refresh default branch failed")
			}
		}
		discoveredAt := time.Now()
		if job.DiscoveredAt > 0 {
			discoveredAt = time.Unix(0, job.DiscoveredAt)
		}
		opts := RescanOptions{
			FullRescan:    job.FullRescan,
			DiscoveredAt:  discoveredAt,
			ConfigBaseSHA: job.PreviousDefaultBranchSHA,
		}
		if !job.InvalidateConfig {
			opts.ConfigBaseSHA = ""
		}
		for _, target := range job.Targets {
			at := discoveredAt
			if target.DiscoveredAt > 0 {
				at = time.Unix(0, target.DiscoveredAt)
			}
			opts.Targets = append(opts.Targets, RescanTarget{
				PR:           target.PR,
				NewCommit:    target.NewCommit,
				DiscoveredAt: at,
				CheckOnly:    target.CheckOnly,
				CheckNames:   target.CheckNames,
				HeadSHA:      target.HeadSHA,
			})
		}
		for _, target := range job.CommitTargets {
			at := discoveredAt
			if target.DiscoveredAt > 0 {
				at = time.Unix(0, target.DiscoveredAt)
			}
			opts.CommitTargets = append(opts.CommitTargets, RescanCommitTarget{
				SHA:          target.SHA,
				DiscoveredAt: at,
				CheckNames:   target.CheckNames,
			})
		}
		err = s.engine.RescanWithOptions(ctx, &job.Repo, opts)
	}
	if err != nil {
		log.Warn().Err(err).
			Str("repo", job.Repo.FullName).
			Int("targets", len(job.Targets)).
			Int("commit_targets", len(job.CommitTargets)).
			Bool("full_rescan", job.FullRescan).
			Int("dequeue_pr", job.DequeuePR).
			Int("requeue_pr", job.RequeuePR).
			Int64("installation_id", job.InstallationID).
			Msg("job failed")
	}
	return err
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
			cutoff := time.Now().Add(-s.cfg.ScanInterval)
			repos, err := s.store.ListIdleRepos(ctx, cutoff)
			if err != nil {
				log.Warn().Err(err).Msg("scan: list idle repos failed")
				continue
			}
			for _, repo := range repos {
				if err := s.enqueueFullRescan(ctx, repo, true); err != nil {
					log.Warn().Err(err).Str("repo", repo.FullName).Msg("enqueue idle rescan failed")
				}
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
