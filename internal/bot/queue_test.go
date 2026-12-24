package bot

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v94/github"

	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

func TestSyncQueueEntryHeadTracksMergeAndClearsOnUserCommit(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.Enqueue(ctx, "o/r", "default", 1, time.Now(), "old-sha"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetQueueEntryRollback(ctx, "o/r", "default", 1, "old-sha", ""); err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	repo := &store.Repo{FullName: "o/r", Owner: "o", Name: "r"}
	entry := store.QueueEntry{Repo: "o/r", QueueName: "default", PRNumber: 1, RollbackSHA: "old-sha"}
	if err := engine.syncQueueEntryHead(ctx, nil, repo, &entry, "merge-sha"); err != nil {
		t.Fatal(err)
	}
	entries, err := st.ListPRQueueEntries(ctx, "o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].MergeHeadSHA != "merge-sha" {
		t.Fatalf("entries = %+v", entries)
	}
	if err := engine.syncQueueEntryHead(ctx, nil, repo, &entry, "user-sha"); err != nil {
		t.Fatal(err)
	}
	entries, err = st.ListPRQueueEntries(ctx, "o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].RollbackSHA != "" || entries[0].MergeHeadSHA != "" {
		t.Fatalf("entries after user commit = %+v", entries)
	}
}

func TestProcessQueueRevertsUpdatedBranchOnFailure(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg, err := rules.ParseConfig([]byte(`
merge_queue:
  max_parallel_checks: 1
queue_rules:
  - name: default
    update_method: merge
pull_request_rules:
  - name: automatic merge
    conditions:
      - base == master
      - 'contains(labels, "ci:auto-merge")'
      - check[lint] == success
    actions:
      queue:
        name: default
`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}

	if _, err := st.Enqueue(ctx, "o/r", "default", 1, time.Now(), "old-sha"); err != nil {
		t.Fatal(err)
	}

	headSHA := "old-sha"
	failLint := false
	var updateBranchCalls int
	var updateRefBody github.UpdateRef
	var updateRefCalls int
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1":
			body := `{"number":1,"state":"open","title":"Update","head":{"sha":"` + headSHA + `","ref":"feature","repo":{"full_name":"o/r"}},"base":{"sha":"base-sha","ref":"master"},"user":{"login":"alice"},"mergeable":true,"mergeable_state":"clean","labels":[{"name":"ci:auto-merge"}]}`
			return jsonHTTPResponse(req, http.StatusOK, body), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/branches/master":
			return jsonHTTPResponse(req, http.StatusOK, `{"name":"master","commit":{"sha":"base-sha"}}`), nil
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/r/compare/"):
			if headSHA == "old-sha" {
				return jsonHTTPResponse(req, http.StatusOK, `{"behind_by":1}`), nil
			}
			return jsonHTTPResponse(req, http.StatusOK, `{"behind_by":0}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1/reviews":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1/files":
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/r/commits/") && strings.HasSuffix(req.URL.Path, "/check-runs"):
			conclusion := "success"
			if failLint {
				conclusion = "failure"
			}
			body := `{"total_count":1,"check_runs":[{"name":"lint","status":"completed","conclusion":"` + conclusion + `"}]}`
			return jsonHTTPResponse(req, http.StatusOK, body), nil
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/statuses"):
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r":
			return jsonHTTPResponse(req, http.StatusOK, `{"allow_merge_commit":true}`), nil
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/r/rules/branches/"):
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		case req.Method == http.MethodPut && req.URL.Path == "/repos/o/r/pulls/1/update-branch":
			updateBranchCalls++
			headSHA = "merge-sha"
			failLint = true
			return jsonHTTPResponse(req, http.StatusOK, `{"message":"Updating pull request branch."}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/git/commits/merge-sha":
			return jsonHTTPResponse(req, http.StatusOK, `{"sha":"merge-sha","parents":[{"sha":"old-sha"},{"sha":"base-sha"}]}`), nil
		case req.Method == http.MethodPatch && req.URL.Path == "/repos/o/r/git/refs/heads/feature":
			updateRefCalls++
			if err := json.NewDecoder(req.Body).Decode(&updateRefBody); err != nil {
				t.Errorf("decode update ref body: %v", err)
			}
			return jsonHTTPResponse(req, http.StatusOK, `{"ref":"refs/heads/feature","object":{"sha":"old-sha"}}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/check-runs":
			return jsonHTTPResponse(req, http.StatusCreated, `{"id":77,"name":"Merge Queue","status":"completed","conclusion":"neutral"}`), nil
		case req.Method == http.MethodPatch && strings.HasPrefix(req.URL.Path, "/repos/o/r/check-runs/"):
			return jsonHTTPResponse(req, http.StatusOK, `{"id":77,"name":"Merge Queue","status":"completed","conclusion":"neutral"}`), nil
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
	repo := &store.Repo{FullName: "o/r", Owner: "o", Name: "r", DefaultBranch: "master"}
	cp := &clientPair{rest: rest}

	if err := engine.processQueue(ctx, repo, cp, cfg, "default"); err != nil {
		t.Fatalf("first processQueue: %v", err)
	}
	if updateBranchCalls != 1 {
		t.Fatalf("update branch calls = %d, want 1", updateBranchCalls)
	}
	entries, err := st.ListQueueEntries(ctx, "o/r", "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].HeadSHA != "old-sha" || entries[0].RollbackSHA != "old-sha" {
		t.Fatalf("queue entry after update = %+v", entries)
	}

	if err := engine.processQueue(ctx, repo, cp, cfg, "default"); err != nil {
		t.Fatalf("second processQueue: %v", err)
	}
	if updateRefCalls != 1 {
		t.Fatalf("update ref calls = %d, want 1", updateRefCalls)
	}
	if updateRefBody.SHA != "old-sha" || updateRefBody.Force == nil || !*updateRefBody.Force {
		t.Fatalf("update ref body = %+v", updateRefBody)
	}
	entries, err = st.ListQueueEntries(ctx, "o/r", "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("queue entries after failure = %+v, want none", entries)
	}
	block, ok, err := st.GetQueueBlock(ctx, "o/r", 1)
	if err != nil || !ok {
		t.Fatalf("queue block = %+v, %v, %v", block, ok, err)
	}
	if block.HeadSHA != "old-sha" || !strings.Contains(block.Reason, "Checks failed") {
		t.Fatalf("queue block = %+v", block)
	}
}
