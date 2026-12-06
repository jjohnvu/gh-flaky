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
| `--workflow` | all | only analyze this workflow, by name, path, file name or ID; a name or file name that matches no workflow exactly is matched ignoring case (use the file name if two workflows share a name) |
| `--json` | off | print the report as JSON |
| `--refresh` | off | ignore the local cache and fetch everything again |

## Output

A real run against [nats-io/nats-server](https://github.com/nats-io/nats-server)
on 2026-12-05, in a 120-column terminal:

```console
$ gh flaky --repo nats-io/nats-server --days 14
Flaky jobs in nats-io/nats-server, 2026-11-22 to 2026-12-06 (1,055 runs)

JOB                          WORKFLOW             EVENT            FLAKY   RATE  RERUNS  WASTED  PASS-FAIL
Test Remaining Server Tests  NATS Server Tests    pull_request   7 of 67  10.4%       8  40m23s          0
Test Remaining Server Tests  NATS Server Tests    push          6 of 108   5.6%       6  27m44s          0
Test JetStream Cluster 4     NATS Server Tests    pull_request   3 of 64   4.7%       3  26m23s          0
Test JetStream Cluster 4     NATS Server Tests    push          2 of 106   1.9%       2  20m19s          0
Test JetStream Cluster 3     NATS Server Tests    push          4 of 107   3.7%       4  17m50s          0
Test No-Race 2               NATS Server Tests    pull_request   4 of 68   5.9%       4  17m42s          0
Test JetStream Cluster 2     NATS Server Tests    pull_request   3 of 66   4.5%       4  16m23s          0
Test Raft                    NATS Server Tests    push          2 of 108   1.9%       2  10m01s          0
Test No-Race 2               NATS Server Tests    push          2 of 111   1.8%       2   9m12s          0
Test JetStream Cluster 1     NATS Server Tests    push          2 of 108   1.9%       2   9m01s          0
Test MQTT                    NATS Server Tests    push          3 of 112   2.7%       3   8m25s          1
Test JetStream               NATS Server Tests    push          1 of 106   0.9%       2   8m15s          0
Test JetStream Cluster 1     NATS Server Tests    pull_request   2 of 67   3.0%       2   7m43s          0
Test JWT                     NATS Server Tests    push          3 of 112   2.7%       3   7m18s          0
Test Other Packages          NATS Server Tests    pull_request   2 of 68   2.9%       2   5m52s          0
Test Other Packages          NATS Server Tests    push          1 of 108   0.9%       1   4m45s          0
Test JetStream Cluster 2     NATS Server Tests    push          1 of 108   0.9%       1   4m31s          0
Test JetStream Consumers     NATS Server Tests    push          1 of 112   0.9%       1   4m15s          0
Test Stores                  NATS Server Tests    push          1 of 106   0.9%       1   4m07s          0
Test Stores                  NATS Server Tests    pull_request   1 of 67   1.5%       1   3m58s          0
Test JetStream Supercluster  NATS Server Tests    push          2 of 108   1.9%       2   3m49s          0
test                         MQTT External Tests  pull_request   1 of 72   1.4%       1   2m10s          0
Test JetStream Cluster 3     NATS Server Tests    pull_request   1 of 66   1.5%       1   1m53s          0
Test JetStream               NATS Server Tests    pull_request   1 of 66   1.5%       1   1m26s          0
Test JetStream Supercluster  NATS Server Tests    pull_request   1 of 67   1.5%       1     55s          0

25 flaky jobs failed 60 times before passing, wasting 4h24m of CI time.
```

The same job appears once per event: a job that is flaky on pull requests
and on pushes is two rows, since a pull request run tests a merge with the
base branch and may lack the secrets a push has.
On a narrower terminal the workflow column is cut first, then the job
name, in the middle, so that names that differ at the end stay apart.

| Column | Meaning |
|---|---|
| `FLAKY` | commits where the job failed and a retry passed, out of the commits where it passed or failed |
| `RATE` | that ratio as a percentage; a lower bound, since a flaky failure nobody retried looks like a real one, and noisy for a job that ran on few commits |
| `RERUNS` | flaky failures: failed attempts of the job that a later pass showed were not real |
| `WASTED` | runner time those failed attempts took, wall clock, not billable minutes |
| `PASS-FAIL` | commits where the job passed and a retry then failed: also nondeterminism, but it wastes no wait for green |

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

The exit code is 0 whether or not flaky jobs are found. To fail a CI step
when there are any, test the JSON:

```sh
gh flaky --days 7 --json | jq -e '.flaky_jobs == []'
```

## How it works

A job is flaky when it fails and then passes on the same commit. GitHub
exposes this through re-run attempts and through several runs on the same
`head_sha`, so gh-flaky needs only run and job metadata, not logs.

A job is identified by its workflow file, its name and the triggering event:
a pull request from a fork that fails for lack of secrets and then passes on
`push` is not flaky. Cancelled and skipped jobs are ignored.

What counts as a retry depends on the event. A re-run of the same run
replays its input, so a pass there always cures the failure. A separate run
on the same commit counts only for `push` and `merge_group`, where the
commit is exactly what ran: a pull request run tests a merge with a base
branch that moves, and comment, schedule, dispatch and Dependabot runs each
work on a different input. gh-flaky would rather miss a flake than report a
false one.

Runs and jobs are cached in SQLite in your user cache directory
(`~/Library/Caches/gh-flaky` on macOS, `~/.cache/gh-flaky` on Linux,
`%LocalAppData%\gh-flaky` on Windows). Every invocation still lists the
runs in the window, one request per 100 runs, because a re-run does not
change when a run was created; jobs are fetched only for runs that are new,
re-run or still in progress. Deleting the directory clears the cache.

The first sync of a busy repository takes a while, since each run's jobs
cost one request: the 2,067 runs cli/cli created in 14 days took 19
minutes, and the next invocation, served from the cache, took 36 seconds.
gh-flaky keeps 50 requests of your hourly quota in reserve and waits for the
reset rather than use them, so other `gh` commands keep working. A very busy
repository can need more than an hour's quota: nodejs/node creates about
32,000 runs a month, six and a half hours of requests at 5,000 an hour. Start
with `--days 7` or one `--workflow`, and widen the window later; runs
already cached are not fetched again.

See [docs/design.md](docs/design.md) for the definition of flaky, the edge
cases, the cache and rate-limit strategy, and the tradeoffs behind them.

## License

[MIT](LICENSE)
