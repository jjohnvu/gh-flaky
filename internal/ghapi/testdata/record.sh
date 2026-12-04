#!/bin/sh
# Records the API fixtures used by the ghapi tests from public nodejs/node
# data, trimmed to the fields gh-flaky reads. Run it from any directory:
#
#   internal/ghapi/testdata/record.sh
#
# The window holds a run that was re-run with "Re-run failed jobs", plus
# cancelled and action_required runs. Re-recording replaces the files, so
# update the expectations in actions_test.go along with them.
set -eu
cd "$(dirname "$0")"

repo=nodejs/node
workflow=195165314 # test-shared.yml
window=2026-12-03T16:00:00Z..2026-12-03T16:30:00Z
rerun=47149039495

gh api "repos/$repo/actions/workflows/$workflow/runs?created=$window&per_page=100" --jq '{
  total_count,
  workflow_runs: [.workflow_runs[] | {id, name, workflow_id, path, event, head_sha,
    head_branch, run_attempt, status, conclusion, created_at, updated_at,
    run_started_at, html_url}]
}' > runs.json

gh api "repos/$repo/actions/runs/$rerun/jobs?filter=all&per_page=100" --jq '{
  total_count,
  jobs: [.jobs[] | {id, run_id, run_attempt, name, status, conclusion,
    started_at, completed_at, head_sha, html_url}]
}' > jobs.json

gh api "repos/$repo/actions/workflows?per_page=100" --jq '{
  total_count,
  workflows: [.workflows[] | {id, name, path, state}]
}' > workflows.json
