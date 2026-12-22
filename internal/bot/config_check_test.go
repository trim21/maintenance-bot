package bot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-github/v93/github"

	"github.com/trim21/maintenance-bot/internal/store"
)

type checkRunPayload struct {
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Output     struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	} `json:"output"`
}

func jsonHTTPResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func runCheckPRConfig(t *testing.T, changedFiles []string, contentStatus int, content string) ([]checkRunPayload, error) {
	t.Helper()
	var mu sync.Mutex
	var checks []checkRunPayload
	filesBody, err := json.Marshal(func() []map[string]string {
		out := make([]map[string]string, 0, len(changedFiles))
		for _, f := range changedFiles {
			out = append(out, map[string]string{"filename": f})
		}
		return out
	}())
	if err != nil {
		t.Fatal(err)
	}

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/pulls/1/files":
			return jsonHTTPResponse(req, http.StatusOK, string(filesBody)), nil
		case req.Method == http.MethodGet && req.URL.Path == "/repos/o/r/contents/.github/maintenance-bot.yaml":
			if contentStatus == http.StatusNotFound {
				return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
			}
			encoded := base64.StdEncoding.EncodeToString([]byte(content))
			body := fmt.Sprintf(`{"type":"file","name":"maintenance-bot.yaml","path":".github/maintenance-bot.yaml","encoding":"base64","content":%q,"size":%d}`, encoded, len(content))
			return jsonHTTPResponse(req, contentStatus, body), nil
		case req.Method == http.MethodPost && req.URL.Path == "/repos/o/r/check-runs":
			var payload checkRunPayload
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Errorf("decode check run payload: %v", err)
			}
			mu.Lock()
			checks = append(checks, payload)
			mu.Unlock()
			return jsonHTTPResponse(req, http.StatusCreated, `{"id":1,"name":"Configuration","status":"completed","conclusion":"success"}`), nil
		default:
			return jsonHTTPResponse(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})
	rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := checkPRConfig(context.Background(), rest, st, "o/r", "o", "r", 1, "headsha", ".github/maintenance-bot.yaml"); err != nil {
		t.Fatalf("checkPRConfig: %v", err)
	}
	return checks, nil
}

func TestCheckPRConfig(t *testing.T) {
	valid := "pull_request_rules:\n  - name: conflicts\n    conditions:\n      - conflict\n    actions:\n      label:\n        toggle: [conflict]\n"
	invalidSchema := "pull_request_rules:\n  - name: conflicts\n    conditions:\n      - conflict\n    actions:\n      comment:\n        message: hi\n"

	t.Run("valid config", func(t *testing.T) {
		checks, err := runCheckPRConfig(t, []string{".github/maintenance-bot.yaml"}, http.StatusOK, valid)
		if err != nil {
			t.Fatal(err)
		}
		if len(checks) != 1 {
			t.Fatalf("checks = %d, want 1", len(checks))
		}
		chk := checks[0]
		if chk.Name != "Configuration" || chk.Conclusion != "success" || chk.HeadSHA != "headsha" {
			t.Fatalf("check = %+v", chk)
		}
		if !strings.Contains(chk.Output.Summary, ".github/maintenance-bot.yaml") {
			t.Fatalf("summary = %q", chk.Output.Summary)
		}
	})

	t.Run("invalid schema", func(t *testing.T) {
		checks, err := runCheckPRConfig(t, []string{".github/maintenance-bot.yaml"}, http.StatusOK, invalidSchema)
		if err != nil {
			t.Fatal(err)
		}
		if len(checks) != 1 || checks[0].Conclusion != "failure" {
			t.Fatalf("checks = %+v", checks)
		}
		if !strings.Contains(checks[0].Output.Summary, "not a valid maintenance-bot configuration") {
			t.Fatalf("summary = %q", checks[0].Output.Summary)
		}
	})

	t.Run("invalid yaml", func(t *testing.T) {
		checks, err := runCheckPRConfig(t, []string{".github/maintenance-bot.yaml"}, http.StatusOK, "\t")
		if err != nil {
			t.Fatal(err)
		}
		if len(checks) != 1 || checks[0].Conclusion != "failure" {
			t.Fatalf("checks = %+v", checks)
		}
	})

	t.Run("config removed", func(t *testing.T) {
		checks, err := runCheckPRConfig(t, []string{".github/maintenance-bot.yaml"}, http.StatusNotFound, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(checks) != 1 || checks[0].Conclusion != "neutral" {
			t.Fatalf("checks = %+v", checks)
		}
	})

	t.Run("config not changed", func(t *testing.T) {
		checks, err := runCheckPRConfig(t, []string{"README.md"}, http.StatusOK, valid)
		if err != nil {
			t.Fatal(err)
		}
		if len(checks) != 0 {
			t.Fatalf("unexpected checks: %+v", checks)
		}
	})
}
