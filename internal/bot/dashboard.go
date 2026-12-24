package bot

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

type dashboard struct {
	cfg    Config
	store  *store.Store
	engine *Engine

	httpClient    *http.Client
	authorizeURL  string
	tokenURL      string
	userURL       string
	sessionSecret []byte
	now           func() time.Time
}

func (c Config) dashboardEnabled() bool {
	return c.DashboardClientID != "" && c.DashboardClientSecret != "" && c.DashboardRedirectURL != ""
}

func newDashboard(cfg Config, st *store.Store, engine *Engine) *dashboard {
	if !cfg.dashboardEnabled() {
		return nil
	}
	secret := cfg.DashboardSessionSecret
	if secret == "" {
		secret = cfg.DashboardClientSecret
	}
	return &dashboard{
		cfg:           cfg,
		store:         st,
		engine:        engine,
		httpClient:    &http.Client{Timeout: 15 * time.Second},
		authorizeURL:  "https://github.com/login/oauth/authorize",
		tokenURL:      "https://github.com/login/oauth/access_token",
		userURL:       "https://api.github.com/user",
		sessionSecret: []byte(secret),
		now:           time.Now,
	}
}

func (d *dashboard) register(mux *http.ServeMux) {
	mux.HandleFunc("/oauth", d.handleOAuthCallback)
	mux.HandleFunc("/dashboard/login", d.handleLogin)
	mux.HandleFunc("/dashboard/logout", d.handleLogout)
	mux.HandleFunc("/dashboard", d.handleDashboard)
	mux.HandleFunc("/dashboard/pr", d.handlePRDebug)
}

type dashboardRepoView struct {
	FullName          string
	DefaultBranch     string
	UpdatedAt         string
	MigrationState    string
	MigrationPRNumber int
	MigrationPRURL    string
	MigrationError    string
}

type dashboardQueueView struct {
	Repo       string
	Queue      string
	PR         int
	EnqueuedAt string
}

type dashboardBlockView struct {
	Repo      string
	PR        int
	HeadSHA   string
	Reason    string
	UpdatedAt string
}

type dashboardJobView struct {
	ID          string
	Kind        string
	Repo        string
	PR          int
	Status      string
	Attempts    int
	LastError   string
	AvailableAt string
	UpdatedAt   string
}

type dashboardView struct {
	Login  string
	Repos  []dashboardRepoView
	Queues []dashboardQueueView
	Blocks []dashboardBlockView
	Jobs   []dashboardJobView
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05 UTC")
}

func (d *dashboard) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	login, ok := d.requireLogin(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	repos, err := d.store.ListReposByOwner(ctx, login)
	if err != nil {
		log.Warn().Err(err).Msg("dashboard list repos failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	queues, err := d.store.ListQueueEntriesByOwner(ctx, login)
	if err != nil {
		log.Warn().Err(err).Msg("dashboard list queue entries failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	blocks, err := d.store.ListQueueBlocksByOwner(ctx, login)
	if err != nil {
		log.Warn().Err(err).Msg("dashboard list queue blocks failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	jobs, err := d.store.ListJobs(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("dashboard list jobs failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	view := dashboardView{Login: login}
	for _, repo := range repos {
		view.Repos = append(view.Repos, dashboardRepoView{
			FullName:          repo.FullName,
			DefaultBranch:     repo.DefaultBranch,
			UpdatedAt:         formatTime(repo.UpdatedAt),
			MigrationState:    repo.MigrationState,
			MigrationPRNumber: repo.MigrationPRNumber,
			MigrationPRURL:    repo.MigrationPRURL,
			MigrationError:    repo.MigrationError,
		})
	}
	for _, entry := range queues {
		view.Queues = append(view.Queues, dashboardQueueView{
			Repo:       entry.Repo,
			Queue:      entry.QueueName,
			PR:         entry.PRNumber,
			EnqueuedAt: formatTime(entry.EnqueuedAt),
		})
	}
	for _, block := range blocks {
		view.Blocks = append(view.Blocks, dashboardBlockView{
			Repo:      block.Repo,
			PR:        block.PRNumber,
			HeadSHA:   block.HeadSHA,
			Reason:    block.Reason,
			UpdatedAt: formatTime(block.UpdatedAt),
		})
	}
	for _, record := range jobs {
		var job Job
		if err := json.Unmarshal([]byte(record.Payload), &job); err != nil {
			continue
		}
		if job.Repo.FullName == "" {
			continue
		}
		owner := job.Repo.Owner
		if owner == "" {
			owner, _, _ = strings.Cut(job.Repo.FullName, "/")
		}
		if !strings.EqualFold(owner, login) {
			continue
		}
		pr := job.DequeuePR
		if pr == 0 {
			pr = job.RequeuePR
		}
		if pr == 0 && len(job.Targets) > 0 {
			pr = job.Targets[0].PR
		}
		lastError := record.LastError
		if lastError == ErrRepoLocked.Error() {
			lastError = ""
		}
		view.Jobs = append(view.Jobs, dashboardJobView{
			ID:          record.ID,
			Kind:        record.Kind,
			Repo:        job.Repo.FullName,
			PR:          pr,
			Status:      record.Status,
			Attempts:    record.Attempts,
			LastError:   lastError,
			AvailableAt: formatTime(record.AvailableAt),
			UpdatedAt:   formatTime(record.UpdatedAt),
		})
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_ = dashboardTemplates.ExecuteTemplate(w, "dashboard.html", view)
}

type prCheckView struct {
	Name   string
	States []string
}

type prDebugView struct {
	Login       string
	Repos       []dashboardRepoView
	Repo        string
	PR          int
	Error       string
	State       *rules.PRState
	CreatedAt   string
	Checks      []prCheckView
	Evaluations []rules.RuleEvaluation
}

func (d *dashboard) handlePRDebug(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	login, ok := d.requireLogin(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	repos, err := d.store.ListReposByOwner(ctx, login)
	if err != nil {
		log.Warn().Err(err).Msg("dashboard list repos failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	view := prDebugView{Login: login}
	for _, repo := range repos {
		view.Repos = append(view.Repos, dashboardRepoView{
			FullName:          repo.FullName,
			DefaultBranch:     repo.DefaultBranch,
			UpdatedAt:         formatTime(repo.UpdatedAt),
			MigrationState:    repo.MigrationState,
			MigrationPRNumber: repo.MigrationPRNumber,
			MigrationPRURL:    repo.MigrationPRURL,
			MigrationError:    repo.MigrationError,
		})
	}
	view.Repo = strings.TrimSpace(r.URL.Query().Get("repo"))
	prParam := strings.TrimSpace(r.URL.Query().Get("pr"))
	if view.Repo != "" {
		pr, parseErr := strconv.Atoi(prParam)
		if parseErr != nil || pr <= 0 {
			view.Error = "PR number must be a positive integer"
			renderPRDebug(w, http.StatusBadRequest, view)
			return
		}
		view.PR = pr
		repo, err := d.store.GetRepo(ctx, view.Repo)
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if err != nil {
			log.Warn().Err(err).Msg("dashboard get repo failed")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !strings.EqualFold(repo.Owner, login) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if d.engine == nil {
			view.Error = "engine is not configured"
			renderPRDebug(w, http.StatusOK, view)
			return
		}
		result, configErr, err := d.engine.DebugPR(ctx, repo, pr)
		if err != nil {
			log.Warn().Err(err).Str("repo", repo.FullName).Int("pr", pr).Msg("debug PR failed")
			view.Error = err.Error()
			renderPRDebug(w, http.StatusOK, view)
			return
		}
		if configErr != nil {
			if configErr.kind == ConfigErrorNotFound {
				view.Error = "repository has no config file on the default branch"
			} else {
				view.Error = configErr.Error()
			}
			renderPRDebug(w, http.StatusOK, view)
			return
		}
		view.State = result.State
		view.CreatedAt = result.State.CreatedAt.UTC().Format("2006-01-02 15:04:05 UTC")
		view.Evaluations = result.Evaluations
		for name, states := range result.State.AllChecks {
			item := prCheckView{Name: name}
			for _, state := range states {
				item.States = append(item.States, string(state))
			}
			view.Checks = append(view.Checks, item)
		}
	}
	renderPRDebug(w, http.StatusOK, view)
}

func renderPRDebug(w http.ResponseWriter, status int, view prDebugView) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = dashboardTemplates.ExecuteTemplate(w, "pr_debug.html", view)
}
