package bot

import (
	"os"
	"strings"
	"testing"
)

func TestParseCLIArgs(t *testing.T) {
	defaults := Config{ConfigPath: ".github/maintenance-bot.yaml"}

	opts, err := ParseCLIArgs([]string{"--repo", "trim21/demo", "--pr", "123"}, defaults)
	if err != nil {
		t.Fatalf("ParseCLIArgs: %v", err)
	}
	if opts.Owner != "trim21" || opts.Name != "demo" || opts.Repo != "trim21/demo" || opts.PR != 123 || opts.ConfigPath != ".github/maintenance-bot.yaml" {
		t.Fatalf("options = %+v", opts)
	}

	opts, err = ParseCLIArgs([]string{"--repo", "trim21/demo", "--config", "custom.yml"}, defaults)
	if err != nil {
		t.Fatalf("ParseCLIArgs without pr: %v", err)
	}
	if opts.PR != 0 || opts.ConfigPath != "custom.yml" {
		t.Fatalf("options = %+v", opts)
	}

	cases := [][]string{
		{},
		{"--repo", "invalid"},
		{"--repo", "trim21/"},
		{"--repo", "trim21/demo", "--pr", "-1"},
		{"--repo", "trim21/demo", "extra"},
		{"--unknown"},
	}
	for _, args := range cases {
		if _, err := ParseCLIArgs(args, defaults); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}
}

func TestTokenClients(t *testing.T) {
	if _, err := NewTokenClients(""); err == nil {
		t.Fatal("expected error for empty token")
	}
	clients, err := NewTokenClients("test-token")
	if err != nil {
		t.Fatalf("NewTokenClients: %v", err)
	}
	if clients.REST == nil || clients.GraphQL == nil {
		t.Fatal("token clients should be non-nil")
	}
	engine := NewTokenEngine(nil, clients, ".github/maintenance-bot.yaml")
	pair, err := engine.getClients(999)
	if err != nil {
		t.Fatalf("getClients: %v", err)
	}
	if pair.rest != clients.REST || pair.v4 != clients.GraphQL {
		t.Fatal("token engine did not return token clients")
	}
}

func TestLoadCommonConfigFromEnv(t *testing.T) {
	t.Setenv("CONCURRENCY", "")
	t.Setenv("SCAN_INTERVAL", "")
	t.Setenv("AUTO_MIGRATE", "")
	t.Setenv("MIGRATION_START", "")
	t.Setenv("MIGRATION_WEEKS", "")
	cfg, err := LoadCommonConfigFromEnv()
	if err != nil {
		t.Fatalf("LoadCommonConfigFromEnv: %v", err)
	}
	if cfg.Concurrency != 4 || cfg.ScanInterval.String() != "2h0m0s" || cfg.ConfigPath != ".github/maintenance-bot.yaml" || cfg.AppSlug != "maintenance-bot" {
		t.Fatalf("default config = %+v", cfg)
	}
	if !cfg.AutoMigrate || cfg.MigrationStart.Format("2006-01-02") != "2026-12-20" || cfg.MigrationWeeks != 40 {
		t.Fatalf("default migration config = %+v", cfg)
	}

	t.Setenv("CONCURRENCY", "2")
	t.Setenv("SCAN_INTERVAL", "30s")
	t.Setenv("AUTO_MIGRATE", "false")
	t.Setenv("MIGRATION_START", "2027-02-03")
	t.Setenv("MIGRATION_WEEKS", "6")
	cfg, err = LoadCommonConfigFromEnv()
	if err != nil || cfg.Concurrency != 2 || cfg.ScanInterval.String() != "30s" || cfg.AutoMigrate ||
		cfg.MigrationStart.Format("2006-01-02") != "2027-02-03" || cfg.MigrationWeeks != 6 {
		t.Fatalf("custom config = %+v, %v", cfg, err)
	}

	t.Setenv("CONCURRENCY", "bad")
	if _, err := LoadCommonConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "CONCURRENCY") {
		t.Fatalf("expected CONCURRENCY error, got %v", err)
	}
	t.Setenv("CONCURRENCY", "2")
	t.Setenv("SCAN_INTERVAL", "bad")
	if _, err := LoadCommonConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "SCAN_INTERVAL") {
		t.Fatalf("expected SCAN_INTERVAL error, got %v", err)
	}
	t.Setenv("SCAN_INTERVAL", "30s")
	t.Setenv("AUTO_MIGRATE", "bad")
	if _, err := LoadCommonConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "AUTO_MIGRATE") {
		t.Fatalf("expected AUTO_MIGRATE error, got %v", err)
	}
	t.Setenv("AUTO_MIGRATE", "true")
	t.Setenv("MIGRATION_START", "2027/01/01")
	if _, err := LoadCommonConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "MIGRATION_START") {
		t.Fatalf("expected MIGRATION_START error, got %v", err)
	}
	t.Setenv("MIGRATION_START", "2027-01-01")
	t.Setenv("MIGRATION_WEEKS", "0")
	if _, err := LoadCommonConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "MIGRATION_WEEKS") {
		t.Fatalf("expected MIGRATION_WEEKS error, got %v", err)
	}
}

func TestLoadConfigFromEnvPrivateKeyFile(t *testing.T) {
	keyPath := t.TempDir() + "/private-key.pem"
	const key = "-----BEGIN RSA PRIVATE KEY-----\nZmFrZQ==\n-----END RSA PRIVATE KEY-----"
	if err := os.WriteFile(keyPath, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONCURRENCY", "")
	t.Setenv("SCAN_INTERVAL", "")
	t.Setenv("GITHUB_APP_ID", "12345")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "")
	t.Setenv("GITHUB_APP_PRIVATE_KEY_FILE", keyPath)
	t.Setenv("GITHUB_WEBHOOK_SECRET", "secret")
	cfg, err := LoadConfigFromEnv()
	if err != nil {
		t.Fatalf("LoadConfigFromEnv: %v", err)
	}
	if cfg.PrivateKey != key || cfg.AppID != 12345 || cfg.WebhookSecret != "secret" {
		t.Fatalf("config = %+v", cfg)
	}

	t.Setenv("GITHUB_APP_PRIVATE_KEY_FILE", keyPath+".missing")
	if _, err := LoadConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "GITHUB_APP_PRIVATE_KEY_FILE") {
		t.Fatalf("expected missing private key file error, got %v", err)
	}
}

func TestGitHubTokenFromEnv(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "primary")
	t.Setenv("GH_TOKEN", "fallback")
	if got := GitHubTokenFromEnv(); got != "primary" {
		t.Fatalf("GitHubTokenFromEnv = %q", got)
	}
	t.Setenv("GITHUB_TOKEN", "")
	if got := GitHubTokenFromEnv(); got != "fallback" {
		t.Fatalf("GitHubTokenFromEnv fallback = %q", got)
	}
}
