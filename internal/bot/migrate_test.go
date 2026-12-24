package bot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-github/v93/github"

	"github.com/trim21/maintenance-bot/internal/rules"
)

const legacyConfigForMigrate = `
pull_request_rules:
  - name: conflicts
    conditions:
      - conflict
    actions:
      label:
        toggle:
          - conflict

  - name: automatic merge
    conditions:
      - base=master
      - '#commits-behind=0'
      - '#approved-reviews-by>=1'
      - check-success=ci
    actions:
      queue:
        name: default

queue_rules:
  - name: default
    update_method: merge
`

func TestMigrateRepoRejectsPullRequestsDisabled(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/repos/o/r" {
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"r","full_name":"o/r","default_branch":"master","has_pull_requests":false}`), nil
		}
		t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	_, migrateErr, err := MigrateRepo(context.Background(), &Clients{REST: rest}, MigrateOptions{
		Owner: "o", Name: "r", Repo: "o/r", Branch: "ci/maintenance-bot-migrate-config",
	})
	if err != nil {
		t.Fatalf("unexpected error = %v", err)
	}
	if migrateErr == nil || !strings.Contains(migrateErr.Error(), "does not allow pull requests") {
		t.Fatalf("migrate error = %v", migrateErr)
	}
}

func TestParseMigrateArgs(t *testing.T) {
	opts, err := ParseMigrateArgs([]string{"--repo", "trim21/demo"})
	if err != nil {
		t.Fatalf("ParseMigrateArgs: %v", err)
	}
	if opts.Owner != "trim21" || opts.Name != "demo" || opts.Branch != "ci/maintenance-bot-migrate-config" || opts.DryRun {
		t.Fatalf("opts = %+v", opts)
	}
	opts, err = ParseMigrateArgs([]string{"--repo", "trim21/demo", "--branch", "custom", "--dry-run"})
	if err != nil || opts.Branch != "custom" || !opts.DryRun {
		t.Fatalf("opts = %+v, err = %v", opts, err)
	}
	for _, args := range [][]string{{}, {"--repo", "invalid"}, {"--repo", "a/"}, {"--repo", "a/b", "extra"}, {"--unknown"}} {
		if _, err := ParseMigrateArgs(args); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}
}

func TestMigrateRepoDryRun(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		requests = append(requests, req.Method+" "+req.URL.Path)
		mu.Unlock()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"r","full_name":"o/r","default_branch":"master"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/mergify.yml":
			encoded := base64.StdEncoding.EncodeToString([]byte(legacyConfigForMigrate))
			body := fmt.Sprintf(`{"type":"file","name":"mergify.yml","path":".github/mergify.yml","encoding":"base64","content":%q,"size":%d}`, encoded, len(legacyConfigForMigrate))
			return jsonHTTPResponse(req, http.StatusOK, body), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	result, migrateErr, err := MigrateRepo(context.Background(), &Clients{REST: rest}, MigrateOptions{
		Owner: "o", Name: "r", Repo: "o/r", Branch: "ci/maintenance-bot-migrate-config", DryRun: true,
	})
	if err != nil || migrateErr != nil {
		t.Fatalf("MigrateRepo: migrateErr=%v err=%v", migrateErr, err)
	}
	if result.PRURL != "" {
		t.Fatalf("PRURL = %q, want empty for dry run", result.PRURL)
	}
	if !strings.Contains(string(result.Content), "commits-behind == 0") || !strings.Contains(string(result.Content), "approved-count >= 1") {
		t.Fatalf("converted config:\n%s", result.Content)
	}
	if _, err := rules.ParseConfig(result.Content); err != nil {
		t.Fatalf("converted config invalid: %v", err)
	}
	for _, r := range requests {
		if !strings.HasPrefix(r, "GET ") {
			t.Fatalf("dry-run issued non-GET request: %v", requests)
		}
	}
}

func TestMigrateRepoCreatesPullRequest(t *testing.T) {
	var mu sync.Mutex
	var pullRequestBody map[string]any
	var createdFilePath string
	var createdBranch string
	var deletedFilePath string
	var deletedBranch string
	var deletedSHA string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"r","full_name":"o/r","default_branch":"master"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/mergify.yml":
			encoded := base64.StdEncoding.EncodeToString([]byte(legacyConfigForMigrate))
			body := fmt.Sprintf(`{"type":"file","name":"mergify.yml","path":".github/mergify.yml","sha":"legacysha","encoding":"base64","content":%q,"size":%d}`, encoded, len(legacyConfigForMigrate))
			return jsonHTTPResponse(req, http.StatusOK, body), nil
		case req.Method == http.MethodDelete && req.URL.Path == "/repos/o/r/contents/.github/mergify.yml":
			var body struct {
				Message string `json:"message"`
				Branch  string `json:"branch"`
				SHA     string `json:"sha"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode delete file: %v", err)
			}
			mu.Lock()
			deletedFilePath = req.URL.Path
			deletedBranch = body.Branch
			deletedSHA = body.SHA
			mu.Unlock()
			return jsonHTTPResponse(req, http.StatusOK, `{"commit":{"sha":"delsha"}}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/branches/master":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"master","commit":{"sha":"basesha"}}`), nil
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/git/ref/heads/"):
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/git/refs":
			return jsonHTTPResponse(req, http.StatusCreated, `{"ref":"refs/heads/ci/maintenance-bot-migrate-config","object":{"sha":"basesha"}}`), nil
		case req.Method == http.MethodPut && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
			var body struct {
				Message string `json:"message"`
				Content string `json:"content"`
				Branch  string `json:"branch"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode create file: %v", err)
			}
			mu.Lock()
			createdFilePath = req.URL.Path
			createdBranch = body.Branch
			mu.Unlock()
			if _, err := base64.StdEncoding.DecodeString(body.Content); err != nil {
				t.Errorf("content is not base64: %v", err)
			}
			return jsonHTTPResponse(req, http.StatusCreated, `{"content":{"name":"maintenance-bot.yaml","path":".github/maintenance-bot.yaml"},"commit":{"sha":"newsha"}}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/pulls":
			var body map[string]any
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode pull request: %v", err)
			}
			mu.Lock()
			pullRequestBody = body
			mu.Unlock()
			return jsonHTTPResponse(req, http.StatusCreated, `{"number":1,"html_url":"https://github.com/o/r/pull/1","title":"Add .github/maintenance-bot.yaml","head":{"ref":"ci/maintenance-bot-migrate-config"},"base":{"ref":"master"}}`), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	result, migrateErr, err := MigrateRepo(context.Background(), &Clients{REST: rest}, MigrateOptions{
		Owner: "o", Name: "r", Repo: "o/r", Branch: "ci/maintenance-bot-migrate-config",
	})
	if err != nil || migrateErr != nil {
		t.Fatalf("MigrateRepo: migrateErr=%v err=%v", migrateErr, err)
	}
	if result.PRURL != "https://github.com/o/r/pull/1" {
		t.Fatalf("PRURL = %q", result.PRURL)
	}
	mu.Lock()
	defer mu.Unlock()
	if createdFilePath != "/repos/o/r/contents/.github/maintenance-bot.yaml" || createdBranch != "ci/maintenance-bot-migrate-config" {
		t.Fatalf("created file path=%q branch=%q", createdFilePath, createdBranch)
	}
	if deletedFilePath != "/repos/o/r/contents/.github/mergify.yml" || deletedBranch != "ci/maintenance-bot-migrate-config" || deletedSHA != "legacysha" {
		t.Fatalf("deleted file path=%q branch=%q sha=%q", deletedFilePath, deletedBranch, deletedSHA)
	}
	if pullRequestBody["head"] != "ci/maintenance-bot-migrate-config" || pullRequestBody["base"] != "master" || pullRequestBody["title"] != migrationPRTitle {
		t.Fatalf("pull request body = %+v", pullRequestBody)
	}
}
