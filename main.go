package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/palantir/go-githubapp/githubapp"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/trim21/errgo"

	"github.com/trim21/maintenance-bot/internal/bot"
	"github.com/trim21/maintenance-bot/internal/store"
)

func main() {
	zerolog.TimeFieldFormat = time.RFC3339Nano
	zerolog.MessageFieldName = "msg"
	zerolog.ErrorMarshalFunc = errgo.ZerologErrorMarshaler

	args := os.Args[1:]
	switch {
	case len(args) == 0 || args[0] == "server":
		runServer()
	case args[0] == "run":
		runCLI(args[1:])
	case args[0] == "migrate":
		runMigrate(args[1:])
	default:
		_, _ = fmt.Fprintf(os.Stderr, "usage: %s [server | run --repo owner/name [--pr N] [--config .github/maintenance-bot.yaml] | migrate --repo owner/name [--branch ...] [--dry-run]]\n", os.Args[0])
		os.Exit(2)
	}
}

func runServer() {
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
	go server.RunMigrationScheduler(ctx)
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

func runMigrate(args []string) {
	opts, err := bot.ParseMigrateArgs(args)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid arguments")
	}
	token := bot.GitHubTokenFromEnv()
	if token == "" {
		log.Fatal().Msg("GITHUB_TOKEN or GH_TOKEN is required in migrate mode")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	clients, err := bot.NewTokenClients(token)
	if err != nil {
		log.Fatal().Err(err).Msg("create github client")
	}
	result, migrateErr, err := bot.MigrateRepo(ctx, clients, opts)
	if err != nil {
		log.Fatal().Err(err).Str("repo", opts.Repo).Msg("migrate failed")
	}
	if migrateErr != nil {
		log.Fatal().Err(migrateErr).Str("repo", opts.Repo).Msg("migrate failed")
	}
	if opts.DryRun {
		_, _ = os.Stdout.Write(result.Content)
		return
	}
	log.Info().Str("repo", opts.Repo).Str("pr", result.PRURL).Msg("migration pull request created")
}

func runCLI(args []string) {
	commonCfg, err := bot.LoadCommonConfigFromEnv()
	if err != nil {
		log.Fatal().Err(err).Msg("invalid configuration")
	}
	opts, err := bot.ParseCLIArgs(args, commonCfg)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid arguments")
	}

	token := bot.GitHubTokenFromEnv()
	if token == "" {
		log.Fatal().Msg("GITHUB_TOKEN or GH_TOKEN is required in CLI mode")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(commonCfg.DatabaseURL)
	if err != nil {
		log.Fatal().Err(err).Msg("open database")
	}
	defer func() { _ = st.Close() }()

	clients, err := bot.NewTokenClients(token)
	if err != nil {
		log.Fatal().Err(err).Msg("create github client")
	}
	engine := bot.NewTokenEngine(st, clients, opts.ConfigPath)

	ghRepo, _, err := clients.REST.Repositories.Get(ctx, opts.Owner, opts.Name)
	if err != nil {
		log.Fatal().Err(err).Str("repo", opts.Repo).Msg("get repository")
	}
	defaultBranch := ghRepo.GetDefaultBranch()
	if defaultBranch == "" {
		defaultBranch = "master"
	}
	var defaultBranchSHA string
	if branch, _, err := clients.REST.Repositories.GetBranch(ctx, opts.Owner, opts.Name, defaultBranch, 0); err != nil {
		log.Warn().Err(err).Str("repo", opts.Repo).Str("branch", defaultBranch).Msg("resolve default branch head")
	} else {
		defaultBranchSHA = branch.GetCommit().GetSHA()
	}
	repo := store.Repo{
		FullName:         opts.Repo,
		Owner:            opts.Owner,
		Name:             opts.Name,
		DefaultBranch:    defaultBranch,
		DefaultBranchSHA: defaultBranchSHA,
	}
	if err := st.UpsertRepo(ctx, repo); err != nil {
		log.Fatal().Err(err).Str("repo", opts.Repo).Msg("save repository")
	}

	if opts.PR > 0 {
		if err := engine.ProcessPR(ctx, &repo, opts.PR, false); err != nil {
			log.Fatal().Err(err).Str("repo", opts.Repo).Int("pr", opts.PR).Msg("process pull request")
		}
		return
	}
	if err := engine.Rescan(ctx, &repo, 0, 0); err != nil {
		log.Fatal().Err(err).Str("repo", opts.Repo).Msg("rescan repository")
	}
}
