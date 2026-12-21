package bot

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-github/v93/github"

	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

func TestUpsertCheckRunUpdatesExistingRun(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var mu sync.Mutex
	var methods []string
	var updatePayload checkRunPayload
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		methods = append(methods, req.Method+" "+req.URL.Path)
		mu.Unlock()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/check-runs":
			return jsonHTTPResponse(req, http.StatusCreated, `{"id":77,"name":"Summary","status":"completed","conclusion":"success"}`), nil
		case req.Method == http.MethodPatch && req.URL.Path == "/repos/o/r/check-runs/77":
			if err := json.NewDecoder(req.Body).Decode(&updatePayload); err != nil {
				t.Errorf("decode update check run: %v", err)
			}
			return jsonHTTPResponse(req, http.StatusOK, `{"id":77,"name":"Summary","status":"completed","conclusion":"success"}`), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}

	if err := upsertCheckRun(ctx, rest, st, "o/r", "o", "r", "sha1", "Summary", "first title", "first summary", "success"); err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if err := upsertCheckRun(ctx, rest, st, "o/r", "o", "r", "sha1", "Summary", "second title", "second summary", "success"); err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(methods) != 2 || methods[0] != "POST /repos/o/r/check-runs" || methods[1] != "PATCH /repos/o/r/check-runs/77" {
		t.Fatalf("requests = %v", methods)
	}
	if updatePayload.Output.Title != "second title" || updatePayload.Output.Summary != "second summary" {
		t.Fatalf("update payload = %+v", updatePayload)
	}
	if id, ok, err := st.GetCheckRunID(ctx, "o/r", "sha1", "Summary"); err != nil || !ok || id != 77 {
		t.Fatalf("stored check run id = %d, %v, %v", id, ok, err)
	}
}

func TestFetchChecksKeepsAllSameNameStates(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/r/commits/sha1/check-runs"):
			body := `{"total_count":2,"check_runs":[
				{"id":1,"name":"test","status":"completed","conclusion":"failure"},
				{"id":2,"name":"test","status":"completed","conclusion":"success"}
			]}`
			return jsonHTTPResponse(req, http.StatusOK, body), nil
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/r/commits/sha1/statuses"):
			return jsonHTTPResponse(req, http.StatusOK, `[]`), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	states, err := fetchChecks(context.Background(), rest, "o", "r", "sha1")
	if err != nil {
		t.Fatalf("fetchChecks: %v", err)
	}
	if len(states["test"]) != 2 {
		t.Fatalf("states = %+v", states)
	}
	hasFailure, hasSuccess := false, false
	for _, state := range states["test"] {
		switch state {
		case rules.CheckFailure:
			hasFailure = true
		case rules.CheckSuccess:
			hasSuccess = true
		}
	}
	if !hasFailure || !hasSuccess {
		t.Fatalf("expected both failure and success states, got %+v", states)
	}
}
