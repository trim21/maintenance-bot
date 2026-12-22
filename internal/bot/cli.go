package bot

import (
	"flag"
	"fmt"
	"strings"
)

type CLIOptions struct {
	Owner      string
	Name       string
	Repo       string
	PR         int
	ConfigPath string
}

func ParseCLIArgs(args []string, defaults Config) (CLIOptions, error) {
	var opts CLIOptions
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.StringVar(&opts.Repo, "repo", "", "repository to process, in owner/name format")
	fs.IntVar(&opts.PR, "pr", 0, "pull request number to process; omit to rescan all open pull requests")
	fs.StringVar(&opts.ConfigPath, "config", defaults.ConfigPath, "config file path inside the repository")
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
	if opts.PR < 0 {
		return opts, fmt.Errorf("--pr must not be negative")
	}
	if opts.ConfigPath == "" {
		opts.ConfigPath = ".github/maintenance-bot.yaml"
	}
	return opts, nil
}
