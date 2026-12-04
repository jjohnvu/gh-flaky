package ghapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestListRunsDecodesRecordedRuns(t *testing.T) {
	var gotQuery, gotAuth string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/nodejs/node/actions/workflows/195165314/runs" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		gotQuery, gotAuth = r.URL.RawQuery, r.Header.Get("Authorization")
		serveFile(t, w, "runs.json")
	}), Options{})

	runs, totals, err := collectRuns(context.Background(), c, RunsQuery{
		WorkflowID: 195165314,
		Since:      time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC),
		Until:      time.Date(2026, 12, 3, 16, 30, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}

	if want := "created=2026-12-03T16%3A00%3A00Z..2026-12-03T16%3A30%3A00Z&exclude_pull_requests=true&per_page=100"; gotQuery != want {
		t.Errorf("query = %s, want %s", gotQuery, want)
	}
	if gotAuth != "token "+testToken {
		t.Errorf("Authorization = %q, want the gh token", gotAuth)
	}
	if len(runs) != 7 {
		t.Fatalf("got %d runs, want 7", len(runs))
	}
	if !slices.Equal(totals, []int{7}) {
		t.Errorf("page totals = %v, want [7]", totals)
	}

	var rerun Run
	conclusions := map[string]int{}
	for _, r := range runs {
		conclusions[r.Conclusion]++
		if r.ID == 47149039495 {
			rerun = r
		}
	}
	want := Run{
		ID:           47149039495,
		Name:         "Test Shared libraries",
		WorkflowID:   195165314,
		Path:         ".github/workflows/test-shared.yml",
		Event:        "pull_request",
		HeadSHA:      "c57d7976036b6ddacb537dbce3b3f4eff846a8d2",
		HeadBranch:   "tls-get-groups",
		RunAttempt:   2,
		Status:       "completed",
		Conclusion:   "success",
		CreatedAt:    time.Date(2026, 12, 3, 16, 18, 38, 0, time.UTC),
		UpdatedAt:    time.Date(2026, 12, 3, 17, 56, 23, 0, time.UTC),
		RunStartedAt: time.Date(2026, 12, 3, 17, 33, 36, 0, time.UTC),
		HTMLURL:      "https://github.com/nodejs/node/actions/runs/47149039495",
	}
	if rerun != want {
		t.Errorf("re-run decoded as\n%+v\nwant\n%+v", rerun, want)
	}
	if conclusions["cancelled"] != 3 || conclusions["action_required"] != 1 || conclusions["success"] != 3 {
		t.Errorf("conclusions = %v, want 3 cancelled, 1 action_required, 3 success", conclusions)
	}
}

func TestListRunsQueriesUTCWholeSeconds(t *testing.T) {
	var got string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query().Get("created")
		writeJSON(w, http.StatusOK, `{"total_count":0,"workflow_runs":[]}`)
	}), Options{})

	plus2 := time.FixedZone("UTC+2", 2*60*60)
	_, _, err := collectRuns(context.Background(), c, RunsQuery{
		Since: time.Date(2026, 12, 3, 12, 0, 0, 750_000_000, plus2),
		Until: time.Date(2026, 12, 3, 12, 30, 0, 250_000_000, plus2),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "2026-12-03T10:00:00Z..2026-12-03T10:30:00Z"; got != want {
		t.Errorf("created = %q, want %q", got, want)
	}
}

func TestListJobsDecodesRecordedRerun(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/nodejs/node/actions/runs/47149039495/jobs" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("filter"); got != "all" {
			t.Errorf("filter = %q, want all attempts", got)
		}
		serveFile(t, w, "jobs.json")
	}), Options{})

	jobs, err := c.ListJobs(context.Background(), 47149039495)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 20 {
		t.Fatalf("got %d jobs, want 20", len(jobs))
	}

	perAttempt := map[int]int{}
	var failed []Job
	for _, j := range jobs {
		perAttempt[j.RunAttempt]++
		if j.Conclusion == "failure" {
			failed = append(failed, j)
		}
	}
	if perAttempt[1] != 10 || perAttempt[2] != 10 {
		t.Errorf("jobs per attempt = %v, want 10 in each", perAttempt)
	}
	if len(failed) != 1 {
		t.Fatalf("got %d failed jobs, want 1", len(failed))
	}
	f := failed[0]
	if f.ID != 144406162932 || f.RunAttempt != 1 || f.Name != "aarch64-linux: with shared openssl-4.1.0 / build" {
		t.Errorf("failed job = %+v", f)
	}
	if got := f.CompletedAt.Sub(f.StartedAt); got != 23*time.Minute+37*time.Second {
		t.Errorf("failed job took %v, want 23m37s", got)
	}
}

func TestFindWorkflowRecorded(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveFile(t, w, "workflows.json")
	}), Options{})

	tests := []struct {
		arg     string
		wantID  int64
		wantErr string
	}{
		{arg: "Test Shared libraries", wantID: 195165314},
		{arg: "test-shared.yml", wantID: 195165314},
		{arg: ".github/workflows/test-shared.yml", wantID: 195165314},
		// Two workflows in nodejs/node share this name.
		{arg: "Cross build Perfetto tools", wantErr: `matches 2 workflows`},
		{arg: "nope", wantErr: `no workflow named "nope" in nodejs/node`},
	}
	for _, tt := range tests {
		t.Run(tt.arg, func(t *testing.T) {
			got, err := c.FindWorkflow(context.Background(), tt.arg)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("FindWorkflow(%q) error = %v, want it to contain %q", tt.arg, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.ID != tt.wantID {
				t.Errorf("FindWorkflow(%q) = %d, want %d", tt.arg, got.ID, tt.wantID)
			}
		})
	}
}

func TestFindWorkflowPrefersPathThenFileName(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, `{"total_count":4,"workflows":[
			{"id":1,"name":"ci.yml","path":".github/workflows/legacy.yml"},
			{"id":2,"name":"CI","path":".github/workflows/ci.yml"},
			{"id":3,"name":"Deploy","path":".github/workflows/deploy.yml"},
			{"id":4,"name":"Deploy (nested)","path":"other/deploy.yml"}
		]}`)
	}), Options{})

	tests := []struct {
		arg     string
		wantID  int64
		wantErr string
	}{
		// A file name wins over another workflow's display name.
		{arg: "ci.yml", wantID: 2},
		{arg: ".github/workflows/deploy.yml", wantID: 3},
		{arg: "deploy.yml", wantErr: "matches 2 workflows (.github/workflows/deploy.yml, other/deploy.yml); use the full path instead"},
	}
	for _, tt := range tests {
		got, err := c.FindWorkflow(context.Background(), tt.arg)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("FindWorkflow(%q) error = %v, want it to contain %q", tt.arg, err, tt.wantErr)
			}
			continue
		}
		if err != nil || got.ID != tt.wantID {
			t.Errorf("FindWorkflow(%q) = %d, %v; want %d", tt.arg, got.ID, err, tt.wantID)
		}
	}
}

func TestListJobsFollowsPagination(t *testing.T) {
	const pages = 3
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == 0 {
			page = 1
		}
		if page < pages {
			// GitHub sends absolute URLs; the client must follow them as is.
			next := fmt.Sprintf("https://api.github.com/repositories/27193779/actions/runs/1/jobs?filter=all&per_page=100&page=%d", page+1)
			w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next", <https://api.github.com/x?page=%d>; rel="last"`, next, pages))
		}
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"total_count":%d,"jobs":[{"id":%d},{"id":%d}]}`, 2*pages, 2*page-1, 2*page))
	}), Options{})

	jobs, err := c.ListJobs(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2*pages {
		t.Fatalf("got %d jobs, want %d", len(jobs), 2*pages)
	}
	for i, j := range jobs {
		if j.ID != int64(i+1) {
			t.Fatalf("job %d has ID %d, want %d", i, j.ID, i+1)
		}
	}
	if c.Requests() != pages {
		t.Errorf("made %d requests, want %d", c.Requests(), pages)
	}
}

func TestPaginationLoopIsAnError(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<https://api.github.com/repos/nodejs/node/actions/runs/1/jobs?filter=all&per_page=100&page=2>; rel="next"`)
		writeJSON(w, http.StatusOK, `{"jobs":[{"id":1}]}`)
	}), Options{})

	_, err := c.ListJobs(context.Background(), 1)
	if err == nil || !strings.Contains(err.Error(), "pagination loop") {
		t.Fatalf("error = %v, want a pagination loop error", err)
	}
	if c.Requests() != 2 {
		t.Errorf("made %d requests, want 2", c.Requests())
	}
}

// runList simulates the run list endpoint over a fixed set of creation
// times, including GitHub's cap on results per filtered query.
type runList struct {
	t       *testing.T
	cap     int
	created []time.Time // run i has ID i+1

	mu      sync.Mutex
	queries int
	// leaves are the windows that were listed in full, not split.
	leaves [][2]time.Time
}

func (s *runList) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries++

	q := r.URL.Query()
	from, to, ok := strings.Cut(q.Get("created"), "..")
	since, err1 := time.Parse(time.RFC3339, from)
	until, err2 := time.Parse(time.RFC3339, to)
	if !ok || err1 != nil || err2 != nil {
		s.t.Errorf("bad created range %q", q.Get("created"))
		w.WriteHeader(http.StatusTeapot)
		return
	}

	var match []string
	for i := len(s.created) - 1; i >= 0; i-- { // newest first
		c := s.created[i]
		if !c.Before(since) && !c.After(until) {
			match = append(match, fmt.Sprintf(`{"id":%d,"created_at":%q}`, i+1, c.Format(time.RFC3339)))
		}
	}
	total := len(match)
	match = match[:min(len(match), s.cap)]

	page, _ := strconv.Atoi(q.Get("page"))
	if page == 0 {
		page = 1
		if total <= s.cap {
			s.leaves = append(s.leaves, [2]time.Time{since, until})
		}
	}
	const perPage = 100
	start, end := min((page-1)*perPage, len(match)), min(page*perPage, len(match))
	if end < len(match) {
		next := *r.URL
		next.Scheme, next.Host = "https", "api.github.com"
		v := next.Query()
		v.Set("page", strconv.Itoa(page+1))
		next.RawQuery = v.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next"`, next.String()))
	}
	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"total_count":%d,"workflow_runs":[%s]}`,
		total, strings.Join(match[start:end], ",")))
}

// checkAllRunsOnceNewestFirst fails unless runs holds every simulated run
// exactly once, newest first.
func checkAllRunsOnceNewestFirst(t *testing.T, sim *runList, runs []Run) {
	t.Helper()
	if len(runs) != len(sim.created) {
		t.Fatalf("got %d runs, want %d", len(runs), len(sim.created))
	}
	for i, r := range runs {
		if want := int64(len(sim.created) - i); r.ID != want {
			t.Fatalf("run %d has ID %d, want %d (all runs, newest first, no duplicates)", i, r.ID, want)
		}
	}
}

func TestListRunsSplitsWindowsOverTheCap(t *testing.T) {
	since := t0.Add(-10 * 24 * time.Hour)
	sim := &runList{t: t, cap: 1000}
	// 2,500 runs over ten days: well over the cap for the whole window, so
	// it has to be split at least twice.
	for i := range 2500 {
		sim.created = append(sim.created, since.Add(time.Duration(i)*345*time.Second))
	}
	var warnings []string
	c := newTestClient(t, sim, Options{OnWarning: func(m string) { warnings = append(warnings, m) }})

	runs, totals, err := collectRuns(context.Background(), c, RunsQuery{Since: since, Until: t0})
	if err != nil {
		t.Fatal(err)
	}
	checkAllRunsOnceNewestFirst(t, sim, runs)
	for _, total := range totals {
		if total != 2500 {
			t.Fatalf("page totals = %v, want 2500 on every page", totals)
		}
	}
	if len(warnings) != 0 {
		t.Errorf("unexpected warnings: %v", warnings)
	}
	// 2,500 runs need at least 25 pages, plus one discarded first page per
	// split. Fetching far more would mean the split is wasteful.
	if sim.queries > 40 {
		t.Errorf("made %d requests, want at most 40", sim.queries)
	}
}

func TestListRunsSplitHalvesTileTheWindow(t *testing.T) {
	// One run every second, with a cap of 10, forces many nested splits
	// and puts a run on every split boundary.
	since := t0
	until := t0.Add(199 * time.Second)
	sim := &runList{t: t, cap: 10}
	for i := range 200 {
		sim.created = append(sim.created, since.Add(time.Duration(i)*time.Second))
	}
	c := newTestClient(t, sim, Options{})
	c.runCap = sim.cap

	runs, _, err := collectRuns(context.Background(), c, RunsQuery{Since: since, Until: until})
	if err != nil {
		t.Fatal(err)
	}
	checkAllRunsOnceNewestFirst(t, sim, runs)

	// The windows listed in full must cover [since, until] with no gap and
	// no overlap. Deduplication would hide an overlap in the runs alone.
	leaves := slices.Clone(sim.leaves)
	slices.SortFunc(leaves, func(a, b [2]time.Time) int { return a[0].Compare(b[0]) })
	next := since
	for _, l := range leaves {
		if !l[0].Equal(next) {
			t.Fatalf("window starting %s follows one ending %s: want it to start at %s",
				l[0].Format(time.TimeOnly), next.Add(-time.Second).Format(time.TimeOnly), next.Format(time.TimeOnly))
		}
		next = l[1].Add(time.Second)
	}
	if !next.Add(-time.Second).Equal(until) {
		t.Fatalf("windows end at %s, want %s", next.Add(-time.Second), until)
	}
}

func TestListRunsWarnsWhenOneSecondHoldsTooMany(t *testing.T) {
	sim := &runList{t: t, cap: 1000}
	for range 1001 {
		sim.created = append(sim.created, t0)
	}
	var warnings []string
	c := newTestClient(t, sim, Options{OnWarning: func(m string) { warnings = append(warnings, m) }})

	runs, _, err := collectRuns(context.Background(), c, RunsQuery{Since: t0.Add(-time.Hour), Until: t0})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1000 {
		t.Errorf("got %d runs, want the 1000 GitHub returns", len(runs))
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "1001 runs were created at") {
		t.Errorf("warnings = %q, want one about the 1001 runs", warnings)
	}
}

func TestListRunsStopsOnVisitError(t *testing.T) {
	sim := &runList{t: t, cap: 1000}
	for i := range 250 {
		sim.created = append(sim.created, t0.Add(time.Duration(i)*time.Second))
	}
	c := newTestClient(t, sim, Options{})

	stop := errors.New("disk full")
	pages := 0
	err := c.ListRuns(context.Background(), RunsQuery{Since: t0, Until: t0.Add(time.Hour)}, func(RunsPage) error {
		pages++
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("error = %v, want the visit error", err)
	}
	if pages != 1 || sim.queries != 1 {
		t.Errorf("visited %d pages with %d requests, want 1 and 1", pages, sim.queries)
	}
}

func TestListRunsStopsWhenCancelledBetweenPages(t *testing.T) {
	sim := &runList{t: t, cap: 1000}
	for i := range 250 {
		sim.created = append(sim.created, t0.Add(time.Duration(i)*time.Second))
	}
	c := newTestClient(t, sim, Options{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := c.ListRuns(ctx, RunsQuery{Since: t0, Until: t0.Add(time.Hour)}, func(RunsPage) error {
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if sim.queries != 1 {
		t.Errorf("made %d requests after cancelling, want 1 in total", sim.queries)
	}
}

func TestListRunsRejectsInvertedWindow(t *testing.T) {
	c := New(nil, nodeRepo, Options{})
	err := c.ListRuns(context.Background(), RunsQuery{Since: t0, Until: t0.Add(-time.Second)}, func(RunsPage) error { return nil })
	if err == nil {
		t.Fatal("ListRuns() with Until before Since succeeded, want an error")
	}
}

func TestListRunsPassesEachRunOnce(t *testing.T) {
	// A run created while the list is paged pushes the others down, so the
	// last run of page 1 shows up again at the top of page 2.
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", `<https://api.github.com/repos/nodejs/node/actions/runs?page=2>; rel="next"`)
			writeJSON(w, http.StatusOK, `{"total_count":3,"workflow_runs":[{"id":3},{"id":2}]}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"total_count":3,"workflow_runs":[{"id":2},{"id":1}]}`)
	}), Options{})

	runs, _, err := collectRuns(context.Background(), c, RunsQuery{Since: t0, Until: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, r := range runs {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, []int64{3, 2, 1}) {
		t.Errorf("run IDs = %v, want [3 2 1]", ids)
	}
}
