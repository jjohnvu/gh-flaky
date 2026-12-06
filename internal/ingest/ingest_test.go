package ingest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jjohnvu/gh-flaky/internal/ghapi"
	"github.com/jjohnvu/gh-flaky/internal/store"
)

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// fakeAPI serves runs a page at a time, as ghapi does, and records every
// jobs request.
type fakeAPI struct {
	// runs are served newest first, filtered by the query.
	runs     []ghapi.Run
	pageSize int
	jobs     map[int64][]ghapi.Job
	// jobErr fails the jobs request of a run.
	jobErr map[int64]error
	// listErr is returned after the last page.
	listErr error
	// incomplete reports the listing as incomplete, as ghapi does when
	// it could not list every run.
	incomplete bool

	jobCalls []int64
}

func (f *fakeAPI) ListRuns(ctx context.Context, q ghapi.RunsQuery, visit func(ghapi.RunsPage) error) (bool, error) {
	var match []ghapi.Run
	for _, r := range f.runs {
		if r.CreatedAt.Before(q.Since) || r.CreatedAt.After(q.Until) {
			continue
		}
		if q.WorkflowID != 0 && r.WorkflowID != q.WorkflowID {
			continue
		}
		match = append(match, r)
	}
	slices.SortFunc(match, func(a, b ghapi.Run) int { return b.CreatedAt.Compare(a.CreatedAt) })
	size := cmpOr(f.pageSize, 100)
	for start := 0; start < len(match); start += size {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		page := match[start:min(start+size, len(match))]
		err := visit(ghapi.RunsPage{Runs: page, Since: q.Since, Until: q.Until, Reached: page[len(page)-1].CreatedAt})
		if err != nil {
			return false, err
		}
	}
	if f.listErr != nil {
		return false, f.listErr
	}
	return !f.incomplete, nil
}

func (f *fakeAPI) ListJobs(ctx context.Context, runID int64) ([]ghapi.Job, error) {
	f.jobCalls = append(f.jobCalls, runID)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := f.jobErr[runID]; err != nil {
		return nil, err
	}
	return f.jobs[runID], nil
}

func cmpOr(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// run returns a completed run of workflow 7 created offset after t0.
func run(id int64, offset time.Duration) ghapi.Run {
	created := t0.Add(offset)
	return ghapi.Run{
		ID: id, Name: "Test", WorkflowID: 7, Path: ".github/workflows/test.yml",
		Event: "push", HeadSHA: fmt.Sprintf("sha%d", id), HeadBranch: "main",
		RunAttempt: 1, Status: "completed", Conclusion: "success",
		CreatedAt: created, UpdatedAt: created.Add(10 * time.Minute),
		HTMLURL: fmt.Sprintf("https://github.com/o/r/actions/runs/%d", id),
	}
}

func job(id, runID int64, attempt int, conclusion string) ghapi.Job {
	return ghapi.Job{
		ID: id, RunID: runID, RunAttempt: attempt, Name: "test",
		Status: "completed", Conclusion: conclusion,
		StartedAt: t0.Add(time.Minute), CompletedAt: t0.Add(5 * time.Minute),
		HTMLURL: fmt.Sprintf("https://github.com/o/r/actions/runs/%d/job/%d", runID, id),
	}
}

// newFake returns an API with runs 1 to n, a minute apart, newest last,
// each with one passing job.
func newFake(n int) *fakeAPI {
	f := &fakeAPI{jobs: map[int64][]ghapi.Job{}, jobErr: map[int64]error{}}
	for i := 1; i <= n; i++ {
		id := int64(i)
		f.runs = append(f.runs, run(id, time.Duration(i)*time.Minute))
		f.jobs[id] = []ghapi.Job{job(id*100, id, 1, "success")}
	}
	return f
}

func newRepo(t *testing.T) *store.Repo {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s.Repo("github.com", "o", "r")
}

var day = ghapi.RunsQuery{Since: t0, Until: t0.Add(24 * time.Hour)}

func cached(t *testing.T, repo *store.Repo, q ghapi.RunsQuery) []store.Run {
	t.Helper()
	var runs []store.Run
	err := repo.Load(context.Background(), Window(q), func(r store.Run) error {
		runs = append(runs, r)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

func cachedIDs(t *testing.T, repo *store.Repo, q ghapi.RunsQuery) []int64 {
	t.Helper()
	var ids []int64
	for _, r := range cached(t, repo, q) {
		ids = append(ids, r.ID)
	}
	return ids
}

func sync(t *testing.T, api API, repo *store.Repo, opts Options) Stats {
	t.Helper()
	st, err := Sync(context.Background(), api, repo, opts)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestFirstSyncFetchesEveryRun(t *testing.T) {
	api := newFake(3)
	api.pageSize = 2
	repo := newRepo(t)

	st := sync(t, api, repo, Options{Query: day})
	if want := (Stats{Listed: 3, Fetched: 3}); st != want {
		t.Errorf("Stats = %+v, want %+v", st, want)
	}
	if want := []int64{3, 2, 1}; !reflect.DeepEqual(api.jobCalls, want) {
		t.Errorf("jobs requested for %v, want %v", api.jobCalls, want)
	}

	runs := cached(t, repo, day)
	if len(runs) != 3 {
		t.Fatalf("cached %d runs, want 3", len(runs))
	}
	// Every field ingest reads survives the trip through the cache.
	r, j := api.runs[2], api.jobs[3][0]
	want := store.Run{
		ID: r.ID, WorkflowID: r.WorkflowID, WorkflowName: r.Name, WorkflowPath: r.Path,
		Event: r.Event, HeadSHA: r.HeadSHA, HeadBranch: r.HeadBranch, Attempt: r.RunAttempt,
		Status: r.Status, Conclusion: r.Conclusion, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		URL: r.HTMLURL,
		Jobs: []store.Job{{ID: j.ID, Attempt: j.RunAttempt, Name: j.Name, Conclusion: j.Conclusion,
			StartedAt: j.StartedAt, CompletedAt: j.CompletedAt, URL: j.HTMLURL}},
	}
	if !reflect.DeepEqual(runs[0], want) {
		t.Errorf("cached run = %+v\nwant %+v", runs[0], want)
	}
}

func TestSecondSyncMakesNoJobRequests(t *testing.T) {
	api := newFake(250)
	repo := newRepo(t)
	sync(t, api, repo, Options{Query: day})

	api.jobCalls = nil
	st := sync(t, api, repo, Options{Query: day})
	if len(api.jobCalls) != 0 {
		t.Errorf("second sync requested jobs for %d runs, want none", len(api.jobCalls))
	}
	if want := (Stats{Listed: 250, Unchanged: 250}); st != want {
		t.Errorf("Stats = %+v, want %+v", st, want)
	}
}

func TestChangedRunsAreFetchedAgain(t *testing.T) {
	tests := []struct {
		name   string
		change func(*ghapi.Run)
	}{
		{"re-run raises the attempt", func(r *ghapi.Run) {
			r.RunAttempt = 2
			r.UpdatedAt = r.UpdatedAt.Add(time.Hour)
		}},
		{"same attempt, new update time", func(r *ghapi.Run) { r.UpdatedAt = r.UpdatedAt.Add(time.Second) }},
		{"attempt changed, same update time", func(r *ghapi.Run) { r.RunAttempt = 2 }},
		{"re-run in progress", func(r *ghapi.Run) {
			r.RunAttempt, r.Status, r.Conclusion = 2, "in_progress", ""
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFake(3)
			repo := newRepo(t)
			sync(t, api, repo, Options{Query: day})

			tt.change(&api.runs[1])
			api.jobs[2] = append(api.jobs[2], job(201, 2, 2, "failure"))
			api.jobCalls = nil
			st := sync(t, api, repo, Options{Query: day})

			if want := []int64{2}; !reflect.DeepEqual(api.jobCalls, want) {
				t.Errorf("jobs requested for %v, want %v", api.jobCalls, want)
			}
			if want := (Stats{Listed: 3, Fetched: 1, Unchanged: 2}); st != want {
				t.Errorf("Stats = %+v, want %+v", st, want)
			}
			got := cached(t, repo, day)[1]
			if got.Attempt != api.runs[1].RunAttempt || got.Status != api.runs[1].Status {
				t.Errorf("cached run 2 = %+v, want attempt %d, %s", got, api.runs[1].RunAttempt, api.runs[1].Status)
			}
			// Each job keeps its own attempt: flaky detection compares
			// them.
			var attempts []int
			for _, j := range got.Jobs {
				attempts = append(attempts, j.Attempt)
			}
			if want := []int{1, 2}; !reflect.DeepEqual(attempts, want) {
				t.Errorf("cached job attempts %v, want %v", attempts, want)
			}
		})
	}
}

func TestIncompleteRunsAreFetchedUntilComplete(t *testing.T) {
	api := newFake(2)
	api.runs[1].Status, api.runs[1].Conclusion = "in_progress", ""
	repo := newRepo(t)

	for i := range 2 {
		api.jobCalls = nil
		sync(t, api, repo, Options{Query: day})
		if want := []int64{2}; i > 0 && !reflect.DeepEqual(api.jobCalls, want) {
			t.Errorf("sync %d requested jobs for %v, want %v", i+1, api.jobCalls, want)
		}
	}

	// It completes; the next sync fetches it once more, the one after not
	// at all.
	api.runs[1].Status, api.runs[1].Conclusion = "completed", "success"
	for i, want := range [][]int64{{2}, nil} {
		api.jobCalls = nil
		sync(t, api, repo, Options{Query: day})
		if !reflect.DeepEqual(api.jobCalls, want) {
			t.Errorf("after completion, sync %d requested jobs for %v, want %v", i+1, api.jobCalls, want)
		}
	}
}

func TestRefreshFetchesEverything(t *testing.T) {
	api := newFake(3)
	repo := newRepo(t)
	sync(t, api, repo, Options{Query: day})

	api.jobCalls = nil
	st := sync(t, api, repo, Options{Query: day, Refresh: true})
	if len(api.jobCalls) != 3 {
		t.Errorf("refresh requested jobs for %v, want all 3 runs", api.jobCalls)
	}
	if want := (Stats{Listed: 3, Fetched: 3}); st != want {
		t.Errorf("Stats = %+v, want %+v", st, want)
	}
}

func TestRunsDeletedOnGitHubAreRemoved(t *testing.T) {
	api := newFake(4)
	repo := newRepo(t)
	sync(t, api, repo, Options{Query: day})

	// Run 4 is deleted before the listing, run 2 after it was listed and
	// changed, so its jobs request finds nothing. The completed listing
	// removes both.
	api.runs = api.runs[:3]
	api.runs[1].RunAttempt = 2
	api.jobErr[2] = fmt.Errorf("listing jobs of run 2: %w", ghapi.ErrNotFound)
	api.jobCalls = nil

	st := sync(t, api, repo, Options{Query: day})
	if want := (Stats{Listed: 3, Unchanged: 2, Missing: 1, Removed: 2}); st != want {
		t.Errorf("Stats = %+v, want %+v", st, want)
	}
	if got, want := cachedIDs(t, repo, day), []int64{3, 1}; !reflect.DeepEqual(got, want) {
		t.Errorf("cached runs %v, want %v", got, want)
	}
}

func TestRunMissingOnFirstFetchIsSkipped(t *testing.T) {
	api := newFake(2)
	api.jobErr[1] = ghapi.ErrNotFound
	repo := newRepo(t)

	st := sync(t, api, repo, Options{Query: day})
	if want := (Stats{Listed: 2, Fetched: 1, Missing: 1}); st != want {
		t.Errorf("Stats = %+v, want %+v", st, want)
	}
	if got, want := cachedIDs(t, repo, day), []int64{2}; !reflect.DeepEqual(got, want) {
		t.Errorf("cached runs %v, want %v", got, want)
	}
}

func TestInterruptedSyncResumes(t *testing.T) {
	api := newFake(5)
	api.pageSize = 2
	boom := errors.New("connection reset")
	api.jobErr[2] = boom
	repo := newRepo(t)

	st, err := Sync(context.Background(), api, repo, Options{Query: day})
	if !errors.Is(err, boom) {
		t.Fatalf("Sync error = %v, want %v", err, boom)
	}
	// Runs 5, 4 and 3 were saved before run 2 failed.
	if want := (Stats{Listed: 4, Fetched: 3}); st != want {
		t.Errorf("Stats = %+v, want %+v", st, want)
	}
	if got, want := cachedIDs(t, repo, day), []int64{5, 4, 3}; !reflect.DeepEqual(got, want) {
		t.Errorf("cached runs %v, want %v", got, want)
	}

	delete(api.jobErr, 2)
	api.jobCalls = nil
	sync(t, api, repo, Options{Query: day})
	if want := []int64{2, 1}; !reflect.DeepEqual(api.jobCalls, want) {
		t.Errorf("resumed sync requested jobs for %v, want %v", api.jobCalls, want)
	}
}

func TestIncompleteListingPrunesNothing(t *testing.T) {
	api := newFake(3)
	repo := newRepo(t)
	sync(t, api, repo, Options{Query: day})

	// The listing fails after returning only some runs; the missing ones
	// may still exist.
	boom := errors.New("listing failed")
	api.runs = api.runs[2:]
	api.listErr = boom
	if _, err := Sync(context.Background(), api, repo, Options{Query: day}); !errors.Is(err, boom) {
		t.Fatalf("Sync error = %v, want %v", err, boom)
	}
	if got := cachedIDs(t, repo, day); len(got) != 3 {
		t.Errorf("cached runs %v, want all 3 kept", got)
	}
}

func TestPruneStaysInsideTheQuery(t *testing.T) {
	api := newFake(4)
	api.runs[0].WorkflowID = 8
	api.runs[3].CreatedAt = t0.Add(-time.Hour)
	repo := newRepo(t)
	all := ghapi.RunsQuery{Since: t0.Add(-2 * time.Hour), Until: day.Until}
	sync(t, api, repo, Options{Query: all})

	// Every run disappears and a new one, run 5, is listed. The sync
	// covers only workflow 7 from t0: runs 2 and 3. Run 1 is another
	// workflow and run 4 is earlier.
	api.runs = []ghapi.Run{run(5, 5*time.Minute)}
	q := day
	q.WorkflowID = 7
	st := sync(t, api, repo, Options{Query: q})
	if st.Removed != 2 {
		t.Errorf("Removed = %d, want 2", st.Removed)
	}
	if got, want := cachedIDs(t, repo, all), []int64{5, 1, 4}; !reflect.DeepEqual(got, want) {
		t.Errorf("cached runs %v, want %v", got, want)
	}
}

func TestIncompleteListingKeepsUnlistedRuns(t *testing.T) {
	api := newFake(3)
	repo := newRepo(t)
	sync(t, api, repo, Options{Query: day})

	// GitHub could not list every run, as when more than 1,000 share a
	// second, so run 1's absence proves nothing.
	api.runs = api.runs[1:]
	api.incomplete = true
	st := sync(t, api, repo, Options{Query: day})
	if want := (Stats{Listed: 2, Unchanged: 2, Unverified: 1}); st != want {
		t.Errorf("Stats = %+v, want %+v", st, want)
	}
	if got, want := cachedIDs(t, repo, day), []int64{3, 2, 1}; !reflect.DeepEqual(got, want) {
		t.Errorf("cached runs %v, want %v", got, want)
	}

	// The next complete listing removes it.
	api.incomplete = false
	st = sync(t, api, repo, Options{Query: day})
	if want := (Stats{Listed: 2, Unchanged: 2, Removed: 1}); st != want {
		t.Errorf("Stats = %+v, want %+v", st, want)
	}
}

func TestEmptyListingKeepsTheWindow(t *testing.T) {
	api := newFake(3)
	repo := newRepo(t)
	sync(t, api, repo, Options{Query: day})

	// GitHub lists no runs at all for a window the cache holds runs in.
	api.runs = nil
	st := sync(t, api, repo, Options{Query: day})
	if want := (Stats{Unverified: 3}); st != want {
		t.Errorf("Stats = %+v, want %+v", st, want)
	}
	if got := cachedIDs(t, repo, day); len(got) != 3 {
		t.Errorf("cached runs %v, want all 3 kept", got)
	}

	// An empty window with nothing cached has nothing to report.
	empty := ghapi.RunsQuery{Since: t0.Add(-48 * time.Hour), Until: t0.Add(-24 * time.Hour)}
	if st := sync(t, api, repo, Options{Query: empty}); st != (Stats{}) {
		t.Errorf("Stats of an empty window = %+v, want zero", st)
	}
}

func TestProgress(t *testing.T) {
	api := newFake(4)
	api.pageSize = 2
	repo := newRepo(t)
	// Cache run 4 so the first page has one unchanged run.
	sync(t, api, repo, Options{Query: ghapi.RunsQuery{Since: t0.Add(4 * time.Minute), Until: day.Until}})

	type call struct {
		Stats
		covered float64
	}
	var calls []call
	sync(t, api, repo, Options{Query: day, OnProgress: func(s Stats, covered float64) {
		calls = append(calls, call{s, covered})
	}})

	// Window of 24h; page 1 reaches run 3 (t0+3m), page 2 run 1 (t0+1m).
	p1 := ghapi.RunsPage{Since: day.Since, Until: day.Until, Reached: t0.Add(3 * time.Minute)}.Progress()
	p2 := ghapi.RunsPage{Since: day.Since, Until: day.Until, Reached: t0.Add(time.Minute)}.Progress()
	want := []call{
		{Stats{Listed: 2, Fetched: 1, Unchanged: 1}, p1}, // run 3 fetched
		{Stats{Listed: 2, Fetched: 1, Unchanged: 1}, p1}, // end of page 1
		{Stats{Listed: 3, Fetched: 2, Unchanged: 1}, p2}, // run 2
		{Stats{Listed: 4, Fetched: 3, Unchanged: 1}, p2}, // run 1
		{Stats{Listed: 4, Fetched: 3, Unchanged: 1}, p2}, // end of page 2
		{Stats{Listed: 4, Fetched: 3, Unchanged: 1}, 1},  // done
	}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("progress calls:\n got %+v\nwant %+v", calls, want)
	}
}

func TestStoreErrorsStopTheSync(t *testing.T) {
	api := newFake(2)
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	repo := s.Repo("github.com", "o", "r")
	s.Close()

	if _, err := Sync(context.Background(), api, repo, Options{Query: day}); err == nil {
		t.Error("Sync succeeded with a closed cache")
	}
	if len(api.jobCalls) != 0 {
		t.Errorf("jobs requested for %v after the cache failed", api.jobCalls)
	}
}

func TestCancelledSync(t *testing.T) {
	api := newFake(3)
	repo := newRepo(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Sync(ctx, api, repo, Options{Query: day}); !errors.Is(err, context.Canceled) {
		t.Errorf("Sync error = %v, want context.Canceled", err)
	}
}

func TestUnchanged(t *testing.T) {
	r := run(1, 0)
	stamp := store.Stamp{Attempt: 1, Status: "completed", UpdatedAt: r.UpdatedAt}
	if !unchanged(r, stamp) {
		t.Error("identical completed run reported as changed")
	}
	// GitHub reports whole seconds; a fraction must not force a fetch.
	r.UpdatedAt = r.UpdatedAt.Add(300 * time.Millisecond)
	if !unchanged(r, stamp) {
		t.Error("sub-second difference in update time reported as a change")
	}
	stamp.Status = "in_progress"
	if unchanged(r, stamp) {
		t.Error("run cached before it completed reported as unchanged")
	}
	stamp.Status, r.Status = "completed", "in_progress"
	if unchanged(r, stamp) {
		t.Error("run listed as not completed reported as unchanged")
	}
}

func TestLostAccessRemovesNothing(t *testing.T) {
	api := newFake(4)
	api.pageSize = 2
	repo := newRepo(t)
	sync(t, api, repo, Options{Query: day})

	// The token loses access after the first page: every jobs request
	// and the next page answer 404. A refresh fetches every run, so each
	// one on the first page gets a 404.
	for id := range api.jobs {
		api.jobErr[id] = ghapi.ErrNotFound
	}
	api.runs = api.runs[2:]
	api.listErr = fmt.Errorf("listing runs: %w", ghapi.ErrNotFound)

	st, err := Sync(context.Background(), api, repo, Options{Query: day, Refresh: true})
	if !errors.Is(err, ghapi.ErrNotFound) {
		t.Fatalf("Sync error = %v, want ErrNotFound", err)
	}
	if want := (Stats{Listed: 2, Missing: 2}); st != want {
		t.Errorf("Stats = %+v, want %+v", st, want)
	}
	if got := cachedIDs(t, repo, day); len(got) != 4 {
		t.Errorf("cached runs %v, want all 4 kept", got)
	}
}

func TestPendingJobsAreFetchedAgain(t *testing.T) {
	// The run list says the run completed, but one of its jobs is still
	// reported as queued. The run is fetched again until the job settles.
	api := newFake(2)
	stuck := job(201, 2, 1, "")
	stuck.Status = "queued"
	api.jobs[2] = append(api.jobs[2], stuck)
	repo := newRepo(t)
	sync(t, api, repo, Options{Query: day})

	for i, want := range [][]int64{{2}, {2}, nil} {
		if i == 1 {
			api.jobs[2][1].Status, api.jobs[2][1].Conclusion = "completed", "cancelled"
		}
		api.jobCalls = nil
		sync(t, api, repo, Options{Query: day})
		if !reflect.DeepEqual(api.jobCalls, want) {
			t.Errorf("sync %d requested jobs for %v, want %v", i+2, api.jobCalls, want)
		}
	}
}

func TestPruneErrorStopsTheSync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	s, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	repo := s.Repo("github.com", "o", "r")
	api := newFake(2)
	sync(t, api, repo, Options{Query: day})

	// Make deleting a run fail, then let the listing drop run 1.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TRIGGER keep_runs BEFORE DELETE ON runs
		BEGIN SELECT RAISE(ABORT, 'deleting refused'); END`)
	if err != nil {
		t.Fatal(err)
	}
	api.runs = api.runs[1:]
	if _, err := Sync(context.Background(), api, repo, Options{Query: day}); err == nil || !strings.Contains(err.Error(), "deleting refused") {
		t.Errorf("Sync error = %v, want the cache's error", err)
	}
}

func TestEveryRunMissingKeepsTheWindow(t *testing.T) {
	api := newFake(3)
	repo := newRepo(t)
	sync(t, api, repo, Options{Query: day})

	// The list still names every run, but every jobs request now returns
	// 404, as it does once the token loses access.
	for id := range api.jobs {
		api.jobErr[id] = ghapi.ErrNotFound
	}
	st := sync(t, api, repo, Options{Query: day, Refresh: true})
	if want := (Stats{Listed: 3, Missing: 3, Unverified: 3}); st != want {
		t.Errorf("Stats = %+v, want %+v", st, want)
	}
	if got := cachedIDs(t, repo, day); len(got) != 3 {
		t.Errorf("cached runs %v, want all 3 kept", got)
	}
}

func TestUnverifiedCountErrorStopsTheSync(t *testing.T) {
	api := newFake(2)
	repo := newRepo(t)
	sync(t, api, repo, Options{Query: day})

	// An empty listing leads to counting the cached runs, which fails once
	// the sync is cancelled.
	api.runs = nil
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Sync(ctx, api, repo, Options{Query: day}); !errors.Is(err, context.Canceled) {
		t.Errorf("Sync error = %v, want %v", err, context.Canceled)
	}
}
