package ghapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
)

const runsPath = "/repos/nodejs/node/actions/runs"

func TestListRunsDecodesRecordedRuns(t *testing.T) {
	var gotAuth string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !checkRequest(t, w, r, "/repos/nodejs/node/actions/workflows/195165314/runs",
			"created=2026-12-03T16%3A00%3A00Z..2026-12-03T16%3A30%3A00Z&exclude_pull_requests=true&per_page=100") {
			return
		}
		gotAuth = r.Header.Get("Authorization")
		serveFile(t, w, "runs.json")
	}), Options{})

	since := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	until := time.Date(2026, 12, 3, 16, 30, 0, 0, time.UTC)
	runs, pages, complete, err := collectRuns(context.Background(), c, RunsQuery{WorkflowID: 195165314, Since: since, Until: until})
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "token "+testToken {
		t.Errorf("Authorization = %q, want the gh token", gotAuth)
	}
	if len(runs) != 7 || len(pages) != 1 || !complete {
		t.Fatalf("got %d runs in %d pages, complete = %v; want 7 in 1, complete", len(runs), len(pages), complete)
	}
	p := pages[0]
	if !p.Since.Equal(since) || !p.Until.Equal(until) || !p.Reached.Equal(runs[len(runs)-1].CreatedAt) {
		t.Errorf("page window = %s..%s reached %s, want %s..%s reached the oldest run",
			p.Since, p.Until, p.Reached, since, until)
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
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if checkRequest(t, w, r, runsPath,
			"created=2026-12-03T10%3A00%3A00Z..2026-12-03T10%3A30%3A00Z&exclude_pull_requests=true&per_page=100") {
			writeJSON(w, http.StatusOK, `{"total_count":0,"workflow_runs":[]}`)
		}
	}), Options{})

	plus2 := time.FixedZone("UTC+2", 2*60*60)
	_, pages, _, err := collectRuns(context.Background(), c, RunsQuery{
		Since: time.Date(2026, 12, 3, 12, 0, 0, 750_000_000, plus2),
		Until: time.Date(2026, 12, 3, 12, 30, 0, 250_000_000, plus2),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 0 {
		t.Errorf("visit called %d times for an empty window, want 0", len(pages))
	}
}

func TestListRunsValidatesWindow(t *testing.T) {
	c := newClient(nil, nodeRepo, Options{})
	noop := func(RunsPage) error { return nil }
	for _, q := range []RunsQuery{
		{},
		{Since: t0},
		{Until: t0},
		{Since: t0, Until: t0.Add(-time.Second)},
	} {
		if _, err := c.ListRuns(context.Background(), q, noop); err == nil {
			t.Errorf("ListRuns(%+v) succeeded, want an error", q)
		}
	}
}

func TestRunsPageProgress(t *testing.T) {
	p := RunsPage{Since: t0, Until: t0.Add(100 * time.Second)}
	for reached, want := range map[time.Duration]float64{100: 0, 75: 0.25, 0: 1, -5: 1, 120: 0} {
		p.Reached = t0.Add(reached * time.Second)
		if got := p.Progress(); got != want {
			t.Errorf("Progress() reached at +%ds = %v, want %v", reached, got, want)
		}
	}
	if got := (RunsPage{Since: t0, Until: t0, Reached: t0}).Progress(); got != 1 {
		t.Errorf("Progress() of a one-second window = %v, want 1", got)
	}
}

func TestListJobsDecodesRecordedRerun(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if checkRequest(t, w, r, "/repos/nodejs/node/actions/runs/47149039495/jobs", "filter=all&per_page=100") {
			serveFile(t, w, "jobs.json")
		}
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

func TestListJobsDropsDuplicates(t *testing.T) {
	// A job created while paging pushes the last job of page 1 onto page 2.
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", `<https://api.github.com/repos/nodejs/node/actions/runs/1/jobs?filter=all&per_page=100&page=2>; rel="next"`)
			writeJSON(w, http.StatusOK, `{"jobs":[{"id":1},{"id":2}]}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"jobs":[{"id":2},{"id":3}]}`)
	}), Options{})

	jobs, err := c.ListJobs(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, j := range jobs {
		ids = append(ids, j.ID)
	}
	if !slices.Equal(ids, []int64{1, 2, 3}) {
		t.Errorf("job IDs = %v, want [1 2 3]", ids)
	}
}

// jobsServer serves a run of total jobs, numbered from 1, at the page size
// each request asks for. fail picks the requests to answer with status
// instead. It records the per_page and page of every request.
type jobsServer struct {
	t      *testing.T
	total  int
	fail   func(perPage, page int) bool
	status int
	// overlap repeats the last job of the previous page at the top of every
	// page but the first, as when a job is created while paging.
	overlap bool

	mu       sync.Mutex
	requests []string
}

func (s *jobsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page == 0 {
		page = 1
	}
	s.mu.Lock()
	s.requests = append(s.requests, fmt.Sprintf("%d/%d", perPage, page))
	s.mu.Unlock()
	if perPage <= 0 {
		s.t.Errorf("request without per_page: %s", r.URL)
		w.WriteHeader(http.StatusTeapot)
		return
	}
	if s.fail(perPage, page) {
		writeJSON(w, s.status, `{"message":"Server Error"}`)
		return
	}

	first := (page-1)*perPage + 1
	last := min(page*perPage, s.total)
	if s.overlap && page > 1 {
		first--
	}
	ids := make([]string, 0, last-first+1)
	for id := first; id <= last; id++ {
		ids = append(ids, fmt.Sprintf(`{"id":%d}`, id))
	}
	if last < s.total {
		w.Header().Set("Link", fmt.Sprintf(
			`<https://api.github.com/repositories/27193779/actions/runs/1/jobs?filter=all&per_page=%d&page=%d>; rel="next"`,
			perPage, page+1))
	}
	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"total_count":%d,"jobs":[%s]}`, s.total, strings.Join(ids, ",")))
}

func (s *jobsServer) log() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func TestListJobsFallsBackToSmallerPages(t *testing.T) {
	// containerd run 47182269907 in December 2026: 176 jobs, and page 2 at
	// 100 per page fails with a 502 every time.
	srv := &jobsServer{
		t:       t,
		total:   176,
		fail:    func(perPage, page int) bool { return perPage == 100 && page == 2 },
		status:  http.StatusBadGateway,
		overlap: true,
	}
	clock := &fakeClock{now: t0}
	c := newTestClient(t, srv, Options{}, clock)

	jobs, err := c.ListJobs(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 176 {
		t.Fatalf("got %d jobs, want 176", len(jobs))
	}
	for i, j := range jobs {
		if j.ID != int64(i+1) {
			t.Fatalf("job %d has ID %d, want %d", i, j.ID, i+1)
		}
	}

	want := []string{"100/1", "100/2", "100/2", "100/2", "100/2", "100/2", "100/2", "50/1", "50/2", "50/3", "50/4"}
	if got := srv.log(); !slices.Equal(got, want) {
		t.Errorf("requests (per_page/page) = %v, want %v", got, want)
	}
	// The retries of the failing page are unchanged; the fallback adds no
	// wait of its own.
	wantSleeps := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}
	if got := clock.sleeps(); !slices.Equal(got, wantSleeps) {
		t.Errorf("slept %v, want %v", got, wantSleeps)
	}
}

func TestListJobsFallbackFailsAtEverySize(t *testing.T) {
	srv := &jobsServer{
		t:      t,
		total:  176,
		fail:   func(perPage, page int) bool { return page == 2 },
		status: http.StatusBadGateway,
	}
	clock := &fakeClock{now: t0}
	c := newTestClient(t, srv, Options{MaxRetries: 1}, clock)

	jobs, err := c.ListJobs(context.Background(), 1)
	if err == nil || jobs != nil {
		t.Fatalf("ListJobs() = %d jobs, %v; want no jobs and an error", len(jobs), err)
	}
	if want := "listing jobs of run 1: HTTP 502"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want it to contain %q", err, want)
	}
	var httpErr *api.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadGateway {
		t.Errorf("error = %v, want an *api.HTTPError with status 502", err)
	}
	if !strings.Contains(err.Error(), "per_page=25") {
		t.Errorf("error = %v, want the error from the smallest page size", err)
	}

	want := []string{"100/1", "100/2", "100/2", "50/1", "50/2", "50/2", "25/1", "25/2", "25/2"}
	if got := srv.log(); !slices.Equal(got, want) {
		t.Errorf("requests (per_page/page) = %v, want %v", got, want)
	}
	if got := len(clock.sleeps()); got != 3 {
		t.Errorf("slept %d times, want one retry per page size", got)
	}
}

func TestListJobsDoesNotFallBackOnClientErrors(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusUnprocessableEntity} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			srv := &jobsServer{
				t:      t,
				total:  176,
				fail:   func(perPage, page int) bool { return page == 2 },
				status: status,
			}
			c := newTestClient(t, srv, Options{})

			if _, err := c.ListJobs(context.Background(), 1); err == nil {
				t.Fatal("ListJobs() succeeded, want an error")
			}
			if got, want := srv.log(), []string{"100/1", "100/2"}; !slices.Equal(got, want) {
				t.Errorf("requests (per_page/page) = %v, want %v", got, want)
			}
		})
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

func TestErrorKinds(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		want      error
		notWant   error
		wantInMsg string
	}{
		{name: "missing run", status: http.StatusNotFound, body: `{"message":"Not Found"}`,
			want: ErrNotFound, notWant: ErrForbidden, wantInMsg: "listing jobs of run 7: HTTP 404: Not Found"},
		{name: "no permission", status: http.StatusForbidden, body: `{"message":"Resource not accessible by integration"}`,
			want: ErrForbidden, notWant: ErrNotFound, wantInMsg: "HTTP 403: Resource not accessible by integration"},
		{name: "rate limit that never cleared", status: http.StatusForbidden, body: secondary,
			notWant: ErrForbidden, wantInMsg: "secondary rate limit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, tt.status, tt.body)
			}), Options{MaxRetries: 1})

			_, err := c.ListJobs(context.Background(), 7)
			if err == nil || !strings.Contains(err.Error(), tt.wantInMsg) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantInMsg)
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("errors.Is(%v, %v) = false", err, tt.want)
			}
			if errors.Is(err, tt.notWant) {
				t.Errorf("errors.Is(%v, %v) = true", err, tt.notWant)
			}
		})
	}
}

// statusRequester returns a response with the given status and no error, as
// a requester other than go-gh's might.
type statusRequester struct{ status int }

func (s statusRequester) RequestWithContext(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, _ := http.NewRequestWithContext(ctx, method, "https://api.github.com/"+path, body)
	return &http.Response{
		StatusCode: s.status,
		Status:     http.StatusText(s.status),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"message":"Not Found","jobs":[{"id":1}]}`)),
		Request:    req,
	}, nil
}

func TestNon2xxResponseIsAnErrorWhateverTheRequester(t *testing.T) {
	c := newClient(statusRequester{http.StatusNotFound}, nodeRepo, Options{})
	jobs, err := c.ListJobs(context.Background(), 1)
	if !errors.Is(err, ErrNotFound) || jobs != nil {
		t.Fatalf("ListJobs() = %v, %v; want no jobs and ErrNotFound", jobs, err)
	}
}

func TestFindWorkflowRecorded(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if checkRequest(t, w, r, "/repos/nodejs/node/actions/workflows", "per_page=100") {
			serveFile(t, w, "workflows.json")
		}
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
		{arg: "nope", wantErr: `no workflow matches "nope" in nodejs/node`},
	}
	for _, tt := range tests {
		got, err := c.FindWorkflow(context.Background(), tt.arg)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("FindWorkflow(%q) error = %v, want it to contain %q", tt.arg, err, tt.wantErr)
			}
			if strings.HasPrefix(tt.wantErr, "matches") && !strings.HasSuffix(err.Error(), "; use the file name instead") {
				t.Errorf("FindWorkflow(%q) error = %v, want a hint to use the file name", tt.arg, err)
			}
			continue
		}
		if err != nil || got.ID != tt.wantID {
			t.Errorf("FindWorkflow(%q) = %d, %v; want %d", tt.arg, got.ID, err, tt.wantID)
		}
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
		// The ID, and the name ignoring case when nothing matches exactly.
		{arg: "3", wantID: 3},
		{arg: "ci", wantID: 2},
		{arg: "DEPLOY", wantID: 3},
		{arg: "deploy (NESTED)", wantID: 4},
		// A file name ignoring case wins over another workflow's name: CI.YML
		// is ci.yml, not the workflow named "ci.yml".
		{arg: "CI.YML", wantID: 2},
		{arg: "DEPLOY.YML", wantErr: "matches 2 workflows (.github/workflows/deploy.yml, other/deploy.yml); use the full path instead"},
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

func TestFindWorkflowByIDAndIgnoringCase(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, `{"total_count":5,"workflows":[
			{"id":10,"name":"Build","path":".github/workflows/a.yml"},
			{"id":11,"name":"build","path":".github/workflows/b.yml"},
			{"id":12,"name":"BUILD","path":".github/workflows/c.yml"},
			{"id":13,"name":"Lint","path":".github/workflows/lint.yml"},
			{"id":14,"name":"13","path":".github/workflows/d.yml"}
		]}`)
	}), Options{})

	tests := []struct {
		arg     string
		wantID  int64
		wantErr string
	}{
		// An exact name wins over the same name in another case.
		{arg: "build", wantID: 11},
		{arg: "Build", wantID: 10},
		{arg: "bUILD", wantErr: "matches 3 workflows (.github/workflows/a.yml, .github/workflows/b.yml, .github/workflows/c.yml); use the file name instead"},
		// A workflow named "13" wins over the workflow whose ID is 13.
		{arg: "13", wantID: 14},
		{arg: "14", wantID: 14},
		{arg: "lint", wantID: 13},
		{arg: "013", wantErr: `no workflow matches "013"`},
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

// simRun is one run in the simulated run list.
type simRun struct {
	id      int64
	created time.Time
}

// runList simulates the repository's run list endpoint, including GitHub's
// limits: at most cap runs per query, and a total_count that stops at
// totalCap.
type runList struct {
	t        *testing.T
	cap      int
	totalCap int

	mu   sync.Mutex
	runs []simRun
	// afterPage, if set, runs after each response, for example to create
	// runs while the client is paging.
	afterPage func(s *runList)
	// queries counts first-page requests; pages counts all requests.
	queries, pages int
}

func newRunList(t *testing.T, cap int) *runList {
	return &runList{t: t, cap: cap, totalCap: 2500}
}

// add appends a run created at the given time and returns its ID.
func (s *runList) add(created time.Time) int64 {
	id := int64(len(s.runs) + 1)
	s.runs = append(s.runs, simRun{id, created})
	return id
}

func (s *runList) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pages++

	q := r.URL.Query()
	from, to, ok := strings.Cut(q.Get("created"), "..")
	since, err1 := time.Parse(time.RFC3339, from)
	until, err2 := time.Parse(time.RFC3339, to)
	if r.URL.Path != runsPath || !ok || err1 != nil || err2 != nil ||
		q.Get("per_page") != "100" || q.Get("exclude_pull_requests") != "true" {
		s.t.Errorf("unexpected request %s", r.URL)
		w.WriteHeader(http.StatusTeapot)
		return
	}

	var match []simRun
	for _, run := range s.runs {
		if !run.created.Before(since) && !run.created.After(until) {
			match = append(match, run)
		}
	}
	// Newest first, as GitHub sorts them.
	slices.SortStableFunc(match, func(a, b simRun) int {
		if c := b.created.Compare(a.created); c != 0 {
			return c
		}
		return int(b.id - a.id)
	})
	total := min(len(match), s.totalCap)
	match = match[:min(len(match), s.cap)]

	page, _ := strconv.Atoi(q.Get("page"))
	if page == 0 {
		page = 1
		s.queries++
	}
	const perPage = 100
	if (page-1)*perPage >= s.cap {
		// Past the cap GitHub answers with an empty page and a count of 0.
		writeJSON(w, http.StatusOK, `{"total_count":0,"workflow_runs":[]}`)
		return
	}
	start, end := min((page-1)*perPage, len(match)), min(page*perPage, len(match))
	// The last page within the cap still links to the next one when more
	// runs match, as GitHub's does.
	if end < len(match) || (end == s.cap && total > s.cap) {
		next := *r.URL
		next.Scheme, next.Host = "https", "api.github.com"
		v := next.Query()
		v.Set("page", strconv.Itoa(page+1))
		next.RawQuery = v.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next"`, next.String()))
	}
	items := make([]string, 0, end-start)
	for _, run := range match[start:end] {
		items = append(items, fmt.Sprintf(`{"id":%d,"created_at":%q}`, run.id, run.created.Format(time.RFC3339)))
	}
	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"total_count":%d,"workflow_runs":[%s]}`, total, strings.Join(items, ",")))

	if s.afterPage != nil {
		s.afterPage(s)
	}
}

// wantRuns fails unless runs holds exactly the runs with the given IDs,
// newest first.
func (s *runList) wantRuns(t *testing.T, runs []Run, ids []int64) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	created := map[int64]time.Time{}
	for _, run := range s.runs {
		created[run.id] = run.created
	}
	got := map[int64]bool{}
	for i, r := range runs {
		if got[r.ID] {
			t.Fatalf("run %d listed twice", r.ID)
		}
		got[r.ID] = true
		if i > 0 && created[r.ID].After(created[runs[i-1].ID]) {
			t.Fatalf("run %d is newer than run %d before it", r.ID, runs[i-1].ID)
		}
	}
	for _, id := range ids {
		if !got[id] {
			t.Errorf("run %d missing", id)
		}
	}
	if len(runs) != len(ids) {
		t.Errorf("got %d runs, want %d", len(runs), len(ids))
	}
}

func (s *runList) allIDs() []int64 {
	ids := make([]int64, 0, len(s.runs))
	for _, run := range s.runs {
		ids = append(ids, run.id)
	}
	return ids
}

func TestListRunsBeyondTheCap(t *testing.T) {
	since := t0.Add(-10 * 24 * time.Hour)
	sim := newRunList(t, 1000)
	// 2,500 runs over ten days, more than two queries can return.
	for i := range 2500 {
		sim.add(since.Add(time.Duration(i) * 345 * time.Second))
	}
	var warnings []string
	c := newTestClient(t, sim, Options{OnWarning: func(m string) { warnings = append(warnings, m) }})

	runs, pages, complete, err := collectRuns(context.Background(), c, RunsQuery{Since: since, Until: t0})
	if err != nil {
		t.Fatal(err)
	}
	sim.wantRuns(t, runs, sim.allIDs())
	if len(warnings) != 0 || !complete {
		t.Errorf("complete = %v with warnings %v; want a complete listing and none", complete, warnings)
	}
	// 25 pages hold 2,500 runs. Each query that hits the cap costs an empty
	// page past it, and each new query re-reads the oldest second seen,
	// which can cost one more page.
	if sim.pages > 30 {
		t.Errorf("made %d requests, want at most 30", sim.pages)
	}
	for i := 1; i < len(pages); i++ {
		if pages[i].Progress() < pages[i-1].Progress() {
			t.Fatalf("progress went back from %v to %v", pages[i-1].Progress(), pages[i].Progress())
		}
	}
	if last := pages[len(pages)-1].Progress(); last < 0.999 {
		t.Errorf("final progress = %v, want about 1", last)
	}
}

func TestListRunsWithManyQueries(t *testing.T) {
	// Three runs a second with a cap of 10 takes many queries, each ending
	// partway through a second that the next query must list again.
	sim := newRunList(t, 10)
	sim.totalCap = 25
	for i := range 300 {
		sim.add(t0.Add(time.Duration(i/3) * time.Second))
	}
	c := newTestClient(t, sim, Options{})
	c.runCap = sim.cap

	runs, _, complete, err := collectRuns(context.Background(), c, RunsQuery{Since: t0, Until: t0.Add(99 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	sim.wantRuns(t, runs, sim.allIDs())
	if !complete {
		t.Error("listing reported incomplete, want complete")
	}
}

func TestListRunsKeepsRunsPushedDownByNewOnes(t *testing.T) {
	// Syncing up to now: runs created while the client pages push the
	// oldest runs of the window past the 1,000-run cap.
	sim := newRunList(t, 1000)
	for i := range 995 {
		sim.add(t0.Add(time.Duration(i) * time.Second))
	}
	original := sim.allIDs()
	added := false
	sim.afterPage = func(s *runList) {
		if !added {
			added = true
			for i := range 10 {
				s.add(t0.Add(time.Hour + time.Duration(i)*time.Second))
			}
		}
	}
	c := newTestClient(t, sim, Options{})

	runs, _, complete, err := collectRuns(context.Background(), c, RunsQuery{Since: t0, Until: t0.Add(2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]bool{}
	for _, r := range runs {
		got[r.ID] = true
	}
	for _, id := range original {
		if !got[id] {
			t.Fatalf("run %d was lost", id)
		}
	}
	if !complete {
		t.Error("listing reported incomplete, want complete")
	}
}

func TestListRunsWarnsWhenOneSecondHoldsTooMany(t *testing.T) {
	sim := newRunList(t, 1000)
	for range 1001 {
		sim.add(t0)
	}
	var older []int64
	for i := range 5 {
		older = append(older, sim.add(t0.Add(-time.Duration(i+1)*time.Minute)))
	}
	var warnings []string
	c := newTestClient(t, sim, Options{OnWarning: func(m string) { warnings = append(warnings, m) }})

	runs, _, complete, err := collectRuns(context.Background(), c, RunsQuery{Since: t0.Add(-time.Hour), Until: t0})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1005 {
		t.Errorf("got %d runs, want the 1000 GitHub returns for %s plus 5 older ones", len(runs), t0)
	}
	got := map[int64]bool{}
	for _, r := range runs {
		got[r.ID] = true
	}
	for _, id := range older {
		if !got[id] {
			t.Errorf("older run %d missing: the listing stopped at the crowded second", id)
		}
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "more than 1000 runs were created at 2026-12-03T12:00:00Z; only the newest 1000") {
		t.Errorf("warnings = %q, want one about the crowded second", warnings)
	}
	if complete {
		t.Error("listing reported complete, but the crowded second was cut short")
	}
}

func TestListRunsExactlyTheCapInOneQuery(t *testing.T) {
	sim := newRunList(t, 1000)
	for range 1000 {
		sim.add(t0)
	}
	var warnings []string
	c := newTestClient(t, sim, Options{OnWarning: func(m string) { warnings = append(warnings, m) }})

	runs, _, complete, err := collectRuns(context.Background(), c, RunsQuery{Since: t0, Until: t0})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1000 || sim.queries != 1 || len(warnings) != 0 || !complete {
		t.Errorf("got %d runs in %d queries with warnings %q, complete = %v; want 1000 in 1, none and complete",
			len(runs), sim.queries, warnings, complete)
	}
}

func TestListRunsEmptyRequeryIsIncomplete(t *testing.T) {
	since := t0.Add(-10 * 24 * time.Hour)
	sim := newRunList(t, 1000)
	for i := range 2500 {
		sim.add(since.Add(time.Duration(i) * 345 * time.Second))
	}
	// GitHub answers every query after the first with nothing, though each
	// covers a second the first query returned runs from.
	until := t0.Format(time.RFC3339)
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Query().Get("created"), ".."+until) {
			writeJSON(w, http.StatusOK, `{"total_count":0,"workflow_runs":[]}`)
			return
		}
		sim.ServeHTTP(w, r)
	}), Options{})

	runs, _, complete, err := collectRuns(context.Background(), c, RunsQuery{Since: since, Until: t0})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1000 || complete {
		t.Errorf("got %d runs, complete = %v; want the first query's 1000 and an incomplete listing", len(runs), complete)
	}
}

func TestListRunsDeletionWhilePagingIsIncomplete(t *testing.T) {
	sim := newRunList(t, 1000)
	for i := range 250 {
		sim.add(t0.Add(time.Duration(i) * time.Minute))
	}
	// Deleting a run on the first page after it is read shifts the run
	// that would have started page 2 onto page 1.
	deleted := false
	sim.afterPage = func(s *runList) {
		if !deleted {
			deleted = true
			s.runs = slices.DeleteFunc(s.runs, func(r simRun) bool { return r.id == 240 })
		}
	}
	c := newTestClient(t, sim, Options{})

	runs, _, complete, err := collectRuns(context.Background(), c, RunsQuery{Since: t0, Until: t0.Add(250 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]bool{}
	for _, r := range runs {
		got[r.ID] = true
	}
	if got[150] {
		t.Fatal("run 150 was listed; the deletion no longer hides a run, so this test checks nothing")
	}
	if complete {
		t.Error("listing reported complete, but run 150 was skipped")
	}
}

func TestListRunsCountAboveRunsUnderTheCap(t *testing.T) {
	// GitHub counts 5 runs but returns 3, all in one second and far below
	// the cap. That is not a crowded second, so there is no warning, but
	// the listing cannot be trusted to be complete.
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Query().Get("created"), ".."+t0.Format(time.RFC3339)) {
			at := t0.Format(time.RFC3339)
			writeJSON(w, http.StatusOK, fmt.Sprintf(`{"total_count":5,"workflow_runs":[
				{"id":3,"created_at":%[1]q},{"id":2,"created_at":%[1]q},{"id":1,"created_at":%[1]q}]}`, at))
			return
		}
		writeJSON(w, http.StatusOK, `{"total_count":0,"workflow_runs":[]}`)
	}), Options{OnWarning: func(m string) { t.Errorf("unexpected warning %q", m) }})

	runs, _, complete, err := collectRuns(context.Background(), c, RunsQuery{Since: t0.Add(-time.Hour), Until: t0})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 3 || complete {
		t.Errorf("got %d runs, complete = %v; want 3 and an incomplete listing", len(runs), complete)
	}
}

func TestListRunsStopsOnVisitError(t *testing.T) {
	sim := newRunList(t, 1000)
	for i := range 250 {
		sim.add(t0.Add(time.Duration(i) * time.Second))
	}
	c := newTestClient(t, sim, Options{})

	stop := errors.New("disk full")
	pages := 0
	_, err := c.ListRuns(context.Background(), RunsQuery{Since: t0, Until: t0.Add(time.Hour)}, func(RunsPage) error {
		pages++
		return stop
	})
	if err != stop {
		t.Fatalf("error = %v, want the visit error as is", err)
	}
	if pages != 1 || sim.pages != 1 {
		t.Errorf("visited %d pages with %d requests, want 1 and 1", pages, sim.pages)
	}
}

func TestListRunsStopsWhenCancelledBetweenPages(t *testing.T) {
	sim := newRunList(t, 1000)
	for i := range 250 {
		sim.add(t0.Add(time.Duration(i) * time.Second))
	}
	var waits []Wait
	c := newTestClient(t, sim, Options{OnWait: func(w Wait) { waits = append(waits, w) }})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := c.ListRuns(ctx, RunsQuery{Since: t0, Until: t0.Add(time.Hour)}, func(RunsPage) error {
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if sim.pages != 1 || len(waits) != 0 {
		t.Errorf("made %d requests and %d waits after cancelling, want 1 request and no waits", sim.pages, len(waits))
	}
}
