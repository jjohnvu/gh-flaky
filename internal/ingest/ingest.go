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
	ListRuns(ctx context.Context, q ghapi.RunsQuery, visit func(ghapi.RunsPage) error) (complete bool, err error)
	ListJobs(ctx context.Context, runID int64) ([]ghapi.Job, error)
}

var _ API = (*ghapi.Client)(nil)

// Options controls a sync.
type Options struct {
	// Query is the window, and optionally the workflow, to sync.
	Query ghapi.RunsQuery
	// Refresh fetches the jobs of every run, cached or not.
	Refresh bool
	// OnProgress, if set, is called after each run whose jobs were
	// fetched, after each page of runs, and once more when the sync is
	// done. covered is the share of the window listed so far, from 0 to 1.
	OnProgress func(s Stats, covered float64)
}

// Stats counts what a sync did. Listed is the sum of Fetched, Unchanged
// and Missing.
type Stats struct {
	// Listed is the number of runs listed in the window.
	Listed int
	// Fetched is the number of runs whose jobs were fetched and saved.
	Fetched int
	// Unchanged is the number of runs served from the cache.
	Unchanged int
	// Missing is the number of listed runs whose jobs GitHub could not
	// find, because the run was deleted after it was listed.
	Missing int
	// Removed is the number of runs removed from the cache because GitHub
	// no longer lists them.
	Removed int
	// Unverified is the number of cached runs in the window that GitHub did
	// not confirm but that were kept, because its answer could not be
	// trusted to hold every run: the listing was incomplete, or it
	// confirmed no run at all.
	Unverified int
}

const completed = "completed"

// Window returns the part of the cache that a sync of q covers, for loading
// what it synced.
func Window(q ghapi.RunsQuery) store.Window {
	return store.Window{Since: q.Since, Until: q.Until, WorkflowID: q.WorkflowID}
}

// Sync lists the runs of opts.Query and updates repo to match. A run's jobs
// are fetched when the run is not cached, when its attempt or update time
// differ from the cached ones, while it has not completed, or while one of
// its cached jobs had not completed. After a complete listing, cached runs
// in the window that GitHub no longer lists are removed.
//
// A listing that is incomplete, or that confirms no run at all, removes
// nothing: GitHub may hold runs it did not return, and an empty answer
// would otherwise empty the window. A run is confirmed when it is listed
// and its jobs are found, so a listing whose every jobs request returns
// 404, as when access is lost partway, empties nothing either.
// Stats.Unverified counts the cached runs kept that way.
//
// On error, the runs saved before it stay cached and Stats counts them.
// Nothing is removed from the cache unless the listing completes.
func Sync(ctx context.Context, api API, repo *store.Repo, opts Options) (Stats, error) {
	var (
		st      Stats
		keep    = map[int64]bool{}
		covered float64
	)
	report := func() {
		if opts.OnProgress != nil {
			opts.OnProgress(st, covered)
		}
	}

	complete, err := api.ListRuns(ctx, opts.Query, func(page ghapi.RunsPage) error {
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
			st.Listed++
			stamp, ok := stamps[r.ID]
			if !opts.Refresh && ok && unchanged(r, stamp) {
				keep[r.ID] = true
				st.Unchanged++
				continue
			}
			jobs, err := api.ListJobs(ctx, r.ID)
			if errors.Is(err, ghapi.ErrNotFound) {
				// GitHub answers 404 both for a run deleted after it was
				// listed and for a repository the token can no longer
				// see. Neither is grounds to delete here: the run is left
				// out of keep, so a listing that completes removes it,
				// and one that fails because access was lost removes
				// nothing.
				st.Missing++
				continue
			}
			if err != nil {
				return err
			}
			if err := repo.Save(ctx, toStore(r, jobs)); err != nil {
				return err
			}
			keep[r.ID] = true
			st.Fetched++
			report()
		}
		report()
		return nil
	})
	if err != nil {
		return st, err
	}

	covered = 1
	w := Window(opts.Query)
	if !complete || len(keep) == 0 {
		st.Unverified, err = repo.Unlisted(ctx, w, keep)
	} else {
		st.Removed, err = repo.Prune(ctx, w, keep)
	}
	if err != nil {
		return st, err
	}
	report()
	return st, nil
}

// unchanged reports whether a listed run is the same completed run that was
// cached, with every job complete. A re-run raises the attempt and changes
// the update time; a run, or a job, that had not completed may have changed
// since.
func unchanged(r ghapi.Run, s store.Stamp) bool {
	return r.Status == completed && s.Status == completed && !s.Pending &&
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
