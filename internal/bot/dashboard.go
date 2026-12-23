package bot

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

const (
	dashboardStateCookie   = "maintenance_bot_oauth_state"
	dashboardSessionCookie = "maintenance_bot_session"
	dashboardSessionTTL    = 7 * 24 * time.Hour
	oauthResponseLimit     = 1 << 20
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

type dashboardSession struct {
	Login string `json:"login"`
	Exp   int64  `json:"exp"`
}

func (d *dashboard) issueSession(login string) (string, error) {
	payload, err := json.Marshal(dashboardSession{
		Login: login,
		Exp:   d.now().Add(dashboardSessionTTL).Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("marshal session: %w", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, d.sessionSecret)
	_, _ = mac.Write([]byte(encoded))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + signature, nil
}

func (d *dashboard) parseSession(value string) (string, bool) {
	encoded, signature, ok := strings.Cut(value, ".")
	if !ok || encoded == "" || signature == "" {
		return "", false
	}
	got, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return "", false
	}
	mac := hmac.New(sha256.New, d.sessionSecret)
	_, _ = mac.Write([]byte(encoded))
	if !hmac.Equal(got, mac.Sum(nil)) {
		return "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	var session dashboardSession
	if err := json.Unmarshal(payload, &session); err != nil {
		return "", false
	}
	if session.Login == "" || session.Exp <= d.now().Unix() {
		return "", false
	}
	return session.Login, true
}

func (d *dashboard) currentLogin(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(dashboardSessionCookie)
	if err != nil {
		return "", false
	}
	return d.parseSession(cookie.Value)
}

func (d *dashboard) requireLogin(w http.ResponseWriter, r *http.Request) (string, bool) {
	login, ok := d.currentLogin(r)
	if !ok {
		http.Redirect(w, r, "/dashboard/login", http.StatusFound)
		return "", false
	}
	return login, true
}

func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if i := strings.IndexByte(proto, ','); i >= 0 {
		proto = proto[:i]
	}
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

func (d *dashboard) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var stateBytes [32]byte
	if _, err := rand.Read(stateBytes[:]); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	state := hex.EncodeToString(stateBytes[:])
	http.SetCookie(w, &http.Cookie{
		Name:     dashboardStateCookie,
		Value:    state,
		Path:     "/",
		MaxAge:   600,
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	authorize, err := url.Parse(d.authorizeURL)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	query := authorize.Query()
	query.Set("client_id", d.cfg.DashboardClientID)
	query.Set("redirect_uri", d.cfg.DashboardRedirectURL)
	query.Set("state", state)
	authorize.RawQuery = query.Encode()
	http.Redirect(w, r, authorize.String(), http.StatusFound)
}

func (d *dashboard) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	stateCookie, err := r.Cookie(dashboardStateCookie)
	if err != nil || stateCookie.Value == "" || query.Get("state") == "" {
		http.Error(w, "invalid oauth state", http.StatusBadRequest)
		return
	}
	if !hmac.Equal([]byte(stateCookie.Value), []byte(query.Get("state"))) {
		http.Error(w, "invalid oauth state", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     dashboardStateCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	if oauthErr := query.Get("error"); oauthErr != "" {
		description := query.Get("error_description")
		if description == "" {
			description = oauthErr
		}
		http.Error(w, "github authorization failed: "+description, http.StatusBadRequest)
		return
	}
	code := query.Get("code")
	if code == "" {
		http.Error(w, "missing oauth code", http.StatusBadRequest)
		return
	}
	accessToken, err := d.exchangeOAuthCode(r.Context(), code)
	if err != nil {
		log.Warn().Err(err).Msg("dashboard oauth code exchange failed")
		http.Error(w, "github authorization failed", http.StatusBadGateway)
		return
	}
	login, err := d.fetchGitHubLogin(r.Context(), accessToken)
	if err != nil {
		log.Warn().Err(err).Msg("dashboard fetch github user failed")
		http.Error(w, "github authorization failed", http.StatusBadGateway)
		return
	}
	session, err := d.issueSession(login)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     dashboardSessionCookie,
		Value:    session,
		Path:     "/",
		MaxAge:   int(dashboardSessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/dashboard", http.StatusFound)
}

func (d *dashboard) exchangeOAuthCode(ctx context.Context, code string) (string, error) {
	form := url.Values{}
	form.Set("client_id", d.cfg.DashboardClientID)
	form.Set("client_secret", d.cfg.DashboardClientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", d.cfg.DashboardRedirectURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("build oauth token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "maintenance-bot")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request oauth token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, oauthResponseLimit))
	if err != nil {
		return "", fmt.Errorf("read oauth token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("oauth token endpoint returned %d", resp.StatusCode)
	}
	var payload struct {
		AccessToken      string `json:"access_token"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("decode oauth token response: %w", err)
	}
	if payload.Error != "" {
		return "", fmt.Errorf("oauth token error: %s (%s)", payload.Error, payload.ErrorDescription)
	}
	if payload.AccessToken == "" {
		return "", errors.New("oauth token response has no access_token")
	}
	return payload.AccessToken, nil
}

func (d *dashboard) fetchGitHubLogin(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.userURL, nil)
	if err != nil {
		return "", fmt.Errorf("build github user request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "maintenance-bot")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request github user: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, oauthResponseLimit))
	if err != nil {
		return "", fmt.Errorf("read github user response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github user endpoint returned %d", resp.StatusCode)
	}
	var payload struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("decode github user response: %w", err)
	}
	if payload.Login == "" {
		return "", errors.New("github user response has no login")
	}
	return payload.Login, nil
}

func (d *dashboard) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     dashboardSessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusFound)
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

func formatUnix(sec int64) string {
	if sec <= 0 {
		return ""
	}
	return time.Unix(sec, 0).UTC().Format("2006-01-02 15:04:05 UTC")
}

func formatUnixNano(ns int64) string {
	if ns <= 0 {
		return ""
	}
	return time.Unix(0, ns).UTC().Format("2006-01-02 15:04:05 UTC")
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
			UpdatedAt:         formatUnix(repo.UpdatedAt),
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
			EnqueuedAt: formatUnixNano(entry.EnqueuedAt),
		})
	}
	for _, block := range blocks {
		view.Blocks = append(view.Blocks, dashboardBlockView{
			Repo:      block.Repo,
			PR:        block.PRNumber,
			HeadSHA:   block.HeadSHA,
			Reason:    block.Reason,
			UpdatedAt: formatUnix(block.UpdatedAt),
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
		pr := job.FocusPR
		if pr == 0 {
			pr = job.NewCommitPR
		}
		if pr == 0 {
			pr = job.DequeuePR
		}
		if pr == 0 {
			pr = job.RequeuePR
		}
		view.Jobs = append(view.Jobs, dashboardJobView{
			ID:          record.ID,
			Kind:        record.Kind,
			Repo:        job.Repo.FullName,
			PR:          pr,
			Status:      record.Status,
			Attempts:    record.Attempts,
			LastError:   record.LastError,
			AvailableAt: formatUnixNano(record.AvailableAt),
			UpdatedAt:   formatUnixNano(record.UpdatedAt),
		})
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_ = dashboardPage.Execute(w, view)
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
			UpdatedAt:         formatUnix(repo.UpdatedAt),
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
		result, err := d.engine.DebugPR(ctx, repo, pr)
		if errors.Is(err, ErrConfigNotFound) {
			view.Error = "repository has no config file on the default branch"
			renderPRDebug(w, http.StatusOK, view)
			return
		}
		if err != nil {
			view.Error = err.Error()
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
	_ = prDebugPage.Execute(w, view)
}

func renderConditionTree(res rules.ConditionResult) template.HTML {
	var b strings.Builder
	renderConditionNode(&b, res)
	return template.HTML(b.String())
}

func renderConditionNode(b *strings.Builder, res rules.ConditionResult) {
	status := "fail"
	label := "FAIL"
	if res.Matched {
		status = "pass"
		label = "PASS"
	}
	b.WriteString(`<ul class="condition-tree"><li><span class="cond ` + status + `">` + label + `</span> `)
	if len(res.Children) > 0 {
		b.WriteString(`<span class="cond-group">` + html.EscapeString(res.Text) + `</span>`)
		for _, child := range res.Children {
			renderConditionNode(b, child)
		}
	} else {
		b.WriteString(`<code>` + html.EscapeString(res.Text) + `</code>`)
	}
	b.WriteString(`</li></ul>`)
}

var dashboardFuncs = template.FuncMap{
	"describeActions": rules.DescribeActions,
	"renderCondition": renderConditionTree,
	"safeURL": func(raw string) string {
		if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") {
			return raw
		}
		return ""
	},
}

const dashboardStyle = `<style>
body{font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif;max-width:1180px;margin:0 auto;padding:1rem 1.25rem;line-height:1.45;color:#1f2328;background:#fff}
a{color:#0969da;text-decoration:none}a:hover{text-decoration:underline}
header{display:flex;justify-content:space-between;align-items:center;gap:1rem;flex-wrap:wrap;margin-bottom:1rem}
nav{display:flex;gap:1rem;align-items:center;flex-wrap:wrap}
h1{font-size:1.35rem;margin:.5rem 0}h2{font-size:1.1rem;margin:1.5rem 0 .5rem}
table{border-collapse:collapse;width:100%;margin:.5rem 0 1rem}
th,td{border:1px solid #d0d7de;padding:.4rem .55rem;text-align:left;vertical-align:top;font-size:.9rem}
th{background:#f6f8fa;white-space:nowrap}
code{background:#f6f8fa;padding:.1rem .25rem;border-radius:4px;font-size:.86em;word-break:break-word}
.muted{color:#57606a}.empty{color:#57606a;font-style:italic}
.error{padding:.75rem;background:#ffebe9;border:1px solid #ff8182;border-radius:6px;margin:.75rem 0}
.pass{color:#1a7f37;font-weight:600}.fail{color:#cf222e;font-weight:600}
.cond{display:inline-block;min-width:2.8em;font-size:.75rem}
.cond-tree,.condition-tree{list-style:none;padding-left:1.25rem;margin:.15rem 0}
.condition-tree li{border-left:2px solid #d0d7de;padding-left:.6rem;margin:.15rem 0}
form{display:flex;gap:.5rem;flex-wrap:wrap;align-items:end;margin:.75rem 0}
label{display:flex;flex-direction:column;font-size:.85rem;gap:.2rem}
input,select,button{font:inherit;padding:.35rem .5rem}
button{cursor:pointer}
</style>`

var dashboardPage = template.Must(template.New("dashboard").Funcs(dashboardFuncs).Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>maintenance-bot dashboard</title>` + dashboardStyle + `</head>
<body>
<header>
  <nav><a href="/dashboard">Dashboard</a><a href="/dashboard/pr">PR debug</a></nav>
  <nav><span class="muted">Signed in as <strong>{{.Login}}</strong></span><a href="/dashboard/logout">Logout</a></nav>
</header>
<main>
<h1>maintenance-bot dashboard</h1>

<h2>Repositories and migration</h2>
{{if .Repos}}
<table>
<thead><tr><th>Repository</th><th>Default branch</th><th>Updated</th><th>Migration</th><th>Migration PR</th></tr></thead>
<tbody>
{{range .Repos}}
<tr>
  <td><a href="/dashboard/pr?repo={{.FullName}}"><code>{{.FullName}}</code></a></td>
  <td>{{.DefaultBranch}}</td>
  <td>{{.UpdatedAt}}</td>
  <td>{{if .MigrationState}}{{.MigrationState}}{{else}}<span class="muted">-</span>{{end}}{{if .MigrationError}}<div class="fail">{{.MigrationError}}</div>{{end}}</td>
  <td>{{if .MigrationPRURL}}<a href="{{safeURL .MigrationPRURL}}">PR #{{.MigrationPRNumber}}</a>{{else if .MigrationPRNumber}}PR #{{.MigrationPRNumber}}{{else}}<span class="muted">-</span>{{end}}</td>
</tr>
{{end}}
</tbody>
</table>
{{else}}<p class="empty">No repositories owned by this GitHub account.</p>{{end}}

<h2>Merge queues</h2>
{{if .Queues}}
<table>
<thead><tr><th>Repository</th><th>Queue</th><th>PR</th><th>Enqueued at</th></tr></thead>
<tbody>
{{range .Queues}}
<tr><td><code>{{.Repo}}</code></td><td>{{.Queue}}</td><td>#{{.PR}}</td><td>{{.EnqueuedAt}}</td></tr>
{{end}}
</tbody>
</table>
{{else}}<p class="empty">No queued pull requests.</p>{{end}}

<h2>Queue blocks</h2>
{{if .Blocks}}
<table>
<thead><tr><th>Repository</th><th>PR</th><th>Head SHA</th><th>Reason</th><th>Updated</th></tr></thead>
<tbody>
{{range .Blocks}}
<tr><td><code>{{.Repo}}</code></td><td>#{{.PR}}</td><td><code>{{.HeadSHA}}</code></td><td>{{.Reason}}</td><td>{{.UpdatedAt}}</td></tr>
{{end}}
</tbody>
</table>
{{else}}<p class="empty">No queue blocks.</p>{{end}}

<h2>Jobs and recent failures</h2>
{{if .Jobs}}
<table>
<thead><tr><th>Repository</th><th>Kind</th><th>PR</th><th>Status</th><th>Attempts</th><th>Available at</th><th>Updated</th><th>Last error</th></tr></thead>
<tbody>
{{range .Jobs}}
<tr><td><code>{{.Repo}}</code></td><td>{{.Kind}}</td><td>{{if .PR}}#{{.PR}}{{else}}<span class="muted">-</span>{{end}}</td><td>{{.Status}}</td><td>{{.Attempts}}</td><td>{{.AvailableAt}}</td><td>{{.UpdatedAt}}</td><td>{{if .LastError}}<span class="fail">{{.LastError}}</span>{{else}}<span class="muted">-</span>{{end}}</td></tr>
{{end}}
</tbody>
</table>
{{else}}<p class="empty">No active jobs.</p>{{end}}
</main>
</body>
</html>
`))

var prDebugPage = template.Must(template.New("prdebug").Funcs(dashboardFuncs).Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>PR rule debug - maintenance-bot</title>` + dashboardStyle + `</head>
<body>
<header>
  <nav><a href="/dashboard">Dashboard</a><a href="/dashboard/pr">PR debug</a></nav>
  <nav><span class="muted">Signed in as <strong>{{.Login}}</strong></span><a href="/dashboard/logout">Logout</a></nav>
</header>
<main>
<h1>PR rule debug</h1>
<form method="get" action="/dashboard/pr">
  <label>Repository
    <input name="repo" value="{{.Repo}}" list="owned-repos" placeholder="owner/repo" required>
    <datalist id="owned-repos">{{range .Repos}}<option value="{{.FullName}}">{{end}}</datalist>
  </label>
  <label>PR number
    <input name="pr" value="{{if .PR}}{{.PR}}{{end}}" type="number" min="1" required>
  </label>
  <button type="submit">Evaluate</button>
</form>
<p class="muted">Read-only evaluation of the repository's current rules against the PR state. Nothing on GitHub is modified.</p>
{{if .Error}}<div class="error">{{.Error}}</div>{{end}}
{{if .State}}
<h2>PR #{{.State.Number}}: {{.State.Title}}</h2>
<table>
<tbody>
<tr><th>Author</th><td>{{.State.Author}}</td></tr>
<tr><th>Branches</th><td><code>{{.State.HeadBranch}}</code> &rarr; <code>{{.State.BaseBranch}}</code></td></tr>
<tr><th>Created</th><td>{{.CreatedAt}}</td></tr>
<tr><th>Flags</th><td>{{if .State.Draft}}draft{{end}} {{if .State.Conflict}}conflict{{end}} {{if .State.Merged}}merged{{end}} {{if .State.Closed}}closed{{end}} <span class="muted">commits behind: {{.State.CommitsBehind}}</span></td></tr>
<tr><th>Labels</th><td>{{range $label := .State.Labels}}<code>{{$label}}</code> {{else}}<span class="muted">-</span>{{end}}</td></tr>
<tr><th>Approved by</th><td>{{range $i, $user := .State.ApprovedBy}}{{if $i}}, {{end}}{{$user}}{{else}}<span class="muted">-</span>{{end}}</td></tr>
<tr><th>Changes requested by</th><td>{{range $i, $user := .State.ChangesRequestedBy}}{{if $i}}, {{end}}{{$user}}{{else}}<span class="muted">-</span>{{end}}</td></tr>
<tr><th>Unresolved threads</th><td>{{.State.UnresolvedThreads}}{{if .State.ReviewDecision}} <span class="muted">(review decision: {{.State.ReviewDecision}})</span>{{end}}</td></tr>
{{if .Checks}}<tr><th>Checks</th><td>{{range .Checks}}<div><code>{{.Name}}</code>: {{range $i, $state := .States}}{{if $i}}, {{end}}{{$state}}{{end}}</div>{{end}}</td></tr>{{end}}
</tbody>
</table>

<h2>Rules ({{len .Evaluations}} evaluated)</h2>
{{if .Evaluations}}
{{range .Evaluations}}
<details open>
  <summary><strong>{{.Rule.Name}}</strong> — {{if .Result.Matched}}<span class="pass">matched</span>{{else}}<span class="fail">not matched</span>{{end}} <span class="muted">({{describeActions .Rule.Actions}})</span></summary>
  {{renderCondition .Result}}
  {{if .Implicit}}<div><strong>Implicit conditions</strong>{{range .Implicit}}{{renderCondition .}}{{end}}</div>{{end}}
</details>
{{end}}
{{else}}<p class="empty">No pull request rules configured.</p>{{end}}
{{end}}
</main>
</body>
</html>
`))
