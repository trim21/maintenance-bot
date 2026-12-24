package bot

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v94/github"

	"github.com/trim21/maintenance-bot/internal/store"
)

const scanTestConfig = "pull_request_rules:\n  - name: conflicts\n    conditions:\n      - conflict\n    actions:\n      label:\n        toggle: [conflict]\n"

func TestBuildScanOrder(t *testing.T) {
	numbers := []int{1, 2, 3, 5}
	if got := buildScanOrder(numbers, 0); !reflect.DeepEqual(got, []int{1, 2, 3, 5}) {
		t.Fatalf("repo-wide order = %v", got)
	}
	if got := buildScanOrder(numbers, 3); !reflect.DeepEqual(got, []int{3, 1, 2, 5}) {
		t.Fatalf("focused open PR order = %v", got)
	}
	if got := buildScanOrder(numbers, 9); !reflect.DeepEqual(got, []int{9, 1, 2, 3, 5}) {
		t.Fatalf("focused closed/unknown PR order = %v", got)
	}
}

func newScanTestEngine(t *testing.T, transport http.RoundTripper, repo store.Repo) (*Engine, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(st, nil, ".github/maintenance-bot.yaml")
	engine.tokenClient = &clientPair{rest: rest}
	return engine, st
}

func TestRescanWithOptionsPushConfigComparison(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name       string
		newContent string
		wantList   bool
	}{
		{name: "unchanged config only processes queues", newContent: scanTestConfig, wantList: false},
		{name: "changed config triggers full scan", newContent: scanTestConfig + "# changed\n", wantList: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := store.Repo{
				FullName:         "o/r",
				Owner:            "o",
				Name:             "r",
				DefaultBranch:    "main",
				DefaultBranchSHA: "new-sha",
			}
			var mu sync.Mutex
			var refs []string
			listCalled := false
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
					ref := req.URL.Query().Get("ref")
					mu.Lock()
					refs = append(refs, ref)
					mu.Unlock()
					content := scanTestConfig
					if ref == "new-sha" {
						content = tc.newContent
					}
					encoded := base64.StdEncoding.EncodeToString([]byte(content))
					body := fmt.Sprintf(`{"type":"file","name":"maintenance-bot.yaml","path":".github/maintenance-bot.yaml","encoding":"base64","content":%q,"size":%d}`, encoded, len(content))
					return jsonHTTPResponse(req, http.StatusOK, body), nil
				case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls":
					mu.Lock()
					listCalled = true
					mu.Unlock()
					return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
				default:
					t.Errorf("unexpected request: %s %s?%s", req.Method, req.URL.Path, req.URL.RawQuery)
					return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
				}
			})
			engine, st := newScanTestEngine(t, transport, repo)
			if err := st.PutConfigCache(ctx, repo.FullName, "base-sha", ".github/maintenance-bot.yaml", scanTestConfig); err != nil {
				t.Fatal(err)
			}
			err := engine.RescanWithOptions(ctx, &repo, RescanOptions{
				ConfigBaseSHA: "base-sha",
				DiscoveredAt:  time.Now(),
			})
			if err != nil {
				t.Fatalf("RescanWithOptions: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if listCalled != tc.wantList {
				t.Fatalf("list PRs called = %v, want %v", listCalled, tc.wantList)
			}
			if tc.wantList && !reflect.DeepEqual(refs, []string{"new-sha"}) {
				t.Fatalf("config refs = %v", refs)
			}
			if !tc.wantList && !reflect.DeepEqual(refs, []string{"new-sha"}) {
				t.Fatalf("config refs = %v", refs)
			}
		})
	}
}

func TestRescanWithCommitTargetsOnlyScansMatchedPRs(t *testing.T) {
	ctx := context.Background()
	repo := store.Repo{
		FullName:         "o/r",
		Owner:            "o",
		Name:             "r",
		DefaultBranch:    "main",
		DefaultBranchSHA: "base-sha",
	}
	var mu sync.Mutex
	requested := make(map[string]bool)
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		requested[req.URL.Path] = true
		mu.Unlock()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/commits/abc/pulls":
			return jsonHTTPResponse(req, http.StatusOK, `[{"number":3,"state":"open"},{"number":4,"state":"closed"}]`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/3":
			return jsonHTTPResponse(req, http.StatusOK, `{"number":3,"state":"closed","title":"x","head":{"sha":"h","ref":"f"},"base":{"sha":"b","ref":"main"},"user":{"login":"a"}}`), nil
		default:
			t.Errorf("unexpected request: %s %s?%s", req.Method, req.URL.Path, req.URL.RawQuery)
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	engine, st := newScanTestEngine(t, transport, repo)
	if err := st.PutConfigCache(ctx, repo.FullName, repo.DefaultBranchSHA, ".github/maintenance-bot.yaml", scanTestConfig); err != nil {
		t.Fatal(err)
	}
	err := engine.RescanWithOptions(ctx, &repo, RescanOptions{
		CommitTargets: []RescanCommitTarget{{SHA: "abc", DiscoveredAt: time.Now()}},
		DiscoveredAt:  time.Now(),
	})
	if err != nil {
		t.Fatalf("RescanWithOptions: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !requested["/repos/o/r/commits/abc/pulls"] || !requested["/repos/o/r/pulls/3"] {
		t.Fatalf("requested = %v", requested)
	}
	if requested["/repos/o/r/pulls/4"] || requested["/repos/o/r/pulls"] {
		t.Fatalf("requested unexpected PRs: %v", requested)
	}
}

func TestRescanWithUnmatchedCommitTargetSkipsScan(t *testing.T) {
	ctx := context.Background()
	repo := store.Repo{
		FullName:         "o/r",
		Owner:            "o",
		Name:             "r",
		DefaultBranch:    "main",
		DefaultBranchSHA: "base-sha",
	}
	var mu sync.Mutex
	requested := make(map[string]bool)
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		requested[req.URL.Path] = true
		mu.Unlock()
		if req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/commits/none/pulls" {
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		}
		t.Errorf("unexpected request: %s %s?%s", req.Method, req.URL.Path, req.URL.RawQuery)
		return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
	})
	engine, st := newScanTestEngine(t, transport, repo)
	if err := st.PutConfigCache(ctx, repo.FullName, repo.DefaultBranchSHA, ".github/maintenance-bot.yaml", scanTestConfig); err != nil {
		t.Fatal(err)
	}
	err := engine.RescanWithOptions(ctx, &repo, RescanOptions{
		CommitTargets: []RescanCommitTarget{{SHA: "none", DiscoveredAt: time.Now()}},
		DiscoveredAt:  time.Now(),
	})
	if err != nil {
		t.Fatalf("RescanWithOptions: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requested) != 1 || !requested["/repos/o/r/commits/none/pulls"] {
		t.Fatalf("requested = %v", requested)
	}
}
