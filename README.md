# gh-flaky

[![CI](https://github.com/jjohnvu/gh-flaky/actions/workflows/ci.yml/badge.svg)](https://github.com/jjohnvu/gh-flaky/actions/workflows/ci.yml)

A [GitHub CLI](https://cli.github.com/) extension that finds flaky CI jobs in a repository: jobs that fail and then pass on the **same commit**, and how much CI time they waste.

> Status: early development, before v1.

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

## Output

A real run against [cli/cli](https://github.com/cli/cli) on 2026-12-04:

```console
$ gh flaky --repo cli/cli --days 14
Flaky jobs in cli/cli, 2026-11-20 to 2026-12-04 (1,793 runs)

JOB                       WORKFLOW                EVENT       FLAKY  RATE  RERUNS  WASTED  PASS-FAIL
no-response / noResponse  Triage Scheduled Tasks  schedule  2 of 22  9.1%       3     46s          2

1 flaky job failed 3 times before passing, wasting 46s of CI time.
```

`no-response` is a scheduled job: on schedule, every run uses the default
branch's latest commit, so a run that failed one day and passed the next
counts as a flake of the same code. The event column keeps such cases apart
from pull request and push flakes.

| Column | Meaning |
|---|---|
| `FLAKY` | commits where the job failed and later passed, out of the commits where it ran |
| `RATE` | that ratio as a percentage |
| `RERUNS` | flaky failures: failed runs of the job that a later pass on the same commit showed were not real |
| `WASTED` | wall-clock time those failures took, not billable minutes |
| `PASS-FAIL` | commits where the job passed and later failed: also nondeterminism, but it wastes no wait for green |

Jobs are ranked by wasted time. The output adapts to where it goes, as `gh`
commands do:

- **Terminal:** the table above, fitted to the terminal width, with sync
  progress on stderr.
- **Piped:** one tab-separated line per flaky job with raw values and no
  header: job, workflow path, event, flaky commits, commits, flake rate,
  flaky reruns, wasted seconds, pass-then-fail commits.
- **`--json`:** the window, counts, and every flaky failure with its run ID,
  job ID, attempt, commit, duration and URL. The job ID is what
  `gh api repos/OWNER/REPO/actions/jobs/JOB_ID/logs` takes.

Rate-limit waits and warnings always go to stderr. Ctrl-C stops a sync;
running the same command again continues where it stopped.

## How it works

A job is flaky when it fails and then passes on the same commit. GitHub
exposes this through re-run attempts and through several runs on the same
`head_sha`, so gh-flaky needs only run and job metadata, not logs.

A job is identified by its workflow file, its name and the triggering event:
a pull request from a fork that fails for lack of secrets and then passes on
`push` is not flaky. Cancelled and skipped jobs are ignored, and GitHub's
dynamic workflows (Dependabot updates, Copilot tasks) are left out, since
each of their runs does a different task.

Runs and jobs are cached in SQLite in your user cache directory
(`~/Library/Caches/gh-flaky` on macOS, `~/.cache/gh-flaky` on Linux,
`%LocalAppData%\gh-flaky` on Windows). Every invocation still lists the
runs in the window, one request per 100 runs, because a re-run does not
change when a run was created; jobs are fetched only for runs that are new,
re-run or still in progress. Deleting the directory clears the cache.

The first sync of a busy repository takes a while, since each run's jobs
cost one request: the 1,847 runs cli/cli created in 14 days took 19
minutes, and the next invocation, served from the cache, took 32 seconds.
gh-flaky keeps 50 requests of your hourly quota in reserve and waits for the
reset rather than use them, so other `gh` commands keep working.

See [docs/design.md](docs/design.md) for the definition of flaky, the edge
cases, the cache and rate-limit strategy, and the tradeoffs behind them.

## License

[MIT](LICENSE)
