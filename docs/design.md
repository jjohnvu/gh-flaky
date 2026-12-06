# Design

This document describes how gh-flaky finds flaky jobs, what it stores, and
why. It is the agreed design: parts not built yet are marked *(planned)*, and
when a decision changes, the change lands in the same pull request as the
code.

## Goal

Answer two questions for a repository over a time window:

1. Which GitHub Actions jobs fail and then pass on the same commit?
2. How much CI time do those failures waste?

Detection uses only workflow run and job metadata from the REST API. It does
not download or parse logs.

## Package layout

```
main.go              signal handling, exit code
internal/cli         flags, repository resolution, wiring
internal/ghapi       REST endpoints, pagination, rate limiting, API types
internal/store       SQLite cache
internal/ingest      list runs, compare with cache, fetch changed jobs, save
internal/flaky       detection: executions in, report out, no I/O
internal/render      table and JSON output
internal/*/testdata  recorded API fixtures, next to the tests that use them
```

Dependencies point one way: `cli` uses everything, `ingest` uses `ghapi` and
`store`, and `flaky` depends on nothing in this module. Keeping detection free
of I/O means the core logic is tested with plain values and no fakes.

## How the API exposes re-runs

| Endpoint | Used for |
|---|---|
| `GET /repos/{o}/{r}/actions/runs?created=...` | all runs in the window, 100 per page |
| `GET /repos/{o}/{r}/actions/workflows/{id}/runs` | the same, for `--workflow` |
| `GET /repos/{o}/{r}/actions/runs/{id}/jobs?filter=all` | jobs from every attempt of a run |

Facts the design depends on, checked against live data:

- The run list shows only the **latest attempt** of each run. Earlier
  attempts are visible only through the jobs endpoint with `filter=all`,
  where each job carries its `run_attempt`.
- When the run list is filtered by `created`, it returns **at most 1,000
  runs** per query, and its `total_count` **stops at 2,500**: a 30-day
  window of nodejs/node reports exactly 2,500. The client therefore lists by
  time. It pages through a query, then queries again for the runs created at
  or before the oldest one it has seen, until a query returns everything
  left. Re-reading that boundary second costs at most one extra page per
  query. Runs created during the listing push older runs down a page, and
  the next query picks those up. If more than 1,000 runs share one second,
  the newest 1,000 are kept and a warning names the second.
- The page after the 1,000th run is linked but comes back empty with a
  `total_count` of 0, so the count used is the largest any page reported.
  On 2026-12-03 a temporary live test, not committed, listed the 3,242 runs
  nodejs/node created from 2026-11-30T12:00Z to 2026-12-03T12:00Z in 36
  requests: 33 pages of runs and one empty page per capped query.
- Progress through a listing is the share of the window covered so far,
  since runs arrive newest first; the capped count cannot measure it.
- Deleting a run while the client pages past it shifts later pages and can
  skip one run. GitHub's retention deletes the oldest runs, which are on the
  last pages, so this takes a manual deletion during a sync. A drop in the
  run count between pages marks the listing incomplete; see "Deleted runs".
- `run_started_at` on a run is when its **latest** attempt started, not the
  first. Timing comes from jobs instead.
- Workflow names are not unique: nodejs/node has two workflows named "Cross
  build Perfetto tools". `--workflow` matches the path, the file name, the
  name or the ID, in that order, then the file name and the name ignoring
  case, so `CI.YML` finds `ci.yml` and `ci` finds "CI". It asks for the
  file name when a name matches more than one, and for the path when a file
  name does.
- "Re-run failed jobs" **copies** the jobs that already passed into the new
  attempt. A copy has a new job ID but the same name, conclusion,
  `started_at` and `completed_at` as the original. Copies are removed before
  analysis, or passes and durations would be counted twice. Only an
  execution from a *different* attempt of the same run can be a copy, so two
  jobs that share a name within one attempt are never merged.
- `run_attempt > 1` does not always mean a re-run happened. A pull request
  from a fork can have an attempt 1 that ended in `action_required` with no
  jobs at all.

## Definition of flaky

**Execution.** One job run: a job name, in a workflow, on a commit, in one
attempt of one run.

**Key.** Executions are grouped by `(workflow, job name, event)`. Matrix
variants such as `test (ubuntu, 1.22)` have distinct names and are tracked
separately. A matrix job with a static `name:` gives every leg the same
name; those legs share a key, which is why a pass only cures a failure from
another attempt (below). The event is part of the key on purpose: a pull
request from a fork that fails for lack of secrets and then passes on
`push` is not flaky.
Missing a few flakes is better than reporting false ones.

**Group.** All executions of one key on one `head_sha`, across attempts and
across runs, ordered by when each execution started. Ordering by run
creation would be wrong across runs: a re-run of an older run can start
after a newer run has already passed. Executions without a start time fall
back to their run's creation time.

**Outcomes.**

| Conclusion | Treated as |
|---|---|
| `success` | pass |
| `failure`, `timed_out` | fail |
| `cancelled` | ignored: manual cancels, concurrency groups, fail-fast siblings |
| `skipped`, `neutral` | ignored: the job did not run its steps |
| `action_required`, `startup_failure`, `stale` | ignored: configuration or approval, not job behavior |
| not completed | ignored, and the run is not cached as final |

**Flaky failure.** A failed execution followed later in its group by a
pass that retried it:

- **A re-run of the same run, for any event.** A re-run replays the run's
  input: the same commit, pull request merge, comment or dispatch inputs.
- **Another run, only for `push` and `merge_group`.** Only there is the
  commit exactly what ran. A `pull_request` run tests a merge with the base
  branch, which moves between runs. `issue_comment`, `issues`, `schedule`,
  `workflow_dispatch`, `workflow_run` and similar events run on the default
  branch's head with a different comment, issue, input or upstream run each
  time: a triage job that fails on one issue and passes on the next is not
  flaky, though both runs share a commit. GitHub's dynamic workflows
  (Dependabot updates, Copilot tasks, event `dynamic`) do a different task in
  each run for the same reason.

A failure and a pass within the same attempt are two jobs that ran side by
side, not a retry, so they are not a flake. The cost of this rule is missing
flakes that someone cured by pushing again, or by closing and reopening a
pull request, instead of re-running. An earlier version cured across runs
for every event; a live run against cli/cli then reported its scheduled
issue triage and Dependabot updates as flaky.

**Pass then fail.** A pass followed later by a failure that it would have
cured, had the order been reversed, is also nondeterminism, but it wastes
no time waiting for green. It is reported as its own count and does not
change the flake rate.

## Metrics per job

| Metric | Definition |
|---|---|
| flake rate | commits with at least one flaky failure / commits where the job passed or failed |
| flaky reruns | number of flaky failures |
| wasted time | sum of `completed_at - started_at` over flaky failures |
| pass then fail | commits where a pass was later followed by a failure |

Wasted time is wall-clock job duration. It is not billable minutes: GitHub
rounds each job up to the minute, applies multipliers for macOS and Windows
runners, and does not bill queue time. Billable time needs one extra request
per run and is left out of v1.

## Report

The report covers flaky jobs only, ranked by wasted time, then by flaky
failures. A job is keyed by its workflow's file path, not its name: names
are not unique within a repository, and a renamed workflow keeps its path.
The table shows the workflow's name, or its path when two flaky jobs'
workflows share a name, or when the workflow was renamed within the window
and its runs disagree on the name.

| Output | When | Shape |
|---|---|---|
| table | stdout is a terminal | title, one row per job fitted to the terminal width, and a summary line |
| rows | stdout is piped | tab-separated raw values, no header, as `gh` does: job, workflow path, event, flaky commits, commits, flake rate, flaky reruns, wasted seconds, pass-then-fail commits |
| JSON | `--json` | the window, run and job counts, and each flaky job with every flaky failure's run ID, job ID, attempt, commit, duration and URL |

JSON field names are an interface: fields may be added, not renamed or
removed. The job ID in each failure is what GitHub's job logs endpoint
takes, which is where log summaries would start.

The table is drawn here rather than with go-gh's `tableprinter`, which does
the same job but would add 14 modules (lipgloss, its terminal libraries and
reflow among them). Widths are measured in terminal columns with
`rivo/uniseg`, which go-gh's terminal package already compiles in, so a
Chinese job name or an emoji does not push the columns out of line. A cell
too wide for the terminal is cut between graphemes; job names are cut in
the middle, since matrix legs such as `test (ubuntu, shard 1 of 4)` and
`test (ubuntu, shard 2 of 4)` differ at the end.

Job and workflow names come from workflow files that anyone can propose in
a pull request, so every cell, and every piped field, has its control
characters and bidirectional overrides replaced with spaces. Otherwise a
carriage return in a job name could overwrite its own row with made-up
values, and a newline could add a row. go-gh already turns escape
sequences in API responses into `^[`.

The flake rate shows `<0.1%` or `>99.9%` rather than rounding to `0.0%` or
`100.0%` when it is neither. Piped rows and JSON print it in full.

The exit code is 0 whether or not flaky jobs are found: finding flakes is
the report working, not failing. A CI gate can test the JSON instead.

An interrupted run (Ctrl-C) stops at once and says how many runs it saved;
running the same command again continues from there. A second Ctrl-C ends
the process immediately. If removing runs older than 400 days from the
cache fails, the report is still printed, after a warning: the cache is
only larger than it needs to be.

## Cache

Runs and jobs are cached in SQLite at `os.UserCacheDir()/gh-flaky/cache.db`
(`internal/store`). The cache holds branch and job names from private
repositories, so a new directory is created readable only by the user and
the database file only by the user; SQLite gives its `-wal` and `-shm` files
the database file's permissions.

```
runs(host, repo, run_id, workflow_id, workflow_name, workflow_path, event,
     head_sha, head_branch, run_attempt, status, conclusion,
     created_at, updated_at, html_url)        primary key (host, run_id)
jobs(host, job_id, run_id, run_attempt, name, conclusion,
     started_at, completed_at, html_url)      primary key (host, job_id)
```

- Run and job IDs are unique per host, not across hosts, so the host is
  part of each key. Jobs are found through their run and carry no
  repository of their own.
- Hosts and repository names are stored in lower case, as GitHub compares
  them, so `--repo Owner/Repo` and `owner/repo` share a cache. A renamed
  repository is fetched again under its new name, and each run moves to it
  as it is saved.
- Times are Unix seconds, GitHub's precision, and NULL when GitHub reports
  none, such as a job that never started.
- The schema version is SQLite's `user_version`. If it differs from the
  binary's, the `runs` and `jobs` tables are dropped and rebuilt inside the
  same transaction that checked it, so two processes opening an old cache
  rebuild it once. The cache holds nothing that cannot be fetched again.
- Several gh-flaky processes can share the file. It uses write-ahead
  logging, so one reads while another writes, and statements wait up to 5
  seconds for each other instead of failing. Write transactions take the
  write lock when they begin, so two writers cannot deadlock. Switching a
  new file to write-ahead logging needs the file to itself, and SQLite
  reports that conflict at once instead of waiting, so the switch is made
  once per file and retried for up to 5 seconds.
- Reading a window streams runs one at a time, each with its jobs, from a
  single query. Memory does not grow with the window, and the query sees
  one snapshot: a sync saving at the same time never mixes one version of
  a run with another's jobs.
- Looking up a page of runs uses the primary key. Without statistics,
  SQLite would pick the `(host, repo, created_at)` index for a long `IN`
  list and read every cached run of the repository; the query rules that
  index out, and a test checks the plan.
- GitHub keeps runs for at most 400 days, so `Store.Expire` deletes runs
  created before a cutoff in every repository, and the CLI calls it with
  400 days after every sync. Without it, runs that fall out of every window
  would stay for good. SQLite reuses the freed space; the file does not
  shrink.

**Invalidation** (`internal/ingest`). A re-run does not change a run's
`created_at`, so fetching only runs newer than the last sync would miss
re-runs of older runs. Each invocation lists every run in the window, which
costs one request per 100 runs, and compares each with the cache:

- not cached: fetch its jobs
- `run_attempt` or `updated_at` changed, or either the listed or the cached
  run has not completed: fetch its jobs and replace the cached ones
- a cached job had not completed, even though the run had: fetch again,
  since its outcome is not known yet
- otherwise: complete and unchanged, no request

The run list is delivered a page at a time, so ingest compares and saves
runs as they arrive and reports how much of the window is covered. Each run
is saved with its jobs in one transaction as soon as they are fetched, so an
interrupted sync resumes where it stopped and never leaves a run with only
some of its jobs. `--refresh` fetches the jobs of every run.

**Deleted runs.** After a listing completes, cached runs in its window, and
in its workflow when `--workflow` is given, that GitHub no longer lists are
removed. A listing that fails partway removes nothing, since the missing
runs may be on pages not yet read.

A jobs request that returns `404` removes nothing by itself. GitHub answers
`404` both for a run deleted after it was listed and for a repository the
token can no longer see. The run is counted as missing and left out of the
listing, so a listing that completes removes it. When access was lost, the
listing fails or every run's jobs return `404`, and both leave the cache as
it was.

Other listings remove nothing either, because a run's absence from them
proves nothing:

- When more than 1,000 runs share one second, GitHub returns only the
  newest 1,000 of them. The listing warns and reports itself incomplete.
- When a query's run count drops between pages. A run deleted on a page
  already read shifts a later run onto that page, so it is never returned.
  The count stops at 2,500, so in a busier window this goes unseen; then
  that run is removed, and the next sync fetches it again.
- When a query after the first answers with nothing, though it covers a
  second an earlier query returned runs from.
- When the sync confirms no run at all: GitHub lists none for a window the
  cache holds runs in, or every listed run's jobs return `404`, as they do
  once access is lost. A wrong empty answer would otherwise empty the
  window.

In each case nothing in the window is removed, not only the runs that may
have been missed, and gh-flaky warns that it kept cached runs GitHub did not
return. A second with more than 1,000 runs therefore stops removal in every
window that includes it, for as long as `--days` reaches back to it; such a
second has not been seen in practice, and tracking the seconds a listing
missed would widen `ghapi`'s interface for it.

The cost is that deleted runs can stay: a window whose runs were all deleted
keeps them until a later listing of it confirms a run. Until then they stay
in the report while they are in its window, and in the cache until they
pass the 400-day limit. Removing runs that still exist would be worse: the
report would silently lose their failures until a sync fetched them again.

Conditional requests with ETags would not help the listing as designed. A
`304` is free, but the run list query names its window to the second, so the
URL changes on every invocation and a stored ETag never matches. They would
need stable URLs, such as a window rounded to the day and filtered locally,
and a wider request interface than `ghapi` has: it cannot send
`If-None-Match`, and go-gh reports a `304` as an error. They are left out.

## Rate limits

The REST API allows 5,000 requests per hour for a user token. A first sync of
a repository with 50 runs a day over 30 days costs about 15 list requests
and 1,500 job requests.

- Requests are made one at a time, as GitHub recommends for a single token.
- Every response's `X-RateLimit-Remaining` and `X-RateLimit-Reset` headers
  are read. Once 50 or fewer requests remain, gh-flaky waits for the reset,
  so other `gh` commands keep working.
- Waits are measured on GitHub's clock: the reset time is taken relative to
  the response's `Date` header, so a local clock that is off does not cut a
  wait short or stretch it.
- No wait is longer than an hour, GitHub's rate-limit window, plus a second
  of margin. A reset time, `Date` header or `Retry-After` that would mean
  more is capped.
- `429` or `403` with `Retry-After`: wait that many seconds, at least one,
  and retry. GitHub sends seconds, but HTTP allows a date too; a date is
  measured from the `Date` header, like the reset time.
- `403` or `429` with `X-RateLimit-Remaining: 0`: wait for the reset and
  retry. If the response has no reset time, an earlier one is not trusted;
  the client backs off as below.
- `429`, or a `403` about a secondary rate limit (older Enterprise Server
  releases call it "abuse detection"), with no hint: wait one minute,
  doubling up to 15 minutes, as GitHub's guidance asks.
- `500`, `502`, `503`, `504`, a dropped connection or a response cut off
  mid-body: retry after one second, doubling up to 30. Each request times
  out after a minute, so a stalled connection is retried too.
- A jobs page that still fails with a `5xx` after its retries is retried at
  a smaller page size. GitHub can fail one page of a large run every time
  at 100 jobs per page and serve the same jobs in smaller pages: page 2 of
  containerd run 47182269907, which has 176 jobs, returned `502` on every
  try in December 2026, while pages of 50 and 30 all worked. `ListJobs`
  then lists the run again from page 1 at 50 jobs per page, and then at
  25, since offsets change with the page size. Each listing starts afresh,
  so jobs come from one consistent listing, and drops jobs repeated across
  its own pages. Every page keeps the usual retries, and the fallback adds
  no wait of its own. If every size fails, the error from the smallest is
  returned, so an outage costs three times the requests before the sync
  stops. Other errors, such as a `404` or `403`, are returned at once.
- The run list has no such fallback. A run in it has a fixed shape with no
  nested list (`exclude_pull_requests` drops the pull requests), so a page
  of 100 runs weighs about the same in any repository. A job carries its
  `steps`, so a page of jobs grows with the workflow, which is what made
  containerd's page fail. The run list of nodejs/node and containerd pages
  fine at 100. If a run page ever fails this way, the same fallback could
  apply per query, since runs already passed to the caller are dropped by
  ID.
- Errors that retrying cannot fix fail at once: a malformed URL, a
  certificate error, a redirect loop, and a complete response of the wrong
  shape. So does any other `403`, which is a permission problem. A request
  is retried at most 5 times.
- Errors callers act on are tagged: `errors.Is(err, ghapi.ErrNotFound)` for
  a `404`, such as a run deleted during a sync, and `ghapi.ErrForbidden` for
  a permission `403`.
- A `next` link that points back to a page already fetched is an error, not
  an endless loop.
- Progress goes to stderr, as one line redrawn in place, only when stderr
  is a terminal. It is cut to the terminal's width less one column, since a
  line that wraps cannot be redrawn with a carriage return, and it is
  redrawn and cleared with carriage returns and spaces rather than escape
  sequences, which a Windows console shows as text unless they are enabled.
  Waits and warnings go to stderr always, each on its own line: an hour's
  wait with no output would look like a hang in a CI log too.

## Dependencies

| Module | Why |
|---|---|
| `github.com/cli/go-gh/v2` | authentication, host resolution, repository detection and terminal detection that match `gh` itself |
| `github.com/rivo/uniseg`, `golang.org/x/term` | terminal column widths and stderr's width. Both were already compiled in through go-gh, so using them directly adds no code to the binary. |
| `modernc.org/sqlite` | SQLite without cgo; releases are built with `CGO_ENABLED=0` for every platform. It is SQLite translated to Go, so it is slower than the C library, which does not matter at a few thousand rows per sync, and it adds about 5 MB to a release binary (2.8 MB to 8.0 MB, built with `-trimpath -ldflags="-s -w"` as `gh-extension-precompile` does). |

Flag parsing uses the standard `flag` package: there is one command, so a
command framework would add weight without adding structure. Tests use the
standard `testing` package.

## Testing

- `flaky`: table-driven tests over hand-built executions, one case per edge
  case above.
- `ghapi`: requests go through go-gh's real REST client, so authentication
  and error handling are as in production, to an `httptest` server. It
  serves responses recorded from nodejs/node and trimmed to the fields
  gh-flaky reads (`internal/ghapi/testdata/record.sh` re-records them), and
  simulated responses for pagination, the 1,000-run cap, rate limits and a
  jobs page that only fails at 100 per page. A
  fake clock records every wait instead of sleeping. Each test points
  `GH_CONFIG_DIR` at an empty directory, so the developer's gh config
  cannot change the results.
- `store`: a real SQLite database in a temporary directory, including a
  file left by another schema version and a file that is not a database.
  Two stores on one file save and load at the same time, and every load
  must see one version of a run whole; eight goroutines create a new file
  at once. A trigger makes a save fail on its last job, to check it rolls
  back. Another test checks the query plan of the run lookup.
- `ingest`: ingest declares its own small interface for the two `ghapi`
  calls it makes, so its tests use a fake that pages runs and counts jobs
  requests, with a real cache. A second sync with no changes makes no jobs
  requests; a sync that fails partway resumes with the runs it had not
  saved; listings that fail, are incomplete or confirm no run remove
  nothing.
- `render`: golden files for the terminal table, a narrow terminal, the
  piped rows and JSON (`go test ./internal/render -update` rewrites them),
  and tests for wide characters, control characters in names, the rate at
  its extremes and workflow labels that would clash.
- `cli`: end-to-end runs of the command against a fake GitHub API holding
  a month of a small repository, with a real cache in a temporary
  directory: golden table and JSON output (`go test ./internal/cli
  -update`), a second run that makes no jobs requests, `--refresh`,
  `--workflow`, `--days`, an Enterprise Server host, Ctrl-C during the sync
  and before it, access errors, expiry and a failed expiry. Progress tests
  replay stderr through a small model of a terminal, which applies carriage
  returns, and check what is left on screen: the final summary, with no
  progress line, wait or warning run together.

No test touches the network. `record.sh`, which re-records the fixtures, is
run by hand.

## Extending

`flaky` works on executions with an opaque key, not on GitHub jobs. That
keeps the planned extensions small:

- **Test-level flakiness.** Parse JUnit artifacts into executions keyed by
  test name, and reuse the same detection.
- **Organization scans.** Cache rows are scoped by host and repository. The
  API client holds one repository and its own view of the rate limit,
  though, so a scan first needs a client per host that shares the quota
  across repositories.
- **Failure summaries.** Each flaky failure in the report carries its job
  ID, which is what `GET /actions/jobs/{job_id}/logs` takes, so fetching and
  summarizing logs can start from the report as it is.
