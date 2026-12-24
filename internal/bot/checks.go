package bot

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/go-github/v93/github"
	"github.com/rs/zerolog/log"

	"github.com/trim21/errgo"
	"github.com/trim21/maintenance-bot/internal/rules"
	"github.com/trim21/maintenance-bot/internal/store"
)

const (
	checkRunSummary       = "Summary"
	checkRunConfiguration = "Configuration"
	checkRunMergeQueue    = "Merge Queue"
)

func upsertCheckRun(ctx context.Context, rest *github.Client, st *store.Store, repoFullName, owner, repo, headSHA, name, title, summary, conclusion string) error {
	if headSHA == "" {
		return nil
	}
	status := "completed"
	output := &github.CheckRunOutput{
		Title:   &title,
		Summary: &summary,
	}
	if st != nil {
		id, ok, err := st.GetCheckRunID(ctx, repoFullName, headSHA, name)
		if err != nil {
			log.Warn().Err(err).Str("repo", repoFullName).Str("sha", headSHA).Str("check", name).Msg("read check run id failed")
		} else if ok {
			_, resp, updateErr := rest.Checks.UpdateCheckRun(ctx, owner, repo, id, github.UpdateCheckRunOptions{
				Name:       name,
				Status:     &status,
				Conclusion: &conclusion,
				Output:     output,
			})
			if updateErr == nil {
				return nil
			}
			if resp == nil || resp.StatusCode != http.StatusNotFound {
				return errgo.Wrap(updateErr, fmt.Sprintf("update %s check run %s/%s@%s", name, owner, repo, headSHA))
			}
		}
	}
	created, _, err := rest.Checks.CreateCheckRun(ctx, owner, repo, github.CreateCheckRunOptions{
		Name:       name,
		HeadSHA:    headSHA,
		Status:     &status,
		Conclusion: &conclusion,
		Output:     output,
	})
	if err != nil {
		return errgo.Wrap(err, fmt.Sprintf("create %s check run %s/%s@%s", name, owner, repo, headSHA))
	}
	if st != nil && created.GetID() != 0 {
		if err := st.SaveCheckRunID(ctx, repoFullName, headSHA, name, created.GetID()); err != nil {
			log.Warn().Err(err).Str("repo", repoFullName).Str("sha", headSHA).Str("check", name).Msg("save check run id failed")
		}
	}
	return nil
}

func createSummaryCheck(ctx context.Context, rest *github.Client, st *store.Store, repoFullName, owner, repo, headSHA, title, summary string) error {
	return upsertCheckRun(ctx, rest, st, repoFullName, owner, repo, headSHA, checkRunSummary, title, summary, "success")
}

type configCheckStatus int

const (
	configCheckNotChanged configCheckStatus = iota
	configCheckValid
	configCheckRemoved
	configCheckInvalid
)

func checkPRConfig(ctx context.Context, rest *github.Client, st *store.Store, repoFullName, owner, repo string, number int, headSHA, configPath string) (configCheckStatus, error) {
	changed, err := findChangedFile(ctx, rest, owner, repo, number, configPath)
	if err != nil {
		return configCheckNotChanged, err
	}
	if !changed {
		return configCheckNotChanged, nil
	}

	content, configErr, err := fetchConfigContent(ctx, rest, owner, repo, headSHA, configPath)
	if err != nil {
		return configCheckNotChanged, err
	}
	if configErr != nil {
		if configErr.kind == ConfigErrorNotFound {
			checkErr := upsertCheckRun(ctx, rest, st, repoFullName, owner, repo, headSHA, checkRunConfiguration,
				"Configuration file removed",
				fmt.Sprintf("`%s` was removed in this pull request.", configPath),
				"neutral")
			return configCheckRemoved, checkErr
		}
		checkErr := upsertCheckRun(ctx, rest, st, repoFullName, owner, repo, headSHA, checkRunConfiguration,
			"Invalid configuration file",
			fmt.Sprintf("Failed to read `%s`:\n\n```\n%s\n```", configPath, configErr.Error()),
			"failure")
		return configCheckInvalid, checkErr
	}
	if _, parseErr := rules.ParseConfig([]byte(content)); parseErr != nil {
		checkErr := upsertCheckRun(ctx, rest, st, repoFullName, owner, repo, headSHA, checkRunConfiguration,
			"Invalid configuration file",
			fmt.Sprintf("`%s` is not a valid maintenance-bot configuration:\n\n```\n%s\n```", configPath, parseErr.Error()),
			"failure")
		return configCheckInvalid, checkErr
	}
	checkErr := upsertCheckRun(ctx, rest, st, repoFullName, owner, repo, headSHA, checkRunConfiguration,
		"Configuration file is valid",
		fmt.Sprintf("`%s` passed validation.", configPath),
		"success")
	return configCheckValid, checkErr
}
