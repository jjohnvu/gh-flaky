// Package ingest brings the cache up to date with GitHub. It lists every
// run in a window, fetches jobs only for runs that are new or have changed
// since they were cached, and saves each run as soon as its jobs arrive, so
// an interrupted sync resumes where it stopped.
package ingest

import (
	"context"
	"errors"
	"time"

	"github.com/jjohnvu/gh-flaky/internal/ghapi"
	"github.com/jjohnvu/gh-flaky/internal/store"
)

// API is the part of the GitHub client that ingest uses. *ghapi.Client
// implements it; tests use a fake.
type API interface {
	ListRuns(ctx context.Context, q ghapi.RunsQuery, visit func(ghapi.RunsPage) error) error
	ListJobs(ctx context.Context, runID int64) ([]ghapi.Job, error)
}

// Options controls a sync.
type Options struct {
	// Query is the window, and optionally the workflow, to sync.
	Query ghapi.RunsQuery
	// Refresh fetches the jobs of every run, cached or not.
	Refresh bool
	// OnProgress, if set, is called after each page of runs and after
	// each run whose jobs were fetched. covered is the share of the
	// window listed so far, from 0 to 1.
	OnProgress func(s Stats, covered float64)
}

// Stats counts what a sync did.
type Stats struct {
	// Listed is the number of runs listed in the window.
	Listed int
	// Fetched is the number of runs whose jobs were fetched and saved.
	Fetched int
	// Unchanged is the number of runs served from the cache.
	Unchanged int
	// Removed is the number of runs removed from the cache because they
	// were deleted on GitHub.
	Removed int
}

const completed = "completed"

// Sync lists the runs of opts.Query and updates repo to match. A run's jobs
// are fetched when the run is not cached, when its attempt, update time or
// status differ from the cached ones, or while it has not completed. After
// a complete listing, cached runs in the window that GitHub no longer lists
// are removed.
//
// On error, the runs saved before it stay cached and Stats counts them.
func Sync(ctx context.Context, api API, repo *store.Repo, opts Options) (Stats, error) {
	var (
		st      Stats
		listed  = map[int64]bool{}
		covered float64
	)
	report := func() {
		if opts.OnProgress != nil {
			opts.OnProgress(st, covered)
		}
	}

	err := api.ListRuns(ctx, opts.Query, func(page ghapi.RunsPage) error {
		covered = page.Progress()
		ids := make([]int64, len(page.Runs))
		for i, r := range page.Runs {
			ids[i] = r.ID
		}
		stamps, err := repo.Stamps(ctx, ids)
		if err != nil {
			return err
		}
		for _, r := range page.Runs {
			listed[r.ID] = true
			st.Listed++
			stamp, ok := stamps[r.ID]
			if !opts.Refresh && ok && unchanged(r, stamp) {
				st.Unchanged++
				continue
			}
			jobs, err := api.ListJobs(ctx, r.ID)
			if errors.Is(err, ghapi.ErrNotFound) {
				// Deleted on GitHub after it was listed.
				if err := repo.Delete(ctx, r.ID); err != nil {
					return err
				}
				st.Removed++
				continue
			}
			if err != nil {
				return err
			}
			if err := repo.Save(ctx, toStore(r, jobs)); err != nil {
				return err
			}
			st.Fetched++
			report()
		}
		report()
		return nil
	})
	if err != nil {
		return st, err
	}

	w := store.Window{Since: opts.Query.Since, Until: opts.Query.Until, WorkflowID: opts.Query.WorkflowID}
	n, err := repo.Prune(ctx, w, listed)
	st.Removed += n
	if err != nil {
		return st, err
	}
	return st, nil
}

// unchanged reports whether a listed run is the same completed run that was
// cached. A re-run raises the attempt and changes the update time; a run
// that had not completed may have gained jobs since.
func unchanged(r ghapi.Run, s store.Stamp) bool {
	return r.Status == completed && s.Status == completed &&
		r.RunAttempt == s.Attempt &&
		r.UpdatedAt.Truncate(time.Second).Equal(s.UpdatedAt)
}

func toStore(r ghapi.Run, jobs []ghapi.Job) store.Run {
	run := store.Run{
		ID:           r.ID,
		WorkflowID:   r.WorkflowID,
		WorkflowName: r.Name,
		WorkflowPath: r.Path,
		Event:        r.Event,
		HeadSHA:      r.HeadSHA,
		HeadBranch:   r.HeadBranch,
		Attempt:      r.RunAttempt,
		Status:       r.Status,
		Conclusion:   r.Conclusion,
		CreatedAt:    r.CreatedAt,
		UpdatedAt:    r.UpdatedAt,
		URL:          r.HTMLURL,
		Jobs:         make([]store.Job, 0, len(jobs)),
	}
	for _, j := range jobs {
		run.Jobs = append(run.Jobs, store.Job{
			ID:          j.ID,
			Attempt:     j.RunAttempt,
			Name:        j.Name,
			Conclusion:  j.Conclusion,
			StartedAt:   j.StartedAt,
			CompletedAt: j.CompletedAt,
			URL:         j.HTMLURL,
		})
	}
	return run
}
