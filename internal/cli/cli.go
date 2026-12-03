// Package cli parses the gh-flaky command line and wires the other packages
// together. It is the only package that knows about flags, exit codes and
// process I/O.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/cli/go-gh/v2/pkg/repository"
)

// Exit codes returned by Run.
const (
	ExitOK    = 0
	ExitError = 1
	ExitUsage = 2
)

// maxDays bounds --days. GitHub keeps workflow run history for at most 400
// days, so a longer window can never return more data.
const maxDays = 400

// Options holds the parsed command line.
type Options struct {
	Repo     repository.Repository
	Days     int
	Workflow string
	JSON     bool
	Refresh  bool
}

// resolveRepoFunc returns the repository to analyze when --repo is not given.
// It is a variable so tests do not depend on the working directory's git
// remotes.
type resolveRepoFunc func() (repository.Repository, error)

// Run executes gh-flaky with the given arguments (excluding the program name)
// and returns the process exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseArgs(args, stderr, repository.Current)
	if errors.Is(err, flag.ErrHelp) {
		return ExitOK
	}
	if err != nil {
		fmt.Fprintf(stderr, "gh flaky: %v\n", err)
		return ExitUsage
	}
	if err := run(ctx, opts, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "gh flaky: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func run(_ context.Context, opts Options, _, _ io.Writer) error {
	return fmt.Errorf("analysis of %s/%s is not implemented yet", opts.Repo.Owner, opts.Repo.Name)
}

const usageText = `Find flaky GitHub Actions jobs and the CI time they waste.

A job is flaky when it failed and then passed on the same commit.

Usage:
  gh flaky [flags]

Flags:
  -R, --repo [HOST/]OWNER/NAME   repository to analyze (default: current repository)
      --days N                   look back N days (default 30, max 400)
      --workflow NAME            only analyze the workflow with this name or file name
      --json                     print the report as JSON
      --refresh                  ignore the local cache and fetch everything again
  -h, --help                     show this help
`

func parseArgs(args []string, stderr io.Writer, resolve resolveRepoFunc) (Options, error) {
	var (
		opts Options
		repo string
	)

	fs := flag.NewFlagSet("gh flaky", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usageText) }

	fs.StringVar(&repo, "repo", "", "")
	fs.StringVar(&repo, "R", "", "")
	fs.IntVar(&opts.Days, "days", 30, "")
	fs.StringVar(&opts.Workflow, "workflow", "", "")
	fs.BoolVar(&opts.JSON, "json", false, "")
	fs.BoolVar(&opts.Refresh, "refresh", false, "")

	if err := fs.Parse(args); err != nil {
		return Options{}, err
	}
	if fs.NArg() > 0 {
		return Options{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if opts.Days < 1 || opts.Days > maxDays {
		return Options{}, fmt.Errorf("--days must be between 1 and %d, got %d", maxDays, opts.Days)
	}

	var err error
	if repo != "" {
		opts.Repo, err = repository.Parse(repo)
		if err != nil {
			return Options{}, fmt.Errorf("invalid --repo %q: %w", repo, err)
		}
	} else {
		opts.Repo, err = resolve()
		if err != nil {
			return Options{}, fmt.Errorf("could not determine the repository, use --repo: %w", err)
		}
	}
	return opts, nil
}
