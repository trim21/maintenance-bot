package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/palantir/go-githubapp/githubapp"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/trim21/maintenance-bot/internal/bot"
	"github.com/trim21/maintenance-bot/internal/store"
)

func main() {
	zerolog.TimeFieldFormat = time.RFC3339Nano
	zerolog.MessageFieldName = "msg"

	cfg, err := bot.LoadConfigFromEnv()
	if err != nil {
		log.Fatal().Err(err).Msg("invalid configuration")
	}

	st, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		log.Fatal().Err(err).Msg("open database")
	}
	defer func() { _ = st.Close() }()

	var appCfg githubapp.Config
	appCfg.V3APIURL = "https://api.github.com/"
	appCfg.V4APIURL = "https://api.github.com/graphql"
	appCfg.App.IntegrationID = cfg.AppID
	appCfg.App.PrivateKey = cfg.PrivateKey
	appCfg.App.WebhookSecret = cfg.WebhookSecret
	creator, err := githubapp.NewDefaultCachingClientCreator(appCfg, githubapp.WithClientTimeout(time.Minute))
	if err != nil {
		log.Fatal().Err(err).Msg("create github app client")
	}

	engine := bot.NewEngine(st, creator, cfg.ConfigPath)
	server := bot.NewServer(cfg, st, engine)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go server.RunScanner(ctx)
	go func() {
		log.Info().Str("addr", cfg.Addr).Msg("listening")
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal().Err(err).Msg("http server failed")
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Warn().Err(err).Msg("http shutdown failed")
	}
	server.Stop()
	log.Info().Msg("stopped")
}
