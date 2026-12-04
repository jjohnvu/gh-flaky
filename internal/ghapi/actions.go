package ghapi

import (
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

// RunsQuery selects workflow runs by creation time.
type RunsQuery struct {
	// WorkflowID limits the runs to one workflow when non-zero.
	WorkflowID int64
	// Since and Until bound the creation time, both inclusive, at
	// one-second precision.
	Since, Until time.Time
}

// RunsPage is one page of ListRuns results.
type RunsPage struct {
	Runs []Run
	// Total is GitHub's count of runs in the whole window, the same on
	// every page, for showing progress.
	Total int
}

// ListRuns lists every run created in the query's window, newest first, and
// passes them to visit a page at a time, so the caller can save progress
// and report it as pages arrive. An error from visit stops the listing and
// is returned. Each run is passed once.
//
// GitHub returns at most 1,000 runs for a query filtered by creation time.
// When a window holds more, it is split in half until each part fits, which
// costs one discarded page per split.
func (c *Client) ListRuns(ctx context.Context, q RunsQuery, visit func(RunsPage) error) error {
	since, until := q.Since.UTC().Truncate(time.Second), q.Until.UTC().Truncate(time.Second)
	if until.Before(since) {
		return fmt.Errorf("invalid window: %s is before %s", until, since)
	}
	l := &runLister{
		c:     c,
		path:  c.repoPath("actions/runs"),
		visit: visit,
		seen:  map[int64]bool{},
		total: -1,
	}
	if q.WorkflowID != 0 {
		l.path = c.repoPath(fmt.Sprintf("actions/workflows/%d/runs", q.WorkflowID))
	}
	return l.list(ctx, since, until)
}

type runLister struct {
	c     *Client
	path  string
	visit func(RunsPage) error
	// seen drops a run that shows up twice, as it can when runs move
	// between pages while they are being fetched.
	seen  map[int64]bool
	total int
}

// list passes the runs created in [since, until] to visit, splitting the
// window when GitHub would not return all of it.
func (l *runLister) list(ctx context.Context, since, until time.Time) error {
	params := url.Values{}
	params.Set("per_page", "100")
	params.Set("exclude_pull_requests", "true")
	params.Set("created", since.Format(time.RFC3339)+".."+until.Format(time.RFC3339))

	type page struct {
		TotalCount   int   `json:"total_count"`
		WorkflowRuns []Run `json:"workflow_runs"`
	}
	first, split := true, false
	err := getPages(ctx, l.c, l.path+"?"+params.Encode(), func(p page) (bool, error) {
		if first {
			first = false
			if l.total < 0 {
				l.total = p.TotalCount
			}
			if p.TotalCount > l.c.runCap {
				if until.After(since) {
					split = true
					return false, nil
				}
				// A one-second window cannot be split; keep what GitHub returns.
				l.c.onWarning(fmt.Sprintf("%d runs were created at %s; only the first %d can be listed",
					p.TotalCount, since.Format(time.RFC3339), l.c.runCap))
			}
		}

		runs := make([]Run, 0, len(p.WorkflowRuns))
		for _, r := range p.WorkflowRuns {
			if !l.seen[r.ID] {
				l.seen[r.ID] = true
				runs = append(runs, r)
			}
		}
		if len(runs) == 0 {
			return true, nil
		}
		return true, l.visit(RunsPage{Runs: runs, Total: l.total})
	})
	if err != nil || !split {
		return err
	}

	// [since, mid] and [mid+1s, until] cover the window without overlap at
	// one-second precision. The newer half goes first to keep the order.
	mid := since.Add(until.Sub(since) / 2).Truncate(time.Second)
	if err := l.list(ctx, mid.Add(time.Second), until); err != nil {
		return err
	}
	return l.list(ctx, since, mid)
}

// ListJobs returns the jobs of every attempt of a run.
func (c *Client) ListJobs(ctx context.Context, runID int64) ([]Job, error) {
	type page struct {
		Jobs []Job `json:"jobs"`
	}
	var jobs []Job
	err := getPages(ctx, c, c.repoPath(fmt.Sprintf("actions/runs/%d/jobs?filter=all&per_page=100", runID)),
		func(p page) (bool, error) {
			jobs = append(jobs, p.Jobs...)
			return true, nil
		})
	if err != nil {
		return nil, err
	}
	return jobs, nil
}

// FindWorkflow returns the workflow that arg names, such as
// ".github/workflows/ci.yml", "ci.yml" or "CI". An exact path wins over a
// file name, and a file name over a workflow name. It is an error if
// nothing matches or the best kind of match is ambiguous.
func (c *Client) FindWorkflow(ctx context.Context, arg string) (Workflow, error) {
	type page struct {
		Workflows []Workflow `json:"workflows"`
	}
	var all []Workflow
	err := getPages(ctx, c, c.repoPath("actions/workflows?per_page=100"), func(p page) (bool, error) {
		all = append(all, p.Workflows...)
		return true, nil
	})
	if err != nil {
		return Workflow{}, err
	}

	kinds := []struct {
		match func(Workflow) bool
		hint  string
	}{
		{func(w Workflow) bool { return w.Path != "" && w.Path == arg }, ""},
		{func(w Workflow) bool { return w.Path != "" && path.Base(w.Path) == arg }, "use the full path instead"},
		{func(w Workflow) bool { return w.Name == arg }, "use the file name instead"},
	}
	for _, kind := range kinds {
		var matches []Workflow
		for _, w := range all {
			if kind.match(w) {
				matches = append(matches, w)
			}
		}
		switch {
		case len(matches) == 1:
			return matches[0], nil
		case len(matches) > 1:
			paths := make([]string, 0, len(matches))
			for _, w := range matches {
				paths = append(paths, w.Path)
			}
			return Workflow{}, fmt.Errorf("%q matches %d workflows (%s); %s",
				arg, len(matches), strings.Join(paths, ", "), kind.hint)
		}
	}

	names := make([]string, 0, len(all))
	for _, w := range all {
		names = append(names, w.Name)
	}
	slices.Sort(names)
	return Workflow{}, fmt.Errorf("no workflow named %q in %s/%s; workflows: %s",
		arg, c.repo.Owner, c.repo.Name, strings.Join(slices.Compact(names), ", "))
}
