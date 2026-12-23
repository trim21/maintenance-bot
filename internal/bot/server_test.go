package bot

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/trim21/maintenance-bot/internal/store"
)

func TestVerifySignature(t *testing.T) {
	secret := []byte("topsecret")
	body := []byte(`{"hello":"world"}`)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	good := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	if !verifySignature(secret, good, body) {
		t.Fatal("valid signature rejected")
	}
	if verifySignature(secret, "sha256=deadbeef", body) {
		t.Fatal("invalid signature accepted")
	}
	if verifySignature(secret, good, []byte("other")) {
		t.Fatal("modified body accepted")
	}
	if verifySignature(secret, "bad", body) {
		t.Fatal("bad prefix accepted")
	}
	if verifySignature(secret, "sha256=zzzz", body) {
		t.Fatal("bad hex accepted")
	}
	if verifySignature(nil, good, body) {
		t.Fatal("nil secret accepted")
	}
}

func TestIsRelevantEvent(t *testing.T) {
	for _, ev := range []string{"pull_request", "pull_request_review", "check_run", "status", "push", "issue_comment", "installation", "installation_repositories"} {
		if !isRelevantEvent(ev) {
			t.Fatalf("%q should be relevant", ev)
		}
	}
	for _, ev := range []string{"ping", "issues", ""} {
		if isRelevantEvent(ev) {
			t.Fatalf("%q should not be relevant", ev)
		}
	}
}

func signedRequest(t *testing.T, secret []byte, event, delivery, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewBufferString(body))
	req.Header.Set("X-GitHub-Event", event)
	if delivery != "" {
		req.Header.Set("X-GitHub-Delivery", delivery)
	}
	req.Header.Set("Content-Type", "application/json")
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	return req
}

func newTestServer(t *testing.T) (*Server, chan Job) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	jobs := make(chan Job, 32)
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:    Config{WebhookSecret: "secret"},
		store:  st,
		engine: &Engine{},
		ctx:    ctx,
		cancel: cancel,
		secret: []byte("secret"),
		wake:   make(chan struct{}, 1),
	}
	s.jobHandler = func(_ context.Context, job Job) error {
		jobs <- job
		return nil
	}
	s.startWorkers(1)
	t.Cleanup(s.Stop)
	return s, jobs
}

func pullRequestEnvelope(action string, number int) string {
	return `{
		"action":"` + action + `",
		"installation":{"id":123},
		"repository":{"name":"demo","full_name":"trim21/demo","default_branch":"main","owner":{"login":"trim21"}},
		"number":` + itoa(number) + `,
		"pull_request":{"number":` + itoa(number) + `}
	}`
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func receiveJob(t *testing.T, jobs chan Job) Job {
	t.Helper()
	select {
	case job := <-jobs:
		return job
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job")
		return Job{}
	}
}

func expectNoJob(t *testing.T, jobs chan Job) {
	t.Helper()
	select {
	case job := <-jobs:
		t.Fatalf("unexpected job: %+v", job)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestWebhookHandler(t *testing.T) {
	s, jobs := newTestServer(t)
	handler := s.Handler()

	// Method and signature validation.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/webhook", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /webhook = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader("{}"))
	req.Header.Set("X-Hub-Signature-256", "sha256=bad")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d", rec.Code)
	}

	// Healthz.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok") {
		t.Fatalf("healthz = %d %q", rec.Code, rec.Body.String())
	}

	// Irrelevant event.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "ping", "d-ping", pullRequestEnvelope("opened", 7)))
	if rec.Code != http.StatusOK {
		t.Fatalf("ping = %d", rec.Code)
	}
	expectNoJob(t, jobs)

	// Missing installation/repository is ignored.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "pull_request", "d-empty", `{"action":"opened"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("empty payload = %d", rec.Code)
	}
	expectNoJob(t, jobs)

	// Invalid JSON.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "pull_request", "d-badjson", `{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json = %d", rec.Code)
	}

	// pull_request opened.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "pull_request", "d-pr1", pullRequestEnvelope("opened", 7)))
	if rec.Code != http.StatusOK {
		t.Fatalf("pull_request = %d", rec.Code)
	}
	job := receiveJob(t, jobs)
	if len(job.Targets) != 1 || job.Targets[0].PR != 7 || job.Targets[0].NewCommit || job.FullRescan ||
		job.Repo.FullName != "trim21/demo" || job.Repo.InstallationID != 123 || job.Repo.DefaultBranch != "main" {
		t.Fatalf("job = %+v", job)
	}
	if _, err := s.store.GetRepo(context.Background(), "trim21/demo"); err != nil {
		t.Fatalf("repo not stored: %v", err)
	}

	// Duplicate delivery is ignored.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "pull_request", "d-pr1", pullRequestEnvelope("synchronize", 7)))
	if rec.Code != http.StatusOK {
		t.Fatalf("duplicate = %d", rec.Code)
	}
	expectNoJob(t, jobs)

	// synchronize marks NewCommit.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "pull_request", "d-pr2", pullRequestEnvelope("synchronize", 7)))
	if rec.Code != http.StatusOK {
		t.Fatalf("synchronize = %d", rec.Code)
	}
	job = receiveJob(t, jobs)
	if len(job.Targets) != 1 || job.Targets[0].PR != 7 || !job.Targets[0].NewCommit || job.FullRescan {
		t.Fatalf("synchronize job = %+v", job)
	}

	// pull_request_review.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "pull_request_review", "d-review", pullRequestEnvelope("submitted", 8)))
	if rec.Code != http.StatusOK {
		t.Fatalf("review = %d", rec.Code)
	}
	job = receiveJob(t, jobs)
	if len(job.Targets) != 1 || job.Targets[0].PR != 8 || job.Repo.FullName != "trim21/demo" || job.FullRescan {
		t.Fatalf("review job = %+v", job)
	}

	// check_run with linked PRs (only completed events trigger scans).
	checkBody := pullRequestEnvelope("completed", 9)
	checkBody = strings.Replace(checkBody, `"pull_request":{"number":9}`, `"pull_request":{"number":9},"check_run":{"head_sha":"abc","pull_requests":[{"number":9}]}`, 1)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "check_run", "d-check1", checkBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("check_run = %d", rec.Code)
	}
	job = receiveJob(t, jobs)
	if len(job.Targets) != 1 || job.Targets[0].PR != 9 || job.Repo.FullName != "trim21/demo" || job.FullRescan {
		t.Fatalf("check_run job = %+v", job)
	}

	// check_run without linked PR targets the commit SHA instead of scanning all PRs.
	checkBody2 := `{"action":"completed","installation":{"id":123},"repository":{"name":"demo","full_name":"trim21/demo","default_branch":"main","owner":{"login":"trim21"}},"check_run":{"head_sha":"cafebabe","pull_requests":[]}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "check_run", "d-check2", checkBody2))
	if rec.Code != http.StatusOK {
		t.Fatalf("check_run commit = %d", rec.Code)
	}
	job = receiveJob(t, jobs)
	if len(job.Targets) != 0 || len(job.CommitTargets) != 1 || job.CommitTargets[0].SHA != "cafebabe" ||
		job.FullRescan || job.Repo.FullName != "trim21/demo" {
		t.Fatalf("check_run commit job = %+v", job)
	}

	// status event targets the commit SHA instead of scanning all PRs.
	statusBody := `{"installation":{"id":123},"repository":{"name":"demo","full_name":"trim21/demo","default_branch":"main","owner":{"login":"trim21"}},"sha":"feedface"}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "status", "d-status", statusBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	job = receiveJob(t, jobs)
	if len(job.Targets) != 0 || len(job.CommitTargets) != 1 || job.CommitTargets[0].SHA != "feedface" ||
		job.FullRescan || job.Repo.FullName != "trim21/demo" {
		t.Fatalf("status job = %+v", job)
	}

	// push to default branch defers config comparison to the worker; other branch is ignored.
	pushBody := `{"installation":{"id":123},"repository":{"name":"demo","full_name":"trim21/demo","default_branch":"main","owner":{"login":"trim21"}},"ref":"refs/heads/main","before":"oldsha","after":"facefeed"}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "push", "d-push", pushBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("push = %d", rec.Code)
	}
	job = receiveJob(t, jobs)
	if job.Repo.FullName != "trim21/demo" || job.FullRescan || !job.InvalidateConfig ||
		job.PreviousDefaultBranchSHA != "oldsha" {
		t.Fatalf("push job = %+v", job)
	}
	stored, err := s.store.GetRepo(context.Background(), "trim21/demo")
	if err != nil || stored.DefaultBranchSHA != "facefeed" {
		t.Fatalf("push default branch sha = %+v, %v", stored, err)
	}
	pushBodyOther := strings.Replace(pushBody, "refs/heads/main", "refs/heads/feature", 1)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "push", "d-push-other", pushBodyOther))
	if rec.Code != http.StatusOK {
		t.Fatalf("push other = %d", rec.Code)
	}
	expectNoJob(t, jobs)

	// Oversized payload.
	big := bytes.Repeat([]byte("x"), maxWebhookBodyBytes+10)
	req = httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(big))
	req.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized = %d", rec.Code)
	}
}

func TestDispatcherDedupAndRerun(t *testing.T) {
	ctx := context.Background()
	started := make(chan Job, 8)
	release := make(chan struct{})
	finished := make(chan Job, 8)
	d := NewDispatcher(ctx, 1, func(_ context.Context, job Job) {
		started <- job
		if job.Key == "k1" && len(job.Targets) > 0 && job.Targets[0].PR == 1 {
			<-release
		}
		finished <- job
	})

	base := Job{Key: "k1", Repo: store.Repo{FullName: "o/r"}, Targets: []JobTarget{{PR: 1}}}
	d.Enqueue(base)
	first := receiveJob(t, started)
	if len(first.Targets) != 1 || first.Targets[0].PR != 1 {
		t.Fatalf("first job = %+v", first)
	}

	// Same key while active is rerun; different key is queued.
	d.Enqueue(Job{Key: "k1", Repo: store.Repo{FullName: "o/r"}, Targets: []JobTarget{{PR: 2}}})
	d.Enqueue(Job{Key: "k2", Repo: store.Repo{FullName: "o/r"}, Targets: []JobTarget{{PR: 3}}})
	close(release)

	got := map[int]bool{}
	for i := 0; i < 3; i++ {
		job := receiveJob(t, finished)
		for _, target := range job.Targets {
			got[target.PR] = true
		}
	}
	if !got[1] || !got[2] || !got[3] {
		t.Fatalf("finished jobs = %v", got)
	}

	// Pending duplicate while blocked is deduplicated: block worker with k3.
	d.Stop()
	d2started := make(chan struct{}, 1)
	d2release := make(chan struct{})
	done := make(chan struct{}, 4)
	d2 := NewDispatcher(ctx, 1, func(_ context.Context, job Job) {
		d2started <- struct{}{}
		if job.Key == "block" {
			<-d2release
		}
		done <- struct{}{}
	})
	d2.Enqueue(Job{Key: "block"})
	<-d2started
	d2.Enqueue(Job{Key: "dup"})
	d2.Enqueue(Job{Key: "dup"})
	close(d2release)
	<-done // block
	<-done // dup
	select {
	case <-done:
		t.Fatal("duplicate pending job ran twice")
	case <-time.After(100 * time.Millisecond):
	}
	d2.Stop()

	// Enqueue after stop is ignored and Stop is idempotent.
	d.Stop()
	d.Enqueue(Job{Key: "after-stop"})
}

func TestLandingAndSetupPages(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.AppSlug = "my-bot"
	handler := s.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET / content-type = %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "https://github.com/apps/my-bot/installations/new") {
		t.Fatalf("landing page missing install link: %s", body)
	}
	if !strings.Contains(body, "Merge queue") || !strings.Contains(body, ".github/maintenance-bot.yaml") {
		t.Fatalf("landing page missing feature or setup description: %s", body)
	}
	if strings.Contains(body, "/dashboard/login") || strings.Contains(body, `href="/dashboard"`) {
		t.Fatalf("landing page links to disabled dashboard: %s", body)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard/static/style.css", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / dashboard style = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/not-found", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /not-found = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/setup?installation_id=12345&setup_action=install", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /setup = %d", rec.Code)
	}
	body = rec.Body.String()
	if !strings.Contains(body, "<code>12345</code>") || !strings.Contains(body, ".github/maintenance-bot.yaml") {
		t.Fatalf("setup page missing installation id or config hint: %s", body)
	}
	if strings.Contains(body, "/dashboard/login") || strings.Contains(body, `href="/dashboard"`) {
		t.Fatalf("setup page links to disabled dashboard: %s", body)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/setup?installation_id=%3Cscript%3Ealert(1)%3C/script%3E", nil))
	if strings.Contains(rec.Body.String(), "<script>") {
		t.Fatalf("setup page did not escape installation_id: %s", rec.Body.String())
	}
}

func TestWebhookCheckMetadataAndMerge(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &Server{cfg: Config{WebhookSecret: "secret"}, store: st, secret: []byte("secret")}
	handler := s.Handler()
	send := func(event, delivery, body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, signedRequest(t, s.secret, event, delivery, body))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", event, rec.Code, rec.Body.String())
		}
	}
	decodeJob := func() Job {
		t.Helper()
		jobs, err := st.ListJobs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) != 1 {
			t.Fatalf("jobs = %+v", jobs)
		}
		var job Job
		if err := json.Unmarshal([]byte(jobs[0].Payload), &job); err != nil {
			t.Fatal(err)
		}
		return job
	}
	repoFields := `"installation":{"id":123},"repository":{"name":"demo","full_name":"trim21/demo","default_branch":"main","owner":{"login":"trim21"}}`

	send("check_run", "check-1", `{"action":"completed",`+repoFields+`,"check_run":{"name":"lint","head_sha":"abc","pull_requests":[{"number":9}]}}`)
	job := decodeJob()
	if len(job.Targets) != 1 {
		t.Fatalf("targets = %+v", job.Targets)
	}
	target := job.Targets[0]
	if target.PR != 9 || !target.CheckOnly || target.HeadSHA != "abc" || len(target.CheckNames) != 1 || target.CheckNames[0] != "lint" {
		t.Fatalf("check target = %+v", target)
	}

	send("status", "status-1", `{`+repoFields+`,"sha":"feedface","context":"ci/jenkins","state":"success"}`)
	job = decodeJob()
	if len(job.CommitTargets) != 1 || job.CommitTargets[0].SHA != "feedface" ||
		len(job.CommitTargets[0].CheckNames) != 1 || job.CommitTargets[0].CheckNames[0] != "ci/jenkins" {
		t.Fatalf("commit targets = %+v", job.CommitTargets)
	}

	send("check_run", "check-2", `{"action":"completed",`+repoFields+`,"check_run":{"name":"test","head_sha":"abc","pull_requests":[{"number":9}]}}`)
	job = decodeJob()
	target = job.Targets[0]
	if !target.CheckOnly || target.HeadSHA != "abc" || strings.Join(target.CheckNames, ",") != "lint,test" {
		t.Fatalf("merged check target = %+v", target)
	}

	send("pull_request", "pr-1", `{"action":"synchronize",`+repoFields+`,"number":9,"pull_request":{"number":9}}`)
	job = decodeJob()
	target = job.Targets[0]
	if target.CheckOnly || target.HeadSHA != "" || len(target.CheckNames) != 0 {
		t.Fatalf("mixed target = %+v", target)
	}
}

func TestLandingAndSetupDashboardEntry(t *testing.T) {
	st := newDashboardTestStore(t)
	cfg := dashboardTestConfig()
	s := &Server{cfg: cfg, store: st}
	handler := s.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "/dashboard/login") {
		t.Fatalf("anonymous landing page missing dashboard login link: %s", body)
	}
	if strings.Contains(body, "Open dashboard") || strings.Contains(body, "Signed in as") {
		t.Fatalf("anonymous landing page shows signed-in state: %s", body)
	}

	session, err := newDashboard(cfg, st, nil).issueSession("alice")
	if err != nil {
		t.Fatalf("issueSession: %v", err)
	}
	for _, path := range []string{"/", "/setup?installation_id=12345"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: session})
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		body = rec.Body.String()
		if !strings.Contains(body, `href="/dashboard"`) || !strings.Contains(body, "Signed in as <strong>alice</strong>") {
			t.Fatalf("signed-in %s missing dashboard link or login: %s", path, body)
		}
	}
}
