package bot

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/go-github/v93/github"

	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

func TestLoadConfigErrorClassification(t *testing.T) {
	invalidContent := "not_valid: [yaml"
	encodedInvalid := base64.StdEncoding.EncodeToString([]byte(invalidContent))
	cases := []struct {
		name           string
		status         int
		body           string
		wantConfigKind ConfigErrorKind
		wantErr        bool
	}{
		{
			name:           "not found",
			status:         http.StatusNotFound,
			body:           `{"message":"Not Found"}`,
			wantConfigKind: ConfigErrorNotFound,
		},
		{
			name:   "invalid config",
			status: http.StatusOK,
			body: fmt.Sprintf(
				`{"type":"file","encoding":"base64","content":%q,"size":%d}`,
				encodedInvalid,
				len(invalidContent),
			),
			wantConfigKind: ConfigErrorInvalid,
		},
		{
			name:   "config too large",
			status: http.StatusOK,
			body: fmt.Sprintf(
				`{"type":"file","encoding":"base64","content":"","size":%d}`,
				rules.MaxConfigBytes+1,
			),
			wantConfigKind: ConfigErrorInvalid,
		},
		{
			name:    "unexpected api error",
			status:  http.StatusInternalServerError,
			body:    `{"message":"boom"}`,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return testResponse(req, tc.status, tc.body), nil
			})
			rest, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			repo := store.Repo{
				FullName:         "o/r",
				Owner:            "o",
				Name:             "r",
				DefaultBranchSHA: "sha",
			}
			engine := NewEngine(nil, nil, ".github/maintenance-bot.yaml")
			cfg, configErr, err := engine.loadConfig(context.Background(), rest, &repo)
			if cfg != nil {
				t.Fatalf("cfg = %+v, want nil", cfg)
			}
			if tc.wantErr {
				if configErr != nil || err == nil {
					t.Fatalf("configErr = %v, err = %v, want unexpected error", configErr, err)
				}
				var stacked interface{ Stack() string }
				if !errors.As(err, &stacked) || stacked.Stack() == "" {
					t.Fatalf("expected errgo stack, got %v", err)
				}
				return
			}
			if err != nil || configErr == nil {
				t.Fatalf("configErr = %v, err = %v", configErr, err)
			}
			if configErr.kind != tc.wantConfigKind {
				t.Fatalf("configErr kind = %v, want %v", configErr.kind, tc.wantConfigKind)
			}
		})
	}
}
