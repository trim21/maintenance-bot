package bot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"

	"github.com/trim21/maintenance-bot/internal/store"
)

func TestProcessPRValidatesConfigWhenDefaultBranchHasNoConfig(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	validConfig := "pull_request_rules:\n  - name: conflicts\n    conditions:\n      - conflict\n    actions:\n      label:\n        toggle: [conflict]\n"
	encoded := base64.StdEncoding.EncodeToString([]byte(validConfig))

	var mu sync.Mutex
	var checks []checkRunPayload
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/branches/master":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"master","commit":{"sha":"base-sha"}}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
			ref := req.URL.Query().Get("ref")
			if ref == "head-sha" {
				body := fmt.Sprintf(`{"type":"file","name":"maintenance-bot.yaml","path":".github/maintenance-bot.yaml","encoding":"base64","content":%q,"size":%d}`, encoded, len(validConfig))
				return jsonHTTPResponse(req, http.StatusOK, body), nil
			}
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1":
			return jsonHTTPResponse(req, http.StatusOK, `{"number":1,"state":"open","title":"Add config","head":{"sha":"head-sha","ref":"feature"},"base":{"sha":"base-sha","ref":"master"},"user":{"login":"alice"}}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1/files":
			return jsonHTTPResponse(req, http.StatusOK, `[{"filename":".github/maintenance-bot.yaml"}]`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/check-runs":
			var payload checkRunPayload
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Errorf("decode check run payload: %v", err)
			}
			mu.Lock()
			checks = append(checks, payload)
			mu.Unlock()
			return jsonHTTPResponse(req, http.StatusCreated, `{"id":55,"name":"Configuration","status":"completed","conclusion":"success"}`), nil
		default:
			t.Logf("unexpected request %s %s?%s", req.Method, req.URL.Path, req.URL.RawQuery)
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}
	repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", DefaultBranch: "master"}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if err := engine.ProcessPR(ctx, &repo, 1, false); err != nil {
		t.Fatalf("ProcessPR: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(checks) != 1 || checks[0].Name != "Configuration" || checks[0].Conclusion != "success" {
		t.Fatalf("checks = %+v", checks)
	}
	if checks[0].HeadSHA != "head-sha" {
		t.Fatalf("check head sha = %q", checks[0].HeadSHA)
	}
}

func TestProcessPRReportsInvalidDefaultConfig(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	invalidConfig := "pull_request_rules:\n  - name: conflicts\n    conditions:\n      - conflict\n    actions:\n      comment:\n        message: hi\n"
	encoded := base64.StdEncoding.EncodeToString([]byte(invalidConfig))

	var mu sync.Mutex
	var checks []checkRunPayload
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/branches/master":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"master","commit":{"sha":"base-sha"}}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
			body := fmt.Sprintf(`{"type":"file","name":"maintenance-bot.yaml","path":".github/maintenance-bot.yaml","encoding":"base64","content":%q,"size":%d}`, encoded, len(invalidConfig))
			return jsonHTTPResponse(req, http.StatusOK, body), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1":
			return jsonHTTPResponse(req, http.StatusOK, `{"number":1,"state":"open","title":"Fix bug","head":{"sha":"head-sha","ref":"feature"},"base":{"sha":"base-sha","ref":"master"},"user":{"login":"alice"}}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/check-runs":
			var payload checkRunPayload
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Errorf("decode check run payload: %v", err)
			}
			mu.Lock()
			checks = append(checks, payload)
			mu.Unlock()
			return jsonHTTPResponse(req, http.StatusCreated, `{"id":56,"name":"Configuration","status":"completed","conclusion":"failure"}`), nil
		default:
			t.Logf("unexpected request %s %s?%s", req.Method, req.URL.Path, req.URL.RawQuery)
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}
	repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", DefaultBranch: "master"}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(ctx, "o/r", "default", 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := engine.ProcessPR(ctx, &repo, 1, false); err != nil {
		t.Fatalf("ProcessPR: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	var configCheck *checkRunPayload
	for i := range checks {
		if checks[i].Name == checkRunConfiguration {
			configCheck = &checks[i]
		}
	}
	if configCheck == nil || configCheck.Conclusion != "failure" || configCheck.HeadSHA != "head-sha" {
		t.Fatalf("checks = %+v", checks)
	}
	if !strings.Contains(configCheck.Output.Summary, "default branch") {
		t.Fatalf("summary = %q", configCheck.Output.Summary)
	}
	entries, err := st.ListPRQueueEntries(ctx, "o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("queue entries = %+v, want none", entries)
	}
}

func TestRefreshDefaultBranch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := store.Repo{FullName: "o/r", Owner: "o", Name: "r", DefaultBranch: "main", DefaultBranchSHA: "old-sha"}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/branches/main" {
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"main","commit":{"sha":"new-sha"}}`), nil
		}
		return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}
	if err := engine.RefreshDefaultBranch(ctx, &repo); err != nil {
		t.Fatalf("RefreshDefaultBranch: %v", err)
	}
	if repo.DefaultBranchSHA != "new-sha" {
		t.Fatalf("repo sha = %q", repo.DefaultBranchSHA)
	}
	stored, err := st.GetRepo(ctx, "o/r")
	if err != nil || stored.DefaultBranchSHA != "new-sha" {
		t.Fatalf("stored repo = %+v, %v", stored, err)
	}
}

func TestSyncInstallationRepositories(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/installation/repositories" {
			return jsonHTTPResponse(req, http.StatusOK, `{"total_count":2,"repositories":[
				{"name":"demo","full_name":"trim21/demo","default_branch":"main","owner":{"login":"trim21"}},
				{"name":"other","full_name":"trim21/other","default_branch":"master","owner":{"login":"trim21"}}
			]}`), nil
		}
		return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}
	repos, err := engine.SyncInstallation(ctx, 123)
	if err != nil {
		t.Fatalf("SyncInstallation: %v", err)
	}
	if len(repos) != 2 {
		t.Fatalf("synced repos = %+v", repos)
	}
	stored, err := st.GetRepo(ctx, "trim21/demo")
	if err != nil {
		t.Fatal(err)
	}
	if stored.InstallationID != 123 || stored.DefaultBranch != "main" {
		t.Fatalf("stored repo = %+v", stored)
	}
}
