package bot

import (
	"encoding/base64"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr          string
	AppID         int64
	PrivateKey    string
	WebhookSecret string
	DatabaseURL   string
	Concurrency   int
	ScanInterval  time.Duration
	ConfigPath    string
	AppSlug       string
}

func LoadCommonConfigFromEnv() (Config, error) {
	cfg := Config{
		Addr:         envOrDefault("ADDR", ":8080"),
		DatabaseURL:  envOrDefault("DATABASE_URL", "data/maintenance-bot.db"),
		ConfigPath:   envOrDefault("CONFIG_PATH", ".github/maintenance-bot.yaml"),
		AppSlug:      envOrDefault("GITHUB_APP_SLUG", "maintenance-bot"),
		Concurrency:  4,
		ScanInterval: 2 * time.Hour,
	}

	if v := os.Getenv("CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return cfg, fmt.Errorf("invalid CONCURRENCY %q", v)
		}
		cfg.Concurrency = n
	}
	if v := os.Getenv("SCAN_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return cfg, fmt.Errorf("invalid SCAN_INTERVAL %q", v)
		}
		cfg.ScanInterval = d
	}
	return cfg, nil
}

func LoadConfigFromEnv() (Config, error) {
	cfg, err := LoadCommonConfigFromEnv()
	if err != nil {
		return cfg, err
	}

	appIDStr := os.Getenv("GITHUB_APP_ID")
	if appIDStr == "" {
		return cfg, fmt.Errorf("GITHUB_APP_ID is required")
	}
	appID, err := strconv.ParseInt(appIDStr, 10, 64)
	if err != nil {
		return cfg, fmt.Errorf("invalid GITHUB_APP_ID: %w", err)
	}
	cfg.AppID = appID

	privateKey := os.Getenv("GITHUB_APP_PRIVATE_KEY")
	if privateKey == "" {
		if keyFile := os.Getenv("GITHUB_APP_PRIVATE_KEY_FILE"); keyFile != "" {
			data, readErr := os.ReadFile(keyFile)
			if readErr != nil {
				return cfg, fmt.Errorf("read GITHUB_APP_PRIVATE_KEY_FILE: %w", readErr)
			}
			privateKey = strings.TrimSpace(string(data))
		}
	}
	if privateKey == "" {
		return cfg, fmt.Errorf("GITHUB_APP_PRIVATE_KEY or GITHUB_APP_PRIVATE_KEY_FILE is required")
	}
	if !strings.Contains(privateKey, "-----BEGIN") {
		decoded, err := base64.StdEncoding.DecodeString(privateKey)
		if err != nil {
			return cfg, fmt.Errorf("GITHUB_APP_PRIVATE_KEY is neither PEM nor base64-encoded PEM: %w", err)
		}
		privateKey = string(decoded)
	}
	cfg.PrivateKey = privateKey

	cfg.WebhookSecret = os.Getenv("GITHUB_WEBHOOK_SECRET")
	if cfg.WebhookSecret == "" {
		return cfg, fmt.Errorf("GITHUB_WEBHOOK_SECRET is required")
	}
	return cfg, nil
}

func GitHubTokenFromEnv() string {
	if v := os.Getenv("GITHUB_TOKEN"); v != "" {
		return v
	}
	return os.Getenv("GH_TOKEN")
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
