# gh-flaky

[![CI](https://github.com/jjohnvu/gh-flaky/actions/workflows/ci.yml/badge.svg)](https://github.com/jjohnvu/gh-flaky/actions/workflows/ci.yml)

A [GitHub CLI](https://cli.github.com/) extension that finds flaky CI jobs in a repository: jobs that fail and then pass on the **same commit**, and how much CI time they waste.

> Status: early development. The API client, flaky detection and cache are
> built; the command does not run an analysis yet.

## Install

```sh
gh extension install jjohnvu/gh-flaky
```

## Usage

```sh
gh flaky                                # current repo, last 30 days
gh flaky --repo owner/name --days 14
gh flaky --workflow ci.yml --json
```

| Flag | Default | Description |
|---|---|---|
| `-R`, `--repo` | current repo | repository to analyze, as `[HOST/]OWNER/NAME` |
| `--days` | `30` | look back this many days (max 400) |
| `--workflow` | all | only analyze this workflow, by name, path or file name (use the file name if two workflows share a name) |
| `--json` | off | print the report as JSON |
| `--refresh` | off | ignore the local cache and fetch everything again |

## How it works

A job is flaky when it fails and then passes on the same commit. GitHub
exposes this through re-run attempts and through several runs on the same
`head_sha`, so gh-flaky needs only run and job metadata, not logs.

Runs and jobs are cached in SQLite in your user cache directory
(`~/Library/Caches/gh-flaky` on macOS, `~/.cache/gh-flaky` on Linux,
`%LocalAppData%\gh-flaky` on Windows). Every invocation still lists the
runs in the window, one request per 100 runs, because a re-run does not
change when a run was created; jobs are fetched only for runs that are new,
re-run or still in progress. Deleting the directory clears the cache.

See [docs/design.md](docs/design.md) for the definition of flaky, the edge
cases, the cache and rate-limit strategy, and the tradeoffs behind them.

## License

[MIT](LICENSE)
