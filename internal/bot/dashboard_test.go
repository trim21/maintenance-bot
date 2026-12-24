package bot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v94/github"

	"github.com/trim21/maintenance-bot/internal/store"
)

func dashboardTestConfig() Config {
	return Config{
		WebhookSecret:          "secret",
		DashboardClientID:      "client-id",
		DashboardClientSecret:  "client-secret",
		DashboardRedirectURL:   "https://example.test/oauth",
		DashboardSessionSecret: "session-secret",
	}
}

func newDashboardTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestDashboardDisabledWithoutOAuthSecret(t *testing.T) {
	s := &Server{cfg: Config{WebhookSecret: "secret"}}
	handler := s.Handler()
	for _, path := range []string{"/dashboard", "/dashboard/pr", "/dashboard/login", "/oauth"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}

func TestDashboardLoginRedirect(t *testing.T) {
	s := &Server{cfg: dashboardTestConfig()}
	handler := s.Handler()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard/login", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /dashboard/login = %d", rec.Code)
	}
	location, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse location: %v", err)
	}
	if location.Scheme != "https" || location.Host != "github.com" || location.Path != "/login/oauth/authorize" {
		t.Fatalf("authorize url = %s", location)
	}
	if location.Query().Get("client_id") != "client-id" {
		t.Fatalf("client_id = %q", location.Query().Get("client_id"))
	}
	if location.Query().Get("redirect_uri") != "https://example.test/oauth" {
		t.Fatalf("redirect_uri = %q", location.Query().Get("redirect_uri"))
	}
	state := location.Query().Get("state")
	if state == "" {
		t.Fatal("missing oauth state")
	}
	var stateCookie *http.Cookie
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == dashboardStateCookie {
			stateCookie = cookie
		}
	}
	if stateCookie == nil || stateCookie.Value != state || !stateCookie.HttpOnly {
		t.Fatalf("state cookie = %+v", stateCookie)
	}
}

func TestDashboardOAuthCallback(t *testing.T) {
	st := newDashboardTestStore(t)
	var tokenForm url.Values
	var authHeader string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.Method != http.MethodPost {
				t.Errorf("token method = %s", r.Method)
			}
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse form: %v", err)
			}
			tokenForm = r.PostForm
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"tok-123","token_type":"bearer"}`)
		case "/user":
			authHeader = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"login":"alice"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	cfg := dashboardTestConfig()
	d := newDashboard(cfg, st, nil)
	d.tokenURL = ts.URL + "/token"
	d.userURL = ts.URL + "/user"
	d.httpClient = ts.Client()

	req := httptest.NewRequest(http.MethodGet, "/oauth?code=abc&state=xyz", nil)
	req.AddCookie(&http.Cookie{Name: dashboardStateCookie, Value: "xyz"})
	rec := httptest.NewRecorder()
	d.handleOAuthCallback(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/dashboard" {
		t.Fatalf("callback = %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if tokenForm.Get("client_id") != "client-id" || tokenForm.Get("client_secret") != "client-secret" ||
		tokenForm.Get("code") != "abc" || tokenForm.Get("redirect_uri") != "https://example.test/oauth" {
		t.Fatalf("token form = %v", tokenForm)
	}
	if authHeader != "Bearer tok-123" {
		t.Fatalf("user authorization = %q", authHeader)
	}
	var sessionCookie *http.Cookie
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == dashboardSessionCookie {
			sessionCookie = cookie
		}
	}
	if sessionCookie == nil || sessionCookie.Value == "" || !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("session cookie = %+v", sessionCookie)
	}
	if login, ok := d.parseSession(sessionCookie.Value); !ok || login != "alice" {
		t.Fatalf("parse session = %q, %v", login, ok)
	}
	if _, ok := d.parseSession(sessionCookie.Value + "tampered"); ok {
		t.Fatal("tampered session accepted")
	}
	originalNow := d.now
	d.now = func() time.Time { return originalNow().Add(dashboardSessionTTL + time.Minute) }
	if _, ok := d.parseSession(sessionCookie.Value); ok {
		t.Fatal("expired session accepted")
	}
	d.now = originalNow

	badReq := httptest.NewRequest(http.MethodGet, "/oauth?code=abc&state=other", nil)
	badReq.AddCookie(&http.Cookie{Name: dashboardStateCookie, Value: "xyz"})
	badRec := httptest.NewRecorder()
	d.handleOAuthCallback(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("bad state status = %d", badRec.Code)
	}
}

func TestDashboardFiltersByOwner(t *testing.T) {
	ctx := context.Background()
	st := newDashboardTestStore(t)
	for _, repo := range []store.Repo{
		{FullName: "alice/repo", Owner: "alice", Name: "repo", InstallationID: 1},
		{FullName: "bob/repo", Owner: "bob", Name: "repo", InstallationID: 2},
	} {
		if err := st.UpsertRepo(ctx, repo); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Enqueue(ctx, "alice/repo", "default", 2, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(ctx, "bob/repo", "default", 9, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.SetQueueBlock(ctx, "alice/repo", 2, "sha-a", "alice-blocked"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetQueueBlock(ctx, "bob/repo", 9, "sha-b", "bob-secret-blocker"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueJob(ctx, "webhook", `{"Repo":{"FullName":"alice/repo","Owner":"alice"},"FocusPR":2}`, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueJob(ctx, "webhook", `{"Repo":{"FullName":"alice/repo","Owner":"alice"},"FocusPR":3}`, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueJob(ctx, "webhook", `{"Repo":{"FullName":"bob/repo","Owner":"bob"},"FocusPR":9}`, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		job, err := st.ClaimJob(ctx, "test-worker", time.Minute)
		if err != nil || job == nil {
			t.Fatalf("ClaimJob = %+v, %v", job, err)
		}
		var payload Job
		if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
			t.Fatal(err)
		}
		errText := payload.Repo.Owner + "-job-error"
		if payload.Repo.Owner == "alice" && len(payload.Targets) > 0 && payload.Targets[0].PR == 2 {
			errText = ErrRepoLocked.Error()
		}
		if err := st.RetryJob(ctx, job.ID, "test-worker", errText, 0); err != nil {
			t.Fatal(err)
		}
	}

	s := &Server{cfg: dashboardTestConfig(), store: st}
	handler := s.Handler()
	d := newDashboard(s.cfg, st, nil)
	session, err := d.issueSession("alice")
	if err != nil {
		t.Fatal(err)
	}

	unauth := httptest.NewRecorder()
	handler.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if unauth.Code != http.StatusFound || unauth.Header().Get("Location") != "/dashboard/login" {
		t.Fatalf("unauthenticated dashboard = %d %q", unauth.Code, unauth.Header().Get("Location"))
	}

	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: session})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("dashboard = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"alice/repo", "alice-blocked", "alice-job-error"} {
		if !strings.Contains(body, want) {
			t.Fatalf("dashboard missing %q", want)
		}
	}
	for _, unwanted := range []string{"bob/repo", "bob-secret-blocker", "bob-job-error", ErrRepoLocked.Error()} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("dashboard should not show %q", unwanted)
		}
	}
}

func TestDashboardPRDebug(t *testing.T) {
	ctx := context.Background()
	st := newDashboardTestStore(t)
	repo := store.Repo{
		FullName:         "alice/repo",
		Owner:            "alice",
		Name:             "repo",
		InstallationID:   1,
		DefaultBranch:    "main",
		DefaultBranchSHA: "sha-1",
	}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertRepo(ctx, store.Repo{FullName: "bob/repo", Owner: "bob", Name: "repo", InstallationID: 2}); err != nil {
		t.Fatal(err)
	}
	configYAML := "pull_request_rules:\n  - name: conflicts\n    conditions:\n      - conflict\n    actions:\n      label:\n        add: [conflict]\n"
	if err := st.PutConfigCache(ctx, "alice/repo", "sha-1", ".github/maintenance-bot.yaml", configYAML); err != nil {
		t.Fatal(err)
	}
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/repos/alice/repo/pulls/1" {
			return jsonHTTPResponse(req, http.StatusOK, `{
				"number":1,"state":"closed","title":"Fix bug",
				"head":{"sha":"head-sha","ref":"feature"},
				"base":{"sha":"base-sha","ref":"main"},
				"user":{"login":"alice"},
				"created_at":"2026-01-01T00:00:00Z"
			}`), nil
		}
		return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}

	s := &Server{cfg: dashboardTestConfig(), store: st, engine: engine}
	handler := s.Handler()
	d := newDashboard(s.cfg, st, engine)
	session, err := d.issueSession("alice")
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/dashboard/pr?repo=alice/repo&pr=1", nil)
	req.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: session})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PR debug = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"Fix bug", "conflicts", "not matched", "label"} {
		if !strings.Contains(body, want) {
			t.Fatalf("PR debug missing %q", want)
		}
	}

	forbiddenReq := httptest.NewRequest(http.MethodGet, "/dashboard/pr?repo=bob/repo&pr=1", nil)
	forbiddenReq.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: session})
	forbiddenRec := httptest.NewRecorder()
	handler.ServeHTTP(forbiddenRec, forbiddenReq)
	if forbiddenRec.Code != http.StatusForbidden {
		t.Fatalf("foreign repo debug = %d", forbiddenRec.Code)
	}

	pageReq := httptest.NewRequest(http.MethodGet, "/dashboard/pr", nil)
	pageReq.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: session})
	pageRec := httptest.NewRecorder()
	handler.ServeHTTP(pageRec, pageReq)
	if pageRec.Code != http.StatusOK || !strings.Contains(pageRec.Body.String(), "alice/repo") || strings.Contains(pageRec.Body.String(), "bob/repo") {
		t.Fatalf("PR debug form = %d %s", pageRec.Code, pageRec.Body.String())
	}
}

func TestLoadDashboardConfigFromEnv(t *testing.T) {
	t.Setenv("CONCURRENCY", "")
	t.Setenv("SCAN_INTERVAL", "")
	t.Setenv("AUTO_MIGRATE", "")
	t.Setenv("MIGRATION_START", "")
	t.Setenv("MIGRATION_WEEKS", "")
	t.Setenv("GITHUB_APP_ID", "123")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----")
	t.Setenv("GITHUB_APP_PRIVATE_KEY_FILE", "")
	t.Setenv("GITHUB_WEBHOOK_SECRET", "secret")
	t.Setenv("GITHUB_CLIENT_ID", "")
	t.Setenv("GITHUB_CLIENT_SECRET", "")
	t.Setenv("DASHBOARD_OAUTH_REDIRECT_URL", "")
	t.Setenv("DASHBOARD_SESSION_SECRET", "")

	cfg, err := LoadConfigFromEnv()
	if err != nil {
		t.Fatalf("LoadConfigFromEnv: %v", err)
	}
	if cfg.DashboardClientID != "Iv23liLCej2V68rcJYXk" || cfg.DashboardRedirectURL != "https://maintenance-bot.trim21.me/oauth" || cfg.DashboardClientSecret != "" {
		t.Fatalf("default dashboard config = %+v", cfg)
	}

	t.Setenv("GITHUB_CLIENT_ID", "custom-id")
	t.Setenv("GITHUB_CLIENT_SECRET", "custom-secret")
	t.Setenv("DASHBOARD_OAUTH_REDIRECT_URL", "https://example.test/oauth")
	t.Setenv("DASHBOARD_SESSION_SECRET", "custom-session")
	cfg, err = LoadConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DashboardClientID != "custom-id" || cfg.DashboardClientSecret != "custom-secret" ||
		cfg.DashboardRedirectURL != "https://example.test/oauth" || cfg.DashboardSessionSecret != "custom-session" {
		t.Fatalf("custom dashboard config = %+v", cfg)
	}

	t.Setenv("DASHBOARD_SESSION_SECRET", "")
	cfg, err = LoadConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DashboardSessionSecret != "custom-secret" {
		t.Fatalf("session secret fallback = %q", cfg.DashboardSessionSecret)
	}
}

func TestDashboardStyleRoute(t *testing.T) {
	s := &Server{cfg: dashboardTestConfig()}
	handler := s.Handler()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard/static/style.css", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/css") ||
		!strings.Contains(rec.Body.String(), ".condition-tree") {
		t.Fatalf("style route = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}
