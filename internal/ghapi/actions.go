package ghapi

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

// Run is a workflow run as the run list reports it: the state of its latest
// attempt. Earlier attempts are visible only through their jobs.
type Run struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	WorkflowID int64  `json:"workflow_id"`
	Path       string `json:"path"`
	Event      string `json:"event"`
	HeadSHA    string `json:"head_sha"`
	HeadBranch string `json:"head_branch"`
	RunAttempt int    `json:"run_attempt"`
	Status     string `json:"status"`
	// Conclusion is empty while the run has not completed.
	Conclusion string    `json:"conclusion"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	// RunStartedAt is when the latest attempt started.
	RunStartedAt time.Time `json:"run_started_at"`
	HTMLURL      string    `json:"html_url"`
}

// Job is one job of one attempt of a run.
type Job struct {
	ID         int64  `json:"id"`
	RunID      int64  `json:"run_id"`
	RunAttempt int    `json:"run_attempt"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	// Conclusion is empty while the job has not completed.
	Conclusion string `json:"conclusion"`
	// StartedAt and CompletedAt are zero when GitHub reports them as null.
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
	HeadSHA     string    `json:"head_sha"`
	HTMLURL     string    `json:"html_url"`
}

// Workflow is a workflow defined in the repository.
type Workflow struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Path  string `json:"path"`
	State string `json:"state"`
}

// maxRunsPerQuery is how many runs the run list returns for one filtered
// query, however many pages are requested.
const maxRunsPerQuery = 1000

// RunsQuery selects workflow runs by creation time.
type RunsQuery struct {
	// WorkflowID limits the runs to one workflow when non-zero.
	WorkflowID int64
	// Since and Until bound the creation time, both inclusive, at
	// one-second precision.
	Since, Until time.Time
}

// ListRuns returns every run created in the query's window, newest first.
//
// GitHub returns at most 1,000 runs for a query filtered by creation time.
// When a window holds more, it is split in half until each part fits, which
// costs one extra request per split.
func (c *Client) ListRuns(ctx context.Context, q RunsQuery) ([]Run, error) {
	since, until := q.Since.UTC().Truncate(time.Second), q.Until.UTC().Truncate(time.Second)
	if until.Before(since) {
		return nil, fmt.Errorf("invalid window: %s is before %s", until, since)
	}
	base := c.repoPath("actions/runs")
	if q.WorkflowID != 0 {
		base = c.repoPath(fmt.Sprintf("actions/workflows/%d/runs", q.WorkflowID))
	}

	runs, err := c.listRunsIn(ctx, base, since, until)
	if err != nil {
		return nil, err
	}
	// Split windows do not overlap, but a run can still appear twice if it
	// moves between pages while they are fetched.
	slices.SortFunc(runs, func(a, b Run) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	return slices.CompactFunc(runs, func(a, b Run) bool { return a.ID == b.ID }), nil
}

func (c *Client) listRunsIn(ctx context.Context, base string, since, until time.Time) ([]Run, error) {
	params := url.Values{}
	params.Set("per_page", "100")
	params.Set("created", since.Format(time.RFC3339)+".."+until.Format(time.RFC3339))

	type page struct {
		TotalCount   int   `json:"total_count"`
		WorkflowRuns []Run `json:"workflow_runs"`
	}
	var (
		runs   []Run
		split  bool
		warned bool
	)
	err := getPages(ctx, c, base+"?"+params.Encode(), func(p page) bool {
		if p.TotalCount > maxRunsPerQuery {
			if until.After(since) {
				split = true
				return false
			}
			// A window of one second cannot be split; keep what GitHub returns.
			if !warned {
				warned = true
				c.notify(fmt.Sprintf("%d runs were created at %s; only the first %d can be listed",
					p.TotalCount, since.Format(time.RFC3339), maxRunsPerQuery))
			}
		}
		runs = append(runs, p.WorkflowRuns...)
		return true
	})
	if err != nil {
		return nil, err
	}
	if !split {
		return runs, nil
	}

	mid := since.Add(until.Sub(since) / 2).Truncate(time.Second)
	older, err := c.listRunsIn(ctx, base, since, mid)
	if err != nil {
		return nil, err
	}
	newer, err := c.listRunsIn(ctx, base, mid.Add(time.Second), until)
	if err != nil {
		return nil, err
	}
	return append(newer, older...), nil
}

// ListJobs returns the jobs of every attempt of a run.
func (c *Client) ListJobs(ctx context.Context, runID int64) ([]Job, error) {
	type page struct {
		Jobs []Job `json:"jobs"`
	}
	var jobs []Job
	err := getPages(ctx, c, c.repoPath(fmt.Sprintf("actions/runs/%d/jobs?filter=all&per_page=100", runID)),
		func(p page) bool {
			jobs = append(jobs, p.Jobs...)
			return true
		})
	if err != nil {
		return nil, err
	}
	return jobs, nil
}

// FindWorkflow returns the workflow whose name, path or file name is
// nameOrFile, such as "CI", ".github/workflows/ci.yml" or "ci.yml". It is an
// error if none or several match.
func (c *Client) FindWorkflow(ctx context.Context, nameOrFile string) (Workflow, error) {
	type page struct {
		Workflows []Workflow `json:"workflows"`
	}
	var all []Workflow
	err := getPages(ctx, c, c.repoPath("actions/workflows?per_page=100"), func(p page) bool {
		all = append(all, p.Workflows...)
		return true
	})
	if err != nil {
		return Workflow{}, err
	}

	var matches []Workflow
	for _, w := range all {
		if w.Name == nameOrFile || (w.Path != "" && (w.Path == nameOrFile || path.Base(w.Path) == nameOrFile)) {
			matches = append(matches, w)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		names := make([]string, 0, len(all))
		for _, w := range all {
			names = append(names, w.Name)
		}
		slices.Sort(names)
		return Workflow{}, fmt.Errorf("no workflow named %q in %s/%s; workflows: %s",
			nameOrFile, c.repo.Owner, c.repo.Name, strings.Join(slices.Compact(names), ", "))
	default:
		paths := make([]string, 0, len(matches))
		for _, w := range matches {
			paths = append(paths, w.Path)
		}
		return Workflow{}, fmt.Errorf("%q matches %d workflows (%s); use the file name instead",
			nameOrFile, len(matches), strings.Join(paths, ", "))
	}
}
