package bot

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v94/github"

	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

const legacyMigrationConfig = `pull_request_rules:
  - name: label conflicts
    conditions:
      - conflict
    actions:
      label:
        toggle: [conflict]
  - name: automatic merge
    conditions:
      - base=master
      - not:
          and:
            - 'head*=renovate/lockfile-maintenance-*'
            - 'created-at>24h ago'
    actions:
      merge:
        method: squash
`

func testMigrationConfig() Config {
	return Config{
		AutoMigrate:    true,
		MigrationStart: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC),
		MigrationWeeks: 20,
	}
}

func TestInitializeMigrationStateClearsLegacySchedule(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := testMigrationConfig()
	makeRepo := func(name, state string, next time.Time, errText string) store.Repo {
		t.Helper()
		repo := store.Repo{FullName: "o/" + name, Owner: "o", Name: name, InstallationID: 1, DefaultBranch: "master"}
		if err := st.UpsertRepo(ctx, repo); err != nil {
			t.Fatal(err)
		}
		repo.MigrationState = state
		repo.MigrationNextAttemptAt = next
		repo.MigrationError = errText
		if err := st.UpdateRepoMigration(ctx, repo); err != nil {
			t.Fatal(err)
		}
		return repo
	}
	makeRepo("pending", migrationStateNotCreated, time.Unix(999, 0), "")
	makeRepo("retry", migrationStateNotCreated, time.Unix(555, 0), "temporary error")
	makeRepo("open", migrationStateOpen, time.Unix(999, 0), "")
	freshRepo := makeRepo("fresh", "", time.Time{}, "")
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	if err := engine.InitializeMigrationState(ctx); err != nil {
		t.Fatalf("InitializeMigrationState: %v", err)
	}
	pending, err := st.GetRepo(ctx, "o/pending")
	if err != nil {
		t.Fatal(err)
	}
	if !pending.MigrationNextAttemptAt.IsZero() {
		t.Fatalf("pending next attempt = %v, want zero", pending.MigrationNextAttemptAt)
	}
	if migrationCandidateDue(*pending, migrationDueAt("o/pending", cfg).Add(-time.Second), cfg) {
		t.Fatal("pending repo should not be due before its computed schedule")
	}
	if !migrationCandidateDue(*pending, migrationDueAt("o/pending", cfg), cfg) {
		t.Fatal("pending repo should be due at its computed schedule")
	}
	retry, err := st.GetRepo(ctx, "o/retry")
	if err != nil {
		t.Fatal(err)
	}
	if !retry.MigrationNextAttemptAt.Equal(time.Unix(555, 0)) || retry.MigrationError != "temporary error" {
		t.Fatalf("retry state changed: %+v", retry)
	}
	open, err := st.GetRepo(ctx, "o/open")
	if err != nil {
		t.Fatal(err)
	}
	if !open.MigrationNextAttemptAt.Equal(time.Unix(999, 0)) || open.MigrationState != migrationStateOpen {
		t.Fatalf("open state changed: %+v", open)
	}
	fresh, err := st.GetRepo(ctx, "o/fresh")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.MigrationState != "" || !fresh.MigrationNextAttemptAt.IsZero() || freshRepo.MigrationState != "" {
		t.Fatalf("fresh repo was modified before first attempt: %+v", fresh)
	}
	if !migrationCandidateDue(*fresh, migrationDueAt("o/fresh", cfg), cfg) {
		t.Fatal("fresh repo should be due at its computed schedule")
	}
}

func TestMigrationHashSaltsBalanceWeeks(t *testing.T) {
	cfg := testMigrationConfig()
	start := migrationStartFor(cfg)
	for name, wantWeek := range map[string]time.Duration{
		"trim21/overlay-s3":               2,
		"bangumi/frontend":                3,
		"bangumi/server":                  12,
		"trim21/bangumi-episode-calendar": 14,
	} {
		gotWeek := migrationDueAt(name, cfg).Sub(start) / (7 * 24 * time.Hour)
		if gotWeek != wantWeek {
			t.Fatalf("%s week = %d, want %d", name, gotWeek, wantWeek)
		}
		sum := migrationHash(name)
		if got := binary.BigEndian.Uint64(sum[:8]) % 20; got != uint64(wantWeek) {
			t.Fatalf("%s hash bucket = %d, want %d", name, got, wantWeek)
		}
	}
	custom := cfg
	custom.MigrationWeeks = 10
	if due := migrationDueAt("bangumi/server", custom); !due.Before(start.AddDate(0, 0, 10*7)) {
		t.Fatalf("custom week count produced out-of-range schedule: %s", due)
	}
}

func TestMigrationScheduleWindowAndDeterminism(t *testing.T) {
	cfg := testMigrationConfig()
	start := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 20*7)
	for _, name := range []string{"o/a", "o/b", "trim21/demo", "BGmi/example"} {
		due := migrationDueAt(name, cfg)
		if due.Before(start) || !due.Before(end) {
			t.Fatalf("%s due = %s, want in [%s, %s)", name, due, start, end)
		}
		if due.Weekday() != time.Sunday {
			t.Fatalf("%s due %s is %s, want Sunday", name, due, due.Weekday())
		}
		if again := migrationDueAt(name, cfg); !again.Equal(due) {
			t.Fatalf("%s schedule not deterministic: %s != %s", name, due, again)
		}
	}
}

func TestRunMigrationTickCreatesMigrationPR(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "master"}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	cfg := testMigrationConfig()
	now := migrationDueAt(repo.FullName, cfg).Add(time.Hour)

	var mu sync.Mutex
	var created int
	var createdContent string
	var prBody map[string]any
	var deletedBranch, deletedSHA string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r":
			return jsonHTTPResponse(req, http.StatusOK, `{"full_name":"o/r","default_branch":"master","has_pull_requests":true}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/mergify.yml":
			encoded := base64.StdEncoding.EncodeToString([]byte(legacyMigrationConfig))
			body := fmt.Sprintf(`{"type":"file","name":"mergify.yml","path":".github/mergify.yml","sha":"legacysha","encoding":"base64","content":%q,"size":%d}`, encoded, len(legacyMigrationConfig))
			return jsonHTTPResponse(req, http.StatusOK, body), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/branches/master":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"master","commit":{"sha":"basesha"}}`), nil
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/git/ref/heads/"):
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/git/refs":
			return jsonHTTPResponse(req, http.StatusCreated, `{"ref":"refs/heads/ci/maintenance-bot-migrate-config","object":{"sha":"basesha"}}`), nil
		case req.Method == http.MethodPut && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
			var body struct {
				Content string `json:"content"`
				Branch  string `json:"branch"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode create file: %v", err)
			}
			decoded, err := base64.StdEncoding.DecodeString(body.Content)
			if err != nil {
				t.Errorf("decode content: %v", err)
			}
			mu.Lock()
			created++
			createdContent = string(decoded)
			mu.Unlock()
			return jsonHTTPResponse(req, http.StatusCreated, `{"content":{"name":"maintenance-bot.yaml"},"commit":{"sha":"newsha"}}`), nil
		case req.Method == http.MethodDelete && req.URL.Path == "/repos/o/r/contents/.github/mergify.yml":
			var body struct {
				Branch string `json:"branch"`
				SHA    string `json:"sha"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode delete file: %v", err)
			}
			mu.Lock()
			deletedBranch = body.Branch
			deletedSHA = body.SHA
			mu.Unlock()
			return jsonHTTPResponse(req, http.StatusOK, `{"commit":{"sha":"delsha"}}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/pulls":
			var body map[string]any
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode pull request: %v", err)
			}
			mu.Lock()
			prBody = body
			mu.Unlock()
			return jsonHTTPResponse(req, http.StatusCreated, `{"number":12,"html_url":"https://github.com/o/r/pull/12","state":"open","head":{"ref":"ci/maintenance-bot-migrate-config"},"base":{"ref":"master"}}`), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}

	if err := engine.RunMigrationTick(ctx, now, cfg); err != nil {
		t.Fatalf("RunMigrationTick: %v", err)
	}
	if err := engine.RunMigrationTick(ctx, now.Add(time.Minute), cfg); err != nil {
		t.Fatalf("second RunMigrationTick: %v", err)
	}
	got, err := st.GetRepo(ctx, repo.FullName)
	if err != nil {
		t.Fatal(err)
	}
	if got.MigrationState != migrationStateOpen || got.MigrationPRNumber != 12 ||
		got.MigrationPRURL != "https://github.com/o/r/pull/12" || got.MigrationBranch != migrationBranch ||
		got.MigrationLegacySHA != "legacysha" || !got.MigrationCreatedAt.Equal(now) ||
		!got.MigrationNextAttemptAt.Equal(now.Add(migrationCheckInterval)) || got.MigrationError != "" {
		t.Fatalf("repo migration state = %+v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if created != 1 {
		t.Fatalf("created count = %d, want 1", created)
	}
	if !strings.Contains(createdContent, "not:") || !strings.Contains(createdContent, "head =* renovate/lockfile-maintenance-*") ||
		strings.Contains(createdContent, "not(and") {
		t.Fatalf("migrated content did not preserve YAML map syntax:\n%s", createdContent)
	}
	if deletedBranch != migrationBranch || deletedSHA != "legacysha" {
		t.Fatalf("deleted branch=%q sha=%q", deletedBranch, deletedSHA)
	}
	if prBody["head"] != migrationBranch || prBody["base"] != "master" || prBody["title"] != migrationPRTitle {
		t.Fatalf("pull request body = %+v", prBody)
	}
}

func TestRunMigrationTickSkipsExistingConfig(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "master"}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	cfg := testMigrationConfig()
	now := migrationDueAt(repo.FullName, cfg).Add(time.Hour)
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r":
			return jsonHTTPResponse(req, http.StatusOK, `{"full_name":"o/r","default_branch":"master","has_pull_requests":true}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
			return jsonHTTPResponse(req, http.StatusOK, `{"type":"file","name":"maintenance-bot.yaml","path":".github/maintenance-bot.yaml","sha":"cfgsha","size":1}`), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}
	if err := engine.RunMigrationTick(ctx, now, cfg); err != nil {
		t.Fatalf("RunMigrationTick: %v", err)
	}
	got, err := st.GetRepo(ctx, repo.FullName)
	if err != nil {
		t.Fatal(err)
	}
	if got.MigrationState != migrationStateSkipped || !got.MigrationNextAttemptAt.IsZero() {
		t.Fatalf("migration state = %+v", got)
	}
}

func TestRunMigrationTickMigratesDeprecatedConfigSyntax(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "master"}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	cfg := testMigrationConfig()
	now := migrationDueAt(repo.FullName, cfg).Add(time.Hour)
	configContent := `pull_request_rules:
  - name: automatic merge
    conditions:
      - label == ci:auto-merge
      - base == master
    actions:
      merge:
        method: squash
`
	var mu sync.Mutex
	var updatedContent, updatedSHA, updatedBranch string
	var prBody map[string]any
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r":
			return jsonHTTPResponse(req, http.StatusOK, `{"full_name":"o/r","default_branch":"master","has_pull_requests":true}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
			encoded := base64.StdEncoding.EncodeToString([]byte(configContent))
			body := fmt.Sprintf(`{"type":"file","name":"maintenance-bot.yaml","path":".github/maintenance-bot.yaml","sha":"cfgsha","encoding":"base64","content":%q,"size":%d}`, encoded, len(configContent))
			return jsonHTTPResponse(req, http.StatusOK, body), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/branches/master":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"master","commit":{"sha":"basesha"}}`), nil
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/git/ref/heads/"):
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/git/refs":
			return jsonHTTPResponse(req, http.StatusCreated, `{"ref":"refs/heads/ci/maintenance-bot-migrate-config","object":{"sha":"basesha"}}`), nil
		case req.Method == http.MethodPut && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
			var body struct {
				Content string `json:"content"`
				SHA     string `json:"sha"`
				Branch  string `json:"branch"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode update file: %v", err)
			}
			decoded, err := base64.StdEncoding.DecodeString(body.Content)
			if err != nil {
				t.Errorf("decode updated content: %v", err)
			}
			mu.Lock()
			updatedContent = string(decoded)
			updatedSHA = body.SHA
			updatedBranch = body.Branch
			mu.Unlock()
			return jsonHTTPResponse(req, http.StatusOK, `{"content":{"name":"maintenance-bot.yaml"},"commit":{"sha":"newsha"}}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/pulls":
			var body map[string]any
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode pull request: %v", err)
			}
			mu.Lock()
			prBody = body
			mu.Unlock()
			return jsonHTTPResponse(req, http.StatusCreated, `{"number":21,"html_url":"https://github.com/o/r/pull/21","state":"open","head":{"ref":"ci/maintenance-bot-migrate-config"},"base":{"ref":"master"}}`), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}
	if err := engine.RunMigrationTick(ctx, now, cfg); err != nil {
		t.Fatalf("RunMigrationTick: %v", err)
	}
	if _, err := rules.ParseConfig([]byte(updatedContent)); err != nil {
		t.Fatalf("updated config invalid: %v\n%s", err, updatedContent)
	}
	if strings.Contains(updatedContent, "label ==") || !strings.Contains(updatedContent, `contains(labels, "ci:auto-merge")`) {
		t.Fatalf("updated config not migrated:\n%s", updatedContent)
	}
	if updatedSHA != "cfgsha" || updatedBranch != migrationBranch {
		t.Fatalf("update sha=%q branch=%q", updatedSHA, updatedBranch)
	}
	if prBody["title"] != migrationConfigPRTitle || prBody["head"] != migrationBranch || prBody["base"] != "master" {
		t.Fatalf("pull request body = %+v", prBody)
	}
	got, err := st.GetRepo(ctx, repo.FullName)
	if err != nil {
		t.Fatal(err)
	}
	if got.MigrationState != migrationStateOpen || got.MigrationPRNumber != 21 || got.MigrationBranch != migrationBranch {
		t.Fatalf("repo migration state = %+v", got)
	}
}

func TestRunMigrationTickSkipsUnmigratableConfigSyntax(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{name: "invalid yaml", content: "pull_request_rules: ["},
		{name: "already migrated", content: "pull_request_rules:\n  - name: merge\n    conditions:\n      - 'contains(labels, \"ci:auto-merge\")'\n    actions:\n      merge:\n        method: squash\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "master"}
			if err := st.UpsertRepo(ctx, repo); err != nil {
				t.Fatal(err)
			}
			cfg := testMigrationConfig()
			now := migrationDueAt(repo.FullName, cfg).Add(time.Hour)
			var writes int
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r":
					return jsonHTTPResponse(req, http.StatusOK, `{"full_name":"o/r","default_branch":"master","has_pull_requests":true}`), nil
				case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls":
					return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
				case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
					encoded := base64.StdEncoding.EncodeToString([]byte(tc.content))
					body := fmt.Sprintf(`{"type":"file","name":"maintenance-bot.yaml","path":".github/maintenance-bot.yaml","sha":"cfgsha","encoding":"base64","content":%q,"size":%d}`, encoded, len(tc.content))
					return jsonHTTPResponse(req, http.StatusOK, body), nil
				case req.Method == http.MethodPut || req.Method == http.MethodPost:
					writes++
					return jsonHTTPResponse(req, http.StatusInternalServerError, `{"message":"should not write"}`), nil
				default:
					return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
				}
			})
			rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
			engine.tokenClient = &clientPair{rest: rest}
			if err := engine.RunMigrationTick(ctx, now, cfg); err != nil {
				t.Fatalf("RunMigrationTick: %v", err)
			}
			got, err := st.GetRepo(ctx, repo.FullName)
			if err != nil {
				t.Fatal(err)
			}
			if got.MigrationState != migrationStateSkipped || !got.MigrationNextAttemptAt.IsZero() {
				t.Fatalf("migration state = %+v", got)
			}
			if writes != 0 {
				t.Fatalf("unexpected write calls: %d", writes)
			}
		})
	}
}

func TestCreateMigrationBranchFallback(t *testing.T) {
	ctx := context.Background()
	var refs []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/git/ref/heads/"):
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/git/refs":
			var body struct {
				Ref string `json:"ref"`
				SHA string `json:"sha"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatalf("decode create ref: %v", err)
			}
			refs = append(refs, body.Ref)
			if body.Ref == "refs/heads/"+migrationBranch {
				return jsonHTTPResponse(req, http.StatusUnprocessableEntity, `{"message":"Reference already exists"}`), nil
			}
			return jsonHTTPResponse(req, http.StatusCreated, `{"ref":"refs/heads/`+migrationFallbackBranch+`","object":{"sha":"basesha"}}`), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	repo := &store.Repo{FullName: "o/r", Owner: "o", Name: "r"}
	branch, err := createMigrationBranch(ctx, rest, repo, "basesha")
	if err != nil {
		t.Fatalf("createMigrationBranch: %v", err)
	}
	if branch != migrationFallbackBranch {
		t.Fatalf("branch = %q, want %q", branch, migrationFallbackBranch)
	}
	if len(refs) != 2 || refs[1] != "refs/heads/"+migrationFallbackBranch {
		t.Fatalf("refs = %v", refs)
	}
}

func TestRunMigrationTickSkipsRepositoryWithoutPullRequests(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "master"}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	cfg := testMigrationConfig()
	now := migrationDueAt(repo.FullName, cfg).Add(time.Hour)
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/repos/o/r" {
			return jsonHTTPResponse(req, http.StatusOK, `{"full_name":"o/r","default_branch":"master","has_pull_requests":false}`), nil
		}
		t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}
	if err := engine.RunMigrationTick(ctx, now, cfg); err != nil {
		t.Fatalf("RunMigrationTick: %v", err)
	}
	got, err := st.GetRepo(ctx, repo.FullName)
	if err != nil {
		t.Fatal(err)
	}
	if got.MigrationState != migrationStateSkipped || got.MigrationError != migrationUnavailableReason || !got.MigrationNextAttemptAt.IsZero() {
		t.Fatalf("migration state = %+v", got)
	}
}

func TestRefreshMigrationPRSkipsDisabledRepoAndDeletesBranch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "master"}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	repo.MigrationState = migrationStateOpen
	repo.MigrationPRNumber = 12
	repo.MigrationBranch = migrationFallbackBranch
	repo.MigrationNextAttemptAt = time.Unix(100, 0)
	if err := st.UpdateRepoMigration(ctx, repo); err != nil {
		t.Fatal(err)
	}
	var deleted bool
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r":
			return jsonHTTPResponse(req, http.StatusOK, `{"full_name":"o/r","default_branch":"master","has_pull_requests":false}`), nil
		case req.Method == http.MethodDelete && req.URL.Path == "/repos/o/r/git/refs/heads/"+migrationFallbackBranch:
			deleted = true
			return jsonHTTPResponse(req, http.StatusNoContent, ``), nil
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}
	if err := engine.RunMigrationTick(ctx, time.Unix(200, 0), testMigrationConfig()); err != nil {
		t.Fatalf("RunMigrationTick: %v", err)
	}
	if !deleted {
		t.Fatal("migration branch was not deleted")
	}
	got, err := st.GetRepo(ctx, repo.FullName)
	if err != nil {
		t.Fatal(err)
	}
	if got.MigrationState != migrationStateSkipped || got.MigrationError != migrationUnavailableReason || !got.MigrationNextAttemptAt.IsZero() {
		t.Fatalf("migration state = %+v", got)
	}
}

func TestRescanSkipsRepositoryWithoutPullRequests(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "master"}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls":
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r":
			return jsonHTTPResponse(req, http.StatusOK, `{"full_name":"o/r","default_branch":"master","has_pull_requests":false}`), nil
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}
	if err := engine.RescanAt(ctx, &repo, 0, 0, time.Now()); err != nil {
		t.Fatalf("RescanAt: %v", err)
	}
}

func TestRefreshMigrationPRUpdatesLegacyTitle(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		title       string
		wantPatched bool
	}{
		{name: "legacy title", title: legacyMigrationPRTitle, wantPatched: true},
		{name: "previous title", title: previousMigrationPRTitle, wantPatched: true},
		{name: "custom title", title: "custom migration title", wantPatched: false},
		{name: "current title", title: migrationPRTitle, wantPatched: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "master"}
			if err := st.UpsertRepo(ctx, repo); err != nil {
				t.Fatal(err)
			}
			repo.MigrationState = migrationStateOpen
			repo.MigrationPRNumber = 12
			repo.MigrationNextAttemptAt = time.Unix(100, 0)
			if err := st.UpdateRepoMigration(ctx, repo); err != nil {
				t.Fatal(err)
			}
			var patched bool
			var patchedTitle string
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r":
					return jsonHTTPResponse(req, http.StatusOK, `{"full_name":"o/r","default_branch":"master","has_pull_requests":true}`), nil
				case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/12":
					return jsonHTTPResponse(req, http.StatusOK, fmt.Sprintf(`{"number":12,"state":"open","merged":false,"title":%q}`, tc.title)), nil
				case req.Method == http.MethodPatch && req.URL.Path == "/repos/o/r/pulls/12":
					var body struct {
						Title string `json:"title"`
					}
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						t.Fatalf("decode pull request edit: %v", err)
					}
					patched = true
					patchedTitle = body.Title
					return jsonHTTPResponse(req, http.StatusOK, fmt.Sprintf(`{"number":12,"state":"open","merged":false,"title":%q}`, body.Title)), nil
				default:
					return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
				}
			})
			rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
			engine.tokenClient = &clientPair{rest: rest}
			if err := engine.RunMigrationTick(ctx, time.Unix(200, 0), testMigrationConfig()); err != nil {
				t.Fatalf("RunMigrationTick: %v", err)
			}
			if patched != tc.wantPatched {
				t.Fatalf("patched = %v, want %v", patched, tc.wantPatched)
			}
			if tc.wantPatched && patchedTitle != migrationPRTitle {
				t.Fatalf("patched title = %q, want %q", patchedTitle, migrationPRTitle)
			}
			got, err := st.GetRepo(ctx, repo.FullName)
			if err != nil {
				t.Fatal(err)
			}
			if got.MigrationState != migrationStateOpen || !got.MigrationNextAttemptAt.Equal(time.Unix(200, 0).Add(migrationCheckInterval)) {
				t.Fatalf("state = %+v", got)
			}
		})
	}
}

func TestRefreshMigrationPRUpdatesTerminalState(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		response string
		want     string
	}{
		{name: "merged", response: `{"number":12,"state":"closed","merged":true,"merged_at":"2027-03-01T00:00:00Z"}`, want: migrationStateMerged},
		{name: "closed", response: `{"number":12,"state":"closed","merged":false}`, want: migrationStateClosed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", InstallationID: 1, DefaultBranch: "master"}
			if err := st.UpsertRepo(ctx, repo); err != nil {
				t.Fatal(err)
			}
			repo.MigrationState = migrationStateOpen
			repo.MigrationPRNumber = 12
			repo.MigrationNextAttemptAt = time.Unix(100, 0)
			if err := st.UpdateRepoMigration(ctx, repo); err != nil {
				t.Fatal(err)
			}
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet && req.URL.Path == "/repos/o/r" {
					return jsonHTTPResponse(req, http.StatusOK, `{"full_name":"o/r","default_branch":"master","has_pull_requests":true}`), nil
				}
				if req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/12" {
					return jsonHTTPResponse(req, http.StatusOK, tc.response), nil
				}
				return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
			})
			rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
			engine.tokenClient = &clientPair{rest: rest}
			if err := engine.RunMigrationTick(ctx, time.Unix(200, 0), testMigrationConfig()); err != nil {
				t.Fatalf("RunMigrationTick: %v", err)
			}
			got, err := st.GetRepo(ctx, repo.FullName)
			if err != nil {
				t.Fatal(err)
			}
			if got.MigrationState != tc.want || !got.MigrationNextAttemptAt.IsZero() {
				t.Fatalf("state = %+v, want %s", got, tc.want)
			}
		})
	}
}
