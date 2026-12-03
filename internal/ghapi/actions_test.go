package ghapi

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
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

	runs, err := c.ListRuns(context.Background(), RunsQuery{
		WorkflowID: 195165314,
		Since:      time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC),
		Until:      time.Date(2026, 12, 3, 16, 30, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}

	if want := "created=2026-12-03T16%3A00%3A00Z..2026-12-03T16%3A30%3A00Z&per_page=100"; gotQuery != want {
		t.Errorf("query = %s, want %s", gotQuery, want)
	}
	if gotAuth != "token "+testToken {
		t.Errorf("Authorization = %q, want the gh token", gotAuth)
	}
	if len(runs) != 7 {
		t.Fatalf("got %d runs, want 7", len(runs))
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
	for i := 1; i < len(runs); i++ {
		if runs[i].CreatedAt.After(runs[i-1].CreatedAt) {
			t.Fatalf("runs not sorted newest first at %d", i)
		}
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

func TestFindWorkflow(t *testing.T) {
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

// runList simulates the run list endpoint over a fixed set of creation
// times, including GitHub's cap of 1,000 results per filtered query.
type runList struct {
	t       *testing.T
	created []time.Time // run i has ID i+1
	queries int
}

func (s *runList) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.queries++
	q := r.URL.Query()
	from, to, ok := strings.Cut(q.Get("created"), "..")
	if !ok {
		s.t.Errorf("created = %q, want a range", q.Get("created"))
		w.WriteHeader(http.StatusTeapot)
		return
	}
	since, err1 := time.Parse(time.RFC3339, from)
	until, err2 := time.Parse(time.RFC3339, to)
	if err1 != nil || err2 != nil {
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
	match = match[:min(len(match), maxRunsPerQuery)]

	page, _ := strconv.Atoi(q.Get("page"))
	if page == 0 {
		page = 1
	}
	start, end := min((page-1)*100, len(match)), min(page*100, len(match))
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

func TestListRunsSplitsWindowsOverTheCap(t *testing.T) {
	since := t0.Add(-10 * 24 * time.Hour)
	sim := &runList{t: t}
	// 2,500 runs, one every 5 minutes and 45 seconds: well over the cap for
	// the whole window, so it has to be split at least twice.
	for i := range 2500 {
		sim.created = append(sim.created, since.Add(time.Duration(i)*345*time.Second))
	}
	var notes []string
	c := newTestClient(t, sim, Options{Notify: func(m string) { notes = append(notes, m) }})

	runs, err := c.ListRuns(context.Background(), RunsQuery{Since: since, Until: t0})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != len(sim.created) {
		t.Fatalf("got %d runs, want %d", len(runs), len(sim.created))
	}
	for i, r := range runs {
		if want := int64(len(sim.created) - i); r.ID != want {
			t.Fatalf("run %d has ID %d, want %d (all runs, newest first, no duplicates)", i, r.ID, want)
		}
	}
	if len(notes) != 0 {
		t.Errorf("unexpected notices: %v", notes)
	}
	// 2,500 runs need at least 25 pages, plus one discarded first page per
	// split. Fetching far more would mean the split is wasteful.
	if sim.queries > 40 {
		t.Errorf("made %d requests, want at most 40", sim.queries)
	}
}

func TestListRunsWarnsWhenOneSecondHoldsTooMany(t *testing.T) {
	sim := &runList{t: t}
	for range 1001 {
		sim.created = append(sim.created, t0)
	}
	var notes []string
	c := newTestClient(t, sim, Options{Notify: func(m string) { notes = append(notes, m) }})

	runs, err := c.ListRuns(context.Background(), RunsQuery{Since: t0.Add(-time.Hour), Until: t0})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != maxRunsPerQuery {
		t.Errorf("got %d runs, want the %d GitHub returns", len(runs), maxRunsPerQuery)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "1001 runs were created at") {
		t.Errorf("notices = %q, want one about the 1001 runs", notes)
	}
}

func TestListRunsRejectsInvertedWindow(t *testing.T) {
	c := New(nil, nodeRepo, Options{})
	if _, err := c.ListRuns(context.Background(), RunsQuery{Since: t0, Until: t0.Add(-time.Second)}); err == nil {
		t.Fatal("ListRuns() with Until before Since succeeded, want an error")
	}
}
