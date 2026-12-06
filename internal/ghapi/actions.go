package ghapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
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
	// one-second precision. Both are required.
	Since, Until time.Time
}

// RunsPage is one page of ListRuns results.
type RunsPage struct {
	// Runs holds runs not passed in an earlier page, newest first.
	Runs []Run
	// Since and Until are the window being listed, at one-second
	// precision.
	Since, Until time.Time
	// Reached is the creation time of the oldest run listed so far.
	Reached time.Time
}

// Progress returns the share of the window listed so far, from 0 to 1.
// Runs arrive newest first, so it is the share of time between Reached and
// Until. GitHub's own run count cannot be used: it stops at 2,500.
func (p RunsPage) Progress() float64 {
	span := p.Until.Sub(p.Since)
	if span <= 0 {
		return 1
	}
	return min(max(float64(p.Until.Sub(p.Reached))/float64(span), 0), 1)
}

// ListRuns lists every run created in the query's window, newest first, and
// passes them to visit a page at a time, so the caller can save and report
// progress as pages arrive. An error from visit stops the listing and is
// returned as is. Each run is passed once.
//
// complete is false when GitHub may hold runs in the window that were not
// listed: when more than 1,000 runs were created in one second, when a
// query's run count drops while it is paged, as a deletion that shifts a
// run onto a page already read makes it, and when GitHub's answers
// contradict each other. A caller that removes cached runs GitHub did not
// list must not do so after an incomplete listing. Runs deleted while
// paging are caught only while GitHub's count is below its 2,500 cap.
//
// GitHub returns at most 1,000 runs for a query filtered by creation time.
// ListRuns pages through a query until it stops, then asks again for the
// runs created at or before the oldest one it has seen, until a query
// returns everything left. Runs created while it lists, which push older
// runs further down, are therefore not lost.
func (c *Client) ListRuns(ctx context.Context, q RunsQuery, visit func(RunsPage) error) (complete bool, err error) {
	if q.Since.IsZero() || q.Until.IsZero() {
		return false, errors.New("listing runs needs both a start and an end time")
	}
	since, until := q.Since.UTC().Truncate(time.Second), q.Until.UTC().Truncate(time.Second)
	if until.Before(since) {
		return false, fmt.Errorf("invalid window: end %s is before start %s",
			until.Format(time.RFC3339), since.Format(time.RFC3339))
	}
	base := c.repoPath("actions/runs")
	if q.WorkflowID != 0 {
		base = c.repoPath(fmt.Sprintf("actions/workflows/%d/runs", q.WorkflowID))
	}

	// seen drops runs that a later query or page returns again.
	seen := map[int64]bool{}
	reached := until
	emit := func(runs []Run) error {
		fresh := make([]Run, 0, len(runs))
		for _, r := range runs {
			if !seen[r.ID] {
				seen[r.ID] = true
				fresh = append(fresh, r)
				if r.CreatedAt.Before(reached) {
					reached = r.CreatedAt
				}
			}
		}
		if len(fresh) == 0 {
			return nil
		}
		return visit(RunsPage{Runs: fresh, Since: since, Until: until, Reached: reached})
	}

	complete = true
	// requery is set when cursor is the oldest second a query returned, so
	// the next query must return at least the runs seen in that second.
	requery := false
	for cursor := until; !cursor.Before(since); {
		res, err := c.listRunsOnce(ctx, base, since, cursor, emit)
		if err != nil {
			return false, err
		}
		if res.shrank || (requery && res.listed == 0) {
			complete = false
		}
		if !res.more {
			return complete, nil
		}
		if res.oldest.Before(cursor) {
			// Ask again from the oldest second seen: it may hold runs that
			// did not fit, and seen drops the ones already passed.
			cursor, requery = res.oldest, true
			continue
		}
		// Every run returned was created in the same second, and GitHub
		// counts more. When the query was capped, the rest of that second
		// cannot be listed; otherwise the count and the runs disagree.
		// Either way, move on to older runs.
		if res.listed >= c.runCap {
			c.onWarning(fmt.Sprintf("more than %d runs were created at %s; only the newest %d could be listed",
				c.runCap, cursor.Format(time.RFC3339), res.listed))
		}
		complete = false
		cursor, requery = cursor.Add(-time.Second), false
	}
	return complete, nil
}

// runsQueryResult summarizes one query of the run list.
type runsQueryResult struct {
	// listed is how many runs the query returned, including ones seen
	// before.
	listed int
	// oldest is the creation time of the oldest run returned.
	oldest time.Time
	// more is true if GitHub holds runs in the window that the query did
	// not return.
	more bool
	// shrank is true if a page counted fewer runs than an earlier one.
	shrank bool
}

// listRunsOnce pages through the runs created in [since, until] and passes
// each page to emit.
func (c *Client) listRunsOnce(ctx context.Context, base string, since, until time.Time, emit func([]Run) error) (runsQueryResult, error) {
	params := url.Values{}
	params.Set("per_page", "100")
	params.Set("exclude_pull_requests", "true")
	params.Set("created", since.Format(time.RFC3339)+".."+until.Format(time.RFC3339))

	type page struct {
		TotalCount   int   `json:"total_count"`
		WorkflowRuns []Run `json:"workflow_runs"`
	}
	var (
		res   runsQueryResult
		total int
	)
	err := getPages(ctx, c, base+"?"+params.Encode(), func(p page) (bool, error) {
		// The count can grow while paging if runs are created meanwhile.
		// The page after the cap comes back empty with a count of 0, so the
		// largest count seen is the one that holds. A page of runs that
		// counts fewer means runs were deleted, and a deletion moves a run
		// onto a page already read.
		if len(p.WorkflowRuns) > 0 && p.TotalCount < total {
			res.shrank = true
		}
		total = max(total, p.TotalCount)
		for _, r := range p.WorkflowRuns {
			res.listed++
			if res.oldest.IsZero() || r.CreatedAt.Before(res.oldest) {
				res.oldest = r.CreatedAt
			}
		}
		return true, emit(p.WorkflowRuns)
	})
	res.more = res.listed > 0 && total > res.listed
	return res, err
}

// ListJobs returns the jobs of every attempt of a run.
//
// If a page still fails with a server error after its retries, ListJobs
// lists the run again from the first page at the next smaller page size,
// since offsets change with the page size. The error from the smallest size
// is returned if every size fails.
func (c *Client) ListJobs(ctx context.Context, runID int64) ([]Job, error) {
	var err error
	for i, size := range c.jobPageSizes {
		var jobs []Job
		jobs, err = c.listJobsAt(ctx, runID, size)
		if err == nil {
			return jobs, nil
		}
		if !serverError(err) || i == len(c.jobPageSizes)-1 {
			break
		}
	}
	return nil, fmt.Errorf("listing jobs of run %d: %w", runID, err)
}

// listJobsAt lists the jobs of a run at size jobs per page.
func (c *Client) listJobsAt(ctx context.Context, runID int64, size int) ([]Job, error) {
	type page struct {
		Jobs []Job `json:"jobs"`
	}
	var jobs []Job
	// Jobs created while paging, as in a dynamic matrix, can push a job onto
	// the next page and return it twice.
	seen := map[int64]bool{}
	err := getPages(ctx, c, c.repoPath(fmt.Sprintf("actions/runs/%d/jobs?filter=all&per_page=%d", runID, size)),
		func(p page) (bool, error) {
			for _, j := range p.Jobs {
				if !seen[j.ID] {
					seen[j.ID] = true
					jobs = append(jobs, j)
				}
			}
			return true, nil
		})
	return jobs, err
}

// serverError reports whether err is an HTTP 5xx from GitHub.
func serverError(err error) bool {
	var httpErr *api.HTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode >= 500 && httpErr.StatusCode <= 599
}

// FindWorkflow returns the workflow that arg names, such as
// ".github/workflows/ci.yml", "ci.yml", "CI" or its ID, "195165314". Kinds
// of match are tried in that order, then the file name and the name
// ignoring case, so "CI.YML" finds ci.yml and "ci" finds "CI" when nothing
// matches exactly. It is an error if nothing matches or the first kind that
// matches is ambiguous.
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
		return Workflow{}, fmt.Errorf("listing workflows: %w", err)
	}

	kinds := []struct {
		match func(Workflow) bool
		hint  string
	}{
		{func(w Workflow) bool { return w.Path != "" && w.Path == arg }, ""},
		{func(w Workflow) bool { return w.Path != "" && path.Base(w.Path) == arg }, "use the full path instead"},
		{func(w Workflow) bool { return w.Name == arg }, "use the file name instead"},
		{func(w Workflow) bool { return strconv.FormatInt(w.ID, 10) == arg }, ""},
		{func(w Workflow) bool { return w.Path != "" && strings.EqualFold(path.Base(w.Path), arg) }, "use the full path instead"},
		{func(w Workflow) bool { return strings.EqualFold(w.Name, arg) }, "use the file name instead"},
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
	return Workflow{}, fmt.Errorf("no workflow matches %q in %s/%s; workflows: %s",
		arg, c.repo.Owner, c.repo.Name, strings.Join(slices.Compact(names), ", "))
}
