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
  last pages, so this takes a manual deletion during a sync.
- `run_started_at` on a run is when its **latest** attempt started, not the
  first. Timing comes from jobs instead.
- Workflow names are not unique: nodejs/node has two workflows named "Cross
  build Perfetto tools". `--workflow` matches the name, the path or the file
  name, and asks for the file name when a name matches more than one.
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
another attempt (below). The event is part of the key on purpose: a pull request from a
fork that fails for lack of secrets and then passes on `push` is not flaky.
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
passing one from a different attempt. A failure and a pass within the same
attempt are two jobs that ran side by side, not a retry, so they are not a
flake.

**Pass then fail.** A pass followed later by a failure from a different
attempt on the same commit is also nondeterminism, but it wastes no time waiting for green. It is reported
as its own count and does not change the flake rate.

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

## Cache *(planned)*

Runs and jobs are cached in SQLite at `os.UserCacheDir()/gh-flaky/cache.db`.

```
runs(host, repo, run_id PK, workflow_id, workflow_name, workflow_path, event,
     head_sha, head_branch, run_attempt, status, conclusion,
     created_at, updated_at, html_url)
jobs(host, repo, job_id PK, run_id, run_attempt, name, conclusion,
     started_at, completed_at, html_url)
meta(schema_version)
```

If the stored schema version differs from the binary's, the cache is dropped
and rebuilt. It holds nothing that cannot be fetched again.

**Invalidation.** A re-run does not change a run's `created_at`, so fetching
only runs newer than the last sync would miss re-runs of older runs. Each
invocation lists every run in the window, which costs one request per 100
runs, and compares each with the cache:

- not cached: fetch its jobs
- `run_attempt`, `updated_at` or a non-`completed` status changed: replace its jobs
- otherwise: complete and unchanged, no request

The run list is delivered a page at a time, so ingest compares and saves
runs as they arrive and shows how much of the window is covered. Each run
is saved as soon as its jobs are fetched, so an interrupted sync resumes
where it stopped. `--refresh` ignores the cache.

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
  and retry.
- `403` or `429` with `X-RateLimit-Remaining: 0`: wait for the reset and
  retry. If the response has no reset time, an earlier one is not trusted;
  the client backs off as below.
- `429`, or a `403` about a secondary rate limit (older Enterprise Server
  releases call it "abuse detection"), with no hint: wait one minute,
  doubling up to 15 minutes, as GitHub's guidance asks.
- `500`, `502`, `503`, `504`, a dropped connection or a response cut off
  mid-body: retry after one second, doubling up to 30. Each request times
  out after a minute, so a stalled connection is retried too.
- Errors that retrying cannot fix fail at once: a malformed URL, a
  certificate error, a redirect loop, and a complete response of the wrong
  shape. So does any other `403`, which is a permission problem. A request
  is retried at most 5 times.
- Errors callers act on are tagged: `errors.Is(err, ghapi.ErrNotFound)` for
  a `404`, such as a run deleted during a sync, and `ghapi.ErrForbidden` for
  a permission `403`.
- A `next` link that points back to a page already fetched is an error, not
  an endless loop.
- Waits and progress go to stderr, only when stderr is a terminal
  *(planned: ghapi reports them through callbacks)*.

## Dependencies

| Module | Why |
|---|---|
| `github.com/cli/go-gh/v2` | authentication, host resolution, repository detection and table output that match `gh` itself |
| `modernc.org/sqlite` *(planned)* | SQLite without cgo; releases are built with `CGO_ENABLED=0` for every platform. It adds a few MB to the binary. |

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
  simulated responses for pagination, the 1,000-run cap and rate limits. A
  fake clock records every wait instead of sleeping. Each test points
  `GH_CONFIG_DIR` at an empty directory, so the developer's gh config
  cannot change the results.
- `store` *(planned)*: a real SQLite database in a temporary directory.
- `ingest` *(planned)*: ingest declares its own small interface for the two
  `ghapi` calls it makes, so its tests use a fake and count calls instead of
  serving HTTP. A second sync with no changes makes no job requests.
- `render` *(planned)*: golden files for table and JSON output.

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
