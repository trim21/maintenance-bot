package bot

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"github.com/google/go-github/v93/github"
	"github.com/trim21/errgo"

	"github.com/trim21/maintenance-bot/internal/migrate"
)

type MigrateOptions struct {
	Owner  string
	Name   string
	Repo   string
	Branch string
	DryRun bool
}

type MigrateResult struct {
	Content []byte
	PRURL   string
}

type MigrateError struct {
	msg string
}

func (e *MigrateError) Error() string { return e.msg }

func migrateErrorf(format string, args ...any) *MigrateError {
	return &MigrateError{msg: fmt.Sprintf(format, args...)}
}

func ParseMigrateArgs(args []string) (MigrateOptions, error) {
	var opts MigrateOptions
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.StringVar(&opts.Repo, "repo", "", "repository to migrate, in owner/name format")
	fs.StringVar(&opts.Branch, "branch", "ci/maintenance-bot-migrate-config", "branch name for the migration pull request")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "print converted config without creating a branch or pull request")
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() != 0 {
		return opts, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	opts.Repo = strings.TrimSpace(opts.Repo)
	if opts.Repo == "" {
		return opts, fmt.Errorf("--repo is required (owner/name)")
	}
	parts := strings.Split(opts.Repo, "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return opts, fmt.Errorf("invalid --repo %q, expected owner/name", opts.Repo)
	}
	opts.Owner = strings.TrimSpace(parts[0])
	opts.Name = strings.TrimSpace(parts[1])
	opts.Repo = opts.Owner + "/" + opts.Name
	opts.Branch = strings.TrimSpace(opts.Branch)
	if opts.Branch == "" {
		return opts, fmt.Errorf("--branch must not be empty")
	}
	return opts, nil
}

// MigrateRepo converts .github/mergify.yml on the default branch to
// .github/maintenance-bot.yaml and, unless DryRun is set, opens a pull request
// with the converted file.
func MigrateRepo(ctx context.Context, clients *Clients, opts MigrateOptions) (*MigrateResult, *MigrateError, error) {
	rest := clients.REST
	ghRepo, _, err := rest.Repositories.Get(ctx, opts.Owner, opts.Name)
	if err != nil {
		return nil, nil, errgo.Wrap(err, fmt.Sprintf("get repository %s", opts.Repo))
	}
	if ghRepo.GetArchived() || ghRepo.GetDisabled() || (ghRepo.HasPullRequests != nil && !ghRepo.GetHasPullRequests()) {
		return nil, migrateErrorf("repository %s does not allow pull requests", opts.Repo), nil
	}
	defaultBranch := ghRepo.GetDefaultBranch()
	if defaultBranch == "" {
		defaultBranch = "master"
	}

	if file, _, _, err := rest.Repositories.GetContents(ctx, opts.Owner, opts.Name, ".github/maintenance-bot.yaml", &github.RepositoryContentGetOptions{Ref: defaultBranch}); err == nil && file != nil {
		return nil, migrateErrorf(".github/maintenance-bot.yaml already exists on %s", defaultBranch), nil
	} else if err != nil && !isNotFound(err) {
		return nil, nil, errgo.Wrap(err, "check existing .github/maintenance-bot.yaml")
	}

	legacyContent, configErr, err := fetchConfigContent(ctx, rest, opts.Owner, opts.Name, defaultBranch, ".github/mergify.yml")
	if err != nil {
		return nil, nil, err
	}
	if configErr != nil {
		if configErr.kind == ConfigErrorNotFound {
			return nil, migrateErrorf(".github/mergify.yml not found on %s", defaultBranch), nil
		}
		return nil, migrateErrorf("%s", configErr.Error()), nil
	}
	converted, err := migrate.Convert([]byte(legacyContent))
	if err != nil {
		return nil, migrateErrorf("convert .github/mergify.yml: %v", err), nil
	}
	if opts.DryRun {
		return &MigrateResult{Content: converted}, nil, nil
	}

	branchInfo, _, err := rest.Repositories.GetBranch(ctx, opts.Owner, opts.Name, defaultBranch, 0)
	if err != nil {
		return nil, nil, errgo.Wrap(err, fmt.Sprintf("get default branch %s", defaultBranch))
	}
	baseSHA := branchInfo.GetCommit().GetSHA()
	if baseSHA == "" {
		return nil, nil, errgo.Trace(fmt.Errorf("default branch %s has no commit SHA", defaultBranch))
	}

	if _, _, err := rest.Git.GetRef(ctx, opts.Owner, opts.Name, "heads/"+opts.Branch); err == nil {
		return nil, migrateErrorf("branch %q already exists", opts.Branch), nil
	} else if !isNotFound(err) {
		return nil, nil, errgo.Wrap(err, fmt.Sprintf("check branch %q", opts.Branch))
	}
	if _, _, err := rest.Git.CreateRef(ctx, opts.Owner, opts.Name, github.CreateRef{
		Ref: "refs/heads/" + opts.Branch,
		SHA: baseSHA,
	}); err != nil {
		return nil, nil, errgo.Wrap(err, fmt.Sprintf("create branch %q", opts.Branch))
	}

	message := "Add .github/maintenance-bot.yaml migrated from Mergify"
	branch := opts.Branch
	if _, _, err := rest.Repositories.CreateFile(ctx, opts.Owner, opts.Name, ".github/maintenance-bot.yaml", &github.RepositoryContentFileOptions{
		Message: &message,
		Content: converted,
		Branch:  &branch,
	}); err != nil {
		return nil, nil, errgo.Wrap(err, fmt.Sprintf("create .github/maintenance-bot.yaml on %s", opts.Branch))
	}

	legacyFile, _, _, err := rest.Repositories.GetContents(ctx, opts.Owner, opts.Name, ".github/mergify.yml", &github.RepositoryContentGetOptions{Ref: opts.Branch})
	if err != nil {
		return nil, nil, errgo.Wrap(err, fmt.Sprintf("get .github/mergify.yml on %s", opts.Branch))
	}
	legacySHA := legacyFile.GetSHA()
	if legacySHA == "" {
		return nil, nil, errgo.Trace(fmt.Errorf(".github/mergify.yml on %s has no SHA", opts.Branch))
	}
	deleteMessage := "Remove .github/mergify.yml after migration"
	if _, _, err := rest.Repositories.DeleteFile(ctx, opts.Owner, opts.Name, ".github/mergify.yml", &github.RepositoryContentFileOptions{
		Message: &deleteMessage,
		Branch:  &branch,
		SHA:     &legacySHA,
	}); err != nil {
		return nil, nil, errgo.Wrap(err, fmt.Sprintf("delete .github/mergify.yml on %s", opts.Branch))
	}

	title := migrationPRTitle
	body := "This pull request adds `.github/maintenance-bot.yaml`, converted from `.github/mergify.yml` and validated against the maintenance-bot configuration syntax.\n\nThe old `.github/mergify.yml` is removed after migration."
	pr, _, err := rest.PullRequests.Create(ctx, opts.Owner, opts.Name, github.CreatePullRequest{
		Title: &title,
		Head:  opts.Branch,
		Base:  defaultBranch,
		Body:  &body,
	})
	if err != nil {
		return nil, nil, errgo.Wrap(err, "create pull request")
	}
	return &MigrateResult{Content: converted, PRURL: pr.GetHTMLURL()}, nil, nil
}
