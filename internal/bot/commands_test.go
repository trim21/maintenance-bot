package bot

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func issueCommentEnvelope(number int, isPR bool, body, association, userType string) string {
	pullRequest := ""
	if isPR {
		pullRequest = `,"pull_request":{"url":"https://api.github.com/repos/trim21/demo/pulls/7"}`
	}
	return `{
		"action":"created",
		"installation":{"id":123},
		"repository":{"name":"demo","full_name":"trim21/demo","default_branch":"main","owner":{"login":"trim21"}},
		"issue":{"number":` + itoa(number) + pullRequest + `},
		"comment":{
			"body":` + quoteJSON(body) + `,
			"author_association":` + quoteJSON(association) + `,
			"user":{"login":"trim21","type":` + quoteJSON(userType) + `}
		}
	}`
}

func quoteJSON(s string) string {
	replacer := map[rune]string{'"': `\"`, '\\': `\\`, '\n': `\n`, '\t': `\t`}
	out := `"`
	for _, r := range s {
		if escaped, ok := replacer[r]; ok {
			out += escaped
		} else {
			out += string(r)
		}
	}
	return out + `"`
}

func TestParseBotCommand(t *testing.T) {
	cases := []struct {
		body string
		slug string
		want string
	}{
		{"@maintenance-bot refresh", "maintenance-bot", "refresh"},
		{"@maintenance-bot dequeue", "maintenance-bot", "dequeue"},
		{"@maintenance-bot dequeue.", "maintenance-bot", "dequeue"},
		{"@maintenance-bot requeue", "maintenance-bot", "requeue"},
		{"@custom-bot refresh", "custom-bot", "refresh"},
		{"  @maintenance-bot   REFRESH  ", "maintenance-bot", "refresh"},
		{"@maintenance-bot", "maintenance-bot", ""},
		{"@someone refresh", "maintenance-bot", ""},
		{"hello @maintenance-bot refresh", "maintenance-bot", ""},
	}
	for _, tc := range cases {
		if got := parseBotCommand(tc.body, tc.slug); got != tc.want {
			t.Fatalf("parseBotCommand(%q, %q) = %q, want %q", tc.body, tc.slug, got, tc.want)
		}
	}
}

func TestIssueCommentCommands(t *testing.T) {
	s, jobs := newTestServer(t)
	handler := s.Handler()

	// Authorized refresh triggers a repository rescan.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "issue_comment", "cmd-refresh", issueCommentEnvelope(7, true, "@maintenance-bot refresh", "OWNER", "User")))
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d", rec.Code)
	}
	job := receiveJob(t, jobs)
	if job.Repo.FullName != "trim21/demo" || job.DequeuePR != 0 || len(job.Targets) != 1 ||
		job.Targets[0].PR != 7 || job.Targets[0].NewCommit || job.FullRescan {
		t.Fatalf("refresh job = %+v", job)
	}

	// Authorized dequeue targets the issue's PR.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "issue_comment", "cmd-dequeue", issueCommentEnvelope(7, true, "@maintenance-bot dequeue", "MEMBER", "User")))
	if rec.Code != http.StatusOK {
		t.Fatalf("dequeue status = %d", rec.Code)
	}
	job = receiveJob(t, jobs)
	if job.DequeuePR != 7 || job.Repo.FullName != "trim21/demo" {
		t.Fatalf("dequeue job = %+v", job)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "issue_comment", "cmd-requeue", issueCommentEnvelope(7, true, "@maintenance-bot requeue", "COLLABORATOR", "User")))
	if rec.Code != http.StatusOK {
		t.Fatalf("requeue status = %d", rec.Code)
	}
	job = receiveJob(t, jobs)
	if job.RequeuePR != 7 || job.Repo.FullName != "trim21/demo" {
		t.Fatalf("requeue job = %+v", job)
	}

	// Unauthorized commenter, bot comments, and non-PR issues are ignored.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "issue_comment", "cmd-unauth", issueCommentEnvelope(7, true, "@maintenance-bot dequeue", "NONE", "User")))
	if rec.Code != http.StatusOK {
		t.Fatalf("unauthorized status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "issue_comment", "cmd-bot", issueCommentEnvelope(7, true, "@maintenance-bot refresh", "OWNER", "Bot")))
	if rec.Code != http.StatusOK {
		t.Fatalf("bot status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "issue_comment", "cmd-issue", issueCommentEnvelope(7, false, "@maintenance-bot refresh", "OWNER", "User")))
	if rec.Code != http.StatusOK {
		t.Fatalf("non-PR issue status = %d", rec.Code)
	}
	expectNoJob(t, jobs)
}

func TestInstallationEvents(t *testing.T) {
	s, jobs := newTestServer(t)
	handler := s.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "installation", "inst-created", `{"action":"created","installation":{"id":123}}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("installation created status = %d", rec.Code)
	}
	job := receiveJob(t, jobs)
	if job.SyncInstallationID != 123 || job.InstallationID != 123 {
		t.Fatalf("installation created job = %+v", job)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "installation", "inst-deleted", `{"action":"deleted","installation":{"id":123}}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("installation deleted status = %d", rec.Code)
	}
	job = receiveJob(t, jobs)
	if job.RemoveInstallationID != 123 || job.InstallationID != 123 {
		t.Fatalf("installation deleted job = %+v", job)
	}

	added := `{"action":"added","installation":{"id":123},"repositories_added":[{"full_name":"trim21/newrepo","name":"newrepo"}],"repositories_removed":[]}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "installation_repositories", "inst-repos-added", added))
	if rec.Code != http.StatusOK {
		t.Fatalf("repos added status = %d", rec.Code)
	}
	job = receiveJob(t, jobs)
	if job.SyncInstallationID != 123 {
		t.Fatalf("repos added job = %+v", job)
	}

	removed := `{"action":"removed","installation":{"id":123},"repositories_added":[],"repositories_removed":[{"full_name":"trim21/oldrepo","name":"oldrepo"}]}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedRequest(t, s.secret, "installation_repositories", "inst-repos-removed", removed))
	if rec.Code != http.StatusOK {
		t.Fatalf("repos removed status = %d", rec.Code)
	}
	job = receiveJob(t, jobs)
	if len(job.RemoveRepos) != 1 || job.RemoveRepos[0] != "trim21/oldrepo" || job.InstallationID != 123 {
		t.Fatalf("repos removed job = %+v", job)
	}
}
