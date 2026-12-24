package bot

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-github/v93/github"

	"github.com/trim21/maintenance-bot/internal/store"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testResponse(req *http.Request, code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Status:     fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func TestLoadConfigCachesByDefaultBranchSHA(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	repo := store.Repo{FullName: "trim21/demo", Owner: "trim21", Name: "demo", DefaultBranch: "master", DefaultBranchSHA: "sha-1"}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}

	configV1 := "pull_request_rules:\n  - name: r1\n    conditions:\n      - conflict\n    actions:\n      label:\n        toggle: [conflict]\n"
	configV2 := "pull_request_rules:\n  - name: r2\n    conditions:\n      - conflict\n    actions:\n      label:\n        toggle: [conflict]\n"
	var fetches atomic.Int32
	var refs []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Path, "/repos/trim21/demo/branches/master") {
			return testResponse(req, 200, `{"name":"master","commit":{"sha":"sha-1"}}`), nil
		}
		if strings.HasPrefix(req.URL.Path, "/repos/trim21/demo/contents/.github/maintenance-bot.yaml") {
			fetches.Add(1)
			ref := req.URL.Query().Get("ref")
			refs = append(refs, ref)
			content := configV1
			if ref == "sha-2" {
				content = configV2
			}
			encoded := base64.StdEncoding.EncodeToString([]byte(content))
			body := fmt.Sprintf(`{"type":"file","name":"maintenance-bot.yaml","path":".github/maintenance-bot.yaml","encoding":"base64","content":%q,"size":%d}`, encoded, len(content))
			return testResponse(req, 200, body), nil
		}
		return testResponse(req, 404, `{"message":"Not Found"}`), nil
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}

	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	cfg, configErr, err := engine.loadConfig(ctx, rest, &repo)
	if err != nil || configErr != nil {
		t.Fatalf("loadConfig: configErr=%v err=%v", configErr, err)
	}
	if cfg == nil || len(cfg.PullRequestRules) != 1 || cfg.PullRequestRules[0].Name != "r1" {
		t.Fatalf("cfg = %+v", cfg)
	}
	if fetches.Load() != 1 || len(refs) != 1 || refs[0] != "sha-1" {
		t.Fatalf("fetches=%d refs=%v", fetches.Load(), refs)
	}

	// In-memory cache: no GitHub fetch.
	if _, configErr, err := engine.loadConfig(ctx, rest, &repo); err != nil || configErr != nil {
		t.Fatalf("loadConfig: configErr=%v err=%v", configErr, err)
	}
	if fetches.Load() != 1 {
		t.Fatalf("memory cache missed, fetches=%d", fetches.Load())
	}

	// New engine process with the same DB hits the persistent config cache.
	engine2 := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	cfg, configErr, err = engine2.loadConfig(ctx, rest, &repo)
	if err != nil || configErr != nil || cfg == nil || cfg.PullRequestRules[0].Name != "r1" {
		t.Fatalf("persistent cache cfg=%+v configErr=%v err=%v", cfg, configErr, err)
	}
	if fetches.Load() != 1 {
		t.Fatalf("persistent cache missed, fetches=%d", fetches.Load())
	}

	// New default branch SHA triggers one refetch and replaces the cache entry.
	repo.DefaultBranchSHA = "sha-2"
	cfg, configErr, err = engine2.loadConfig(ctx, rest, &repo)
	if err != nil || configErr != nil || cfg == nil || cfg.PullRequestRules[0].Name != "r2" {
		t.Fatalf("new sha cfg=%+v configErr=%v err=%v", cfg, configErr, err)
	}
	if fetches.Load() != 2 || refs[1] != "sha-2" {
		t.Fatalf("new sha fetches=%d refs=%v", fetches.Load(), refs)
	}
	if _, ok, _ := st.GetConfigCache(ctx, "trim21/demo", "sha-1", ".github/maintenance-bot.yaml"); ok {
		t.Fatal("old sha cache should be pruned")
	}
	if content, ok, _ := st.GetConfigCache(ctx, "trim21/demo", "sha-2", ".github/maintenance-bot.yaml"); !ok || content != configV2 {
		t.Fatalf("new sha cache = %q, %v", content, ok)
	}

	// Missing SHA resolves branch head once and stores it on the repo.
	repo2 := store.Repo{FullName: "trim21/demo", Owner: "trim21", Name: "demo", DefaultBranch: "master"}
	if err := st.UpsertRepo(ctx, repo2); err != nil {
		t.Fatal(err)
	}
	repo2 = store.Repo{FullName: "trim21/demo", Owner: "trim21", Name: "demo", DefaultBranch: "master"}
	// Reset SHA to empty after upsert preserving old value is not possible via UpsertRepo;
	// simulate a fresh row in the store by updating to empty first.
	if err := st.UpdateRepoDefaultBranchSHA(ctx, "trim21/demo", ""); err != nil {
		t.Fatal(err)
	}
	engine3 := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	if _, configErr, err := engine3.loadConfig(ctx, rest, &repo2); err != nil || configErr != nil {
		t.Fatalf("loadConfig with empty sha: configErr=%v err=%v", configErr, err)
	}
	if repo2.DefaultBranchSHA != "sha-1" {
		t.Fatalf("resolved sha = %q", repo2.DefaultBranchSHA)
	}
	stored, err := st.GetRepo(ctx, "trim21/demo")
	if err != nil || stored.DefaultBranchSHA != "sha-1" {
		t.Fatalf("stored repo = %+v, %v", stored, err)
	}
	if fetches.Load() != 3 || refs[2] != "sha-1" {
		t.Fatalf("branch resolution fetch count=%d refs=%v", fetches.Load(), refs)
	}
}
