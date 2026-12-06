package cli

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cli/go-gh/v2/pkg/repository"

	"github.com/jjohnvu/gh-flaky/internal/ghapi"
	"github.com/jjohnvu/gh-flaky/internal/store"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// now is when every test invocation runs.
var now = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// fakeAPI serves runs and jobs from memory, filtered by the query as GitHub
// would, and records the requests made.
type fakeAPI struct {
	runs      []ghapi.Run
	jobs      map[int64][]ghapi.Job
	workflows []ghapi.Workflow
	listErr   error
	// incomplete reports the listing as incomplete.
	incomplete bool
	// onJobs, if set, runs before each jobs request.
	onJobs func(runID int64)
	// gone lists the runs whose jobs are not found, as for a run deleted
	// after it was listed.
	gone map[int64]bool
	// warn, if set, is passed to OnWarning after the listing's page is
	// processed, as a warning about a later page would be.
	warn string
	// wait, if set, is passed to OnWait before the second jobs request,
	// when the progress line is on screen.
	wait *ghapi.Wait

	opts     ghapi.Options
	queries  []ghapi.RunsQuery
	jobCalls []int64
}

func (f *fakeAPI) ListRuns(ctx context.Context, q ghapi.RunsQuery, visit func(ghapi.RunsPage) error) (bool, error) {
	f.queries = append(f.queries, q)
	if f.listErr != nil {
		return false, f.listErr
	}
	var page []ghapi.Run
	for _, r := range f.runs {
		if r.CreatedAt.Before(q.Since) || r.CreatedAt.After(q.Until) {
			continue
		}
		if q.WorkflowID != 0 && r.WorkflowID != q.WorkflowID {
			continue
		}
		page = append(page, r)
	}
	slices.SortFunc(page, func(a, b ghapi.Run) int { return b.CreatedAt.Compare(a.CreatedAt) })
	if len(page) > 0 {
		err := visit(ghapi.RunsPage{Runs: page, Since: q.Since, Until: q.Until, Reached: page[len(page)-1].CreatedAt})
		if err != nil {
			return false, err
		}
	}
	if f.warn != "" {
		f.opts.OnWarning(f.warn)
	}
	return !f.incomplete, nil
}

func (f *fakeAPI) ListJobs(ctx context.Context, runID int64) ([]ghapi.Job, error) {
	f.jobCalls = append(f.jobCalls, runID)
	if f.wait != nil && len(f.jobCalls) == 2 {
		f.opts.OnWait(*f.wait)
	}
	if f.onJobs != nil {
		f.onJobs(runID)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.gone[runID] {
		return nil, fmt.Errorf("listing jobs of run %d: %w", runID, ghapi.ErrNotFound)
	}
	return f.jobs[runID], nil
}

func (f *fakeAPI) FindWorkflow(ctx context.Context, arg string) (ghapi.Workflow, error) {
	if err := ctx.Err(); err != nil {
		return ghapi.Workflow{}, err
	}
	for _, w := range f.workflows {
		if arg == w.Path || arg == filepath.Base(w.Path) || arg == w.Name {
			return w, nil
		}
	}
	return ghapi.Workflow{}, fmt.Errorf("no workflow matches %q", arg)
}

// testDeps returns dependencies around api with a cache in a temporary
// directory, a fixed clock, and no terminals. gh's configuration is an
// empty directory, so the user's own does not change the results.
func testDeps(t *testing.T, api *fakeAPI) deps {
	t.Helper()
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	cache := filepath.Join(t.TempDir(), "cache.db")
	return deps{
		resolveRepo: currentRepo,
		newAPI: func(_ repository.Repository, o ghapi.Options) (githubAPI, error) {
			api.opts = o
			return api, nil
		},
		cachePath:   func() (string, error) { return cache, nil },
		now:         func() time.Time { return now },
		width:       120,
		stderrWidth: 120,
	}
}

var (
	testWorkflow = ghapi.Workflow{ID: 1, Name: "Test", Path: ".github/workflows/test.yml"}
	lintWorkflow = ghapi.Workflow{ID: 2, Name: "Lint", Path: ".github/workflows/lint.yml"}
)

func ghRun(id int64, wf ghapi.Workflow, event, sha string, attempt int, created time.Time) ghapi.Run {
	return ghapi.Run{
		ID: id, Name: wf.Name, WorkflowID: wf.ID, Path: wf.Path, Event: event,
		HeadSHA: sha, HeadBranch: "main", RunAttempt: attempt,
		Status: "completed", Conclusion: "success",
		CreatedAt: created, UpdatedAt: created.Add(time.Hour),
		HTMLURL: fmt.Sprintf("https://github.com/octo/widgets/actions/runs/%d", id),
	}
}

func ghJob(id, runID int64, attempt int, name, conclusion string, started time.Time, d time.Duration) ghapi.Job {
	return ghapi.Job{
		ID: id, RunID: runID, RunAttempt: attempt, Name: name,
		Status: "completed", Conclusion: conclusion,
		StartedAt: started, CompletedAt: started.Add(d),
		HTMLURL: fmt.Sprintf("https://github.com/octo/widgets/actions/runs/%d/job/%d", runID, id),
	}
}

// scenario is a month of a small repository:
//
//   - run 101: "test" failed, then passed when the failed jobs were re-run;
//     "build" passed and was copied into attempt 2. test is flaky.
//   - run 102: everything passed.
//   - runs 103 and 104: "lint" failed on a push, and a new run on the same
//     commit passed. lint is flaky.
//   - run 105: "test" failed on a pull request and nothing passed after:
//     a real failure, not a flake.
//   - run 106: a flaky "test" 40 days ago, outside the default window.
func scenario() *fakeAPI {
	day := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }
	f := &fakeAPI{
		workflows: []ghapi.Workflow{testWorkflow, lintWorkflow},
		runs: []ghapi.Run{
			ghRun(101, testWorkflow, "push", "aaa", 2, day(10)),
			ghRun(102, testWorkflow, "push", "bbb", 1, day(9)),
			ghRun(103, lintWorkflow, "push", "ccc", 1, day(5)),
			ghRun(104, lintWorkflow, "push", "ccc", 1, day(5).Add(time.Hour)),
			ghRun(105, testWorkflow, "pull_request", "ddd", 1, day(2)),
			ghRun(106, testWorkflow, "push", "eee", 2, day(40)),
		},
	}
	// s is m after the start of day d.
	s := func(d int, m time.Duration) time.Time { return day(d).Add(m) }
	f.jobs = map[int64][]ghapi.Job{
		101: {
			ghJob(1011, 101, 1, "test", "failure", s(10, time.Minute), 10*time.Minute),
			ghJob(1012, 101, 1, "build", "success", s(10, time.Minute), 3*time.Minute),
			ghJob(1013, 101, 2, "test", "success", s(10, 30*time.Minute), 9*time.Minute),
			ghJob(1014, 101, 2, "build", "success", s(10, time.Minute), 3*time.Minute),
		},
		102: {
			ghJob(1021, 102, 1, "test", "success", s(9, time.Minute), 9*time.Minute),
			ghJob(1022, 102, 1, "build", "success", s(9, time.Minute), 3*time.Minute),
		},
		103: {ghJob(1031, 103, 1, "lint", "failure", s(5, time.Minute), 2*time.Minute)},
		104: {ghJob(1041, 104, 1, "lint", "success", s(5, 61*time.Minute), 2*time.Minute)},
		105: {ghJob(1051, 105, 1, "test", "failure", s(2, time.Minute), 7*time.Minute)},
		106: {
			ghJob(1061, 106, 1, "test", "failure", s(40, time.Minute), 10*time.Minute),
			ghJob(1062, 106, 2, "test", "success", s(40, 30*time.Minute), 9*time.Minute),
		},
	}
	return f
}

type result struct {
	code           int
	stdout, stderr string
}

func invoke(t *testing.T, ctx context.Context, d deps, args ...string) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runWith(ctx, append([]string{"--repo", "octo/widgets"}, args...), &stdout, &stderr, d)
	return result{code, stdout.String(), stderr.String()}
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -update to create it)", err)
	}
	if got != string(want) {
		t.Errorf("output differs from %s (run go test -update if the change is intended)\n got:\n%s\nwant:\n%s", path, got, want)
	}
}

func TestAnalyzeTable(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	d := testDeps(t, scenario())
	d.stdoutTTY = true
	res := invoke(t, context.Background(), d)
	if res.code != ExitOK || res.stderr != "" {
		t.Fatalf("exit %d, stderr %q", res.code, res.stderr)
	}
	golden(t, "table.golden", res.stdout)
}

func TestAnalyzeJSON(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	res := invoke(t, context.Background(), testDeps(t, scenario()), "--json")
	if res.code != ExitOK || res.stderr != "" {
		t.Fatalf("exit %d, stderr %q", res.code, res.stderr)
	}
	golden(t, "report.json.golden", res.stdout)
}

func TestAnalyzePiped(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	res := invoke(t, context.Background(), testDeps(t, scenario()))
	want := "test\t.github/workflows/test.yml\tpush\t1\t2\t0.5\t1\t600\t0\n" +
		"lint\t.github/workflows/lint.yml\tpush\t1\t1\t1\t1\t120\t0\n"
	if res.code != ExitOK || res.stdout != want {
		t.Errorf("exit %d, stdout:\n%s\nwant:\n%s", res.code, res.stdout, want)
	}
}

func TestSecondRunUsesTheCache(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	api := scenario()
	d := testDeps(t, api)
	first := invoke(t, context.Background(), d, "--json")
	if want := []int64{105, 104, 103, 102, 101}; !slices.Equal(api.jobCalls, want) {
		t.Errorf("first run fetched jobs of %v, want %v", api.jobCalls, want)
	}

	api.jobCalls = nil
	second := invoke(t, context.Background(), d, "--json")
	if len(api.jobCalls) != 0 {
		t.Errorf("second run fetched jobs of %v, want none", api.jobCalls)
	}
	if second != first {
		t.Errorf("second run printed a different report:\n%s\nfirst:\n%s", second.stdout, first.stdout)
	}

	api.jobCalls = nil
	invoke(t, context.Background(), d, "--json", "--refresh")
	if len(api.jobCalls) != 5 {
		t.Errorf("--refresh fetched jobs of %v, want all 5 runs", api.jobCalls)
	}
}

func TestDaysWidensTheWindow(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	api := scenario()
	res := invoke(t, context.Background(), testDeps(t, api), "--days", "60")
	if !strings.Contains(res.stdout, "test\t.github/workflows/test.yml\tpush\t2\t3\t") {
		t.Errorf("run 106 is not counted with --days 60:\n%s", res.stdout)
	}
	q := api.queries[0]
	if !q.Until.Equal(now) || !q.Since.Equal(now.Add(-60*24*time.Hour)) {
		t.Errorf("query window %v to %v, want 60 days up to %v", q.Since, q.Until, now)
	}
}

func TestWorkflowFlag(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	api := scenario()
	d := testDeps(t, api)
	d.stdoutTTY = true
	res := invoke(t, context.Background(), d, "--workflow", "lint.yml")
	if res.code != ExitOK {
		t.Fatalf("exit %d, stderr %q", res.code, res.stderr)
	}
	if api.queries[0].WorkflowID != lintWorkflow.ID {
		t.Errorf("listed workflow %d, want %d", api.queries[0].WorkflowID, lintWorkflow.ID)
	}
	if !strings.Contains(res.stdout, "workflow lint.yml") || strings.Contains(res.stdout, "test ") {
		t.Errorf("report is not limited to lint.yml:\n%s", res.stdout)
	}

	// A workflow analyzed earlier does not leak into another's report:
	// the cache holds both now.
	api.jobCalls = nil
	res = invoke(t, context.Background(), d, "--workflow", "Test")
	if res.code != ExitOK || !strings.Contains(res.stdout, "workflow Test") || strings.Contains(res.stdout, "lint") {
		t.Errorf("exit %d, Test report:\n%s", res.code, res.stdout)
	}

	res = invoke(t, context.Background(), d, "--workflow", "nope.yml")
	if res.code != ExitError || res.stderr != "gh flaky: no workflow matches \"nope.yml\"\n" {
		t.Errorf("exit %d, stderr %q", res.code, res.stderr)
	}
}

func TestAccessErrorsExplainThemselves(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	for _, tt := range []struct {
		err  error
		hint string
	}{
		{fmt.Errorf("listing runs: %w", ghapi.ErrNotFound), "octo/widgets was not found, or your token cannot see it"},
		{fmt.Errorf("listing runs: %w", ghapi.ErrForbidden), "your token may lack access to Actions in octo/widgets"},
	} {
		api := scenario()
		api.listErr = tt.err
		res := invoke(t, context.Background(), testDeps(t, api))
		if res.code != ExitError || !strings.Contains(res.stderr, tt.hint) || !strings.HasPrefix(res.stderr, "gh flaky: listing runs: ") {
			t.Errorf("exit %d, stderr %q, want the error and %q", res.code, res.stderr, tt.hint)
		}
	}
}

func TestInterruptedRunResumes(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	api := scenario()
	d := testDeps(t, api)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Ctrl-C arrives while the jobs of the third run are being fetched.
	api.onJobs = func(id int64) {
		if id == 103 {
			cancel()
		}
	}
	res := invoke(t, ctx, d)
	want := "gh flaky: interrupted; the 2 runs fetched so far are cached, so running the same command again continues from there\n"
	if res.code != ExitError || res.stderr != want {
		t.Errorf("exit %d, stderr %q, want %q", res.code, res.stderr, want)
	}

	api.onJobs, api.jobCalls = nil, nil
	invoke(t, context.Background(), d)
	if want := []int64{103, 102, 101}; !slices.Equal(api.jobCalls, want) {
		t.Errorf("resumed run fetched jobs of %v, want %v", api.jobCalls, want)
	}
}

func TestInterruptedBeforeTheSync(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	api := scenario()
	d := testDeps(t, api)
	// Ctrl-C arrives while the workflow is being looked up.
	d.newAPI = func(_ repository.Repository, o ghapi.Options) (githubAPI, error) {
		api.opts = o
		cancel()
		return api, nil
	}
	res := invoke(t, ctx, d, "--workflow", "lint.yml")
	if res.code != ExitError || res.stderr != "gh flaky: interrupted\n" {
		t.Errorf("exit %d, stderr %q", res.code, res.stderr)
	}
}

// screen returns what a terminal shows after printing s, line by line: a
// carriage return moves back to the start of the line, which later text
// overwrites.
func screen(s string) []string {
	var lines []string
	for _, line := range strings.Split(s, "\n") {
		var shown []rune
		col := 0
		for _, r := range line {
			if r == '\r' {
				col = 0
				continue
			}
			if col < len(shown) {
				shown[col] = r
			} else {
				shown = append(shown, r)
			}
			col++
		}
		lines = append(lines, strings.TrimRight(string(shown), " "))
	}
	return lines
}

func TestProgressOnATerminal(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	d := testDeps(t, scenario())
	d.stderrTTY = true
	res := invoke(t, context.Background(), d)
	if !strings.Contains(res.stderr, "\rSyncing octo/widgets: 100% of the window, 5 runs listed, 5 fetched") {
		t.Errorf("stderr %q has no final progress line", res.stderr)
	}
	if strings.Contains(res.stderr, "\033") {
		t.Errorf("stderr %q has escape sequences", res.stderr)
	}
	if got := screen(res.stderr); !slices.Equal(got, []string{"Synced 5 runs: 5 fetched, 0 from the cache", ""}) {
		t.Errorf("terminal shows %q", got)
	}

	// The second run only lists.
	res = invoke(t, context.Background(), d)
	if got := screen(res.stderr); !slices.Equal(got, []string{"Synced 5 runs: 0 fetched, 5 from the cache", ""}) {
		t.Errorf("terminal shows %q", got)
	}
}

func TestProgressFitsTheTerminal(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	d := testDeps(t, scenario())
	d.stderrTTY, d.stderrWidth = true, 30
	res := invoke(t, context.Background(), d)
	// A line as wide as the terminal wraps, and a carriage return then
	// redraws only its last row.
	for _, part := range strings.FieldsFunc(res.stderr, func(r rune) bool { return r == '\r' || r == '\n' }) {
		if n := len([]rune(part)); n >= 30 && strings.HasPrefix(part, "Syncing") {
			t.Errorf("progress line is %d columns wide on a 30-column terminal: %q", n, part)
		}
	}
	if !strings.Contains(res.stderr, "\rSyncing octo/widgets: 100% o") {
		t.Errorf("stderr %q", res.stderr)
	}
}

func TestSyncedCountsRunsGoneFromGitHub(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	api := scenario()
	api.gone = map[int64]bool{102: true}
	d := testDeps(t, api)
	d.stderrTTY = true
	res := invoke(t, context.Background(), d)
	if got := screen(res.stderr); !slices.Equal(got, []string{"Synced 5 runs: 4 fetched, 0 from the cache, 1 no longer on GitHub", ""}) {
		t.Errorf("terminal shows %q", got)
	}

	// Run 104 is deleted too, and is no longer listed: it is removed from
	// the cache.
	api.runs = slices.DeleteFunc(api.runs, func(r ghapi.Run) bool { return r.ID == 104 })
	res = invoke(t, context.Background(), d)
	want := "Synced 4 runs: 0 fetched, 3 from the cache, 1 no longer on GitHub, 1 removed from the cache"
	if got := screen(res.stderr); !slices.Equal(got, []string{want, ""}) {
		t.Errorf("terminal shows %q, want %q", got, want)
	}
}

func TestRunsNotListedAreKept(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	api := scenario()
	d := testDeps(t, api)
	invoke(t, context.Background(), d)

	// The listing is incomplete and lacks run 104, which may still exist.
	api.runs = slices.DeleteFunc(api.runs, func(r ghapi.Run) bool { return r.ID == 104 })
	api.incomplete = true
	res := invoke(t, context.Background(), d)
	want := "warning: kept 1 cached run that GitHub did not return, since its answer may be incomplete\n"
	if res.code != ExitOK || res.stderr != want {
		t.Errorf("exit %d, stderr %q, want %q", res.code, res.stderr, want)
	}

	// On a terminal, the warning follows the summary of the sync.
	d.stderrTTY = true
	res = invoke(t, context.Background(), d)
	got := screen(res.stderr)
	if want := []string{"Synced 4 runs: 0 fetched, 4 from the cache", strings.TrimSuffix(want, "\n"), ""}; !slices.Equal(got, want) {
		t.Errorf("terminal shows %q, want %q", got, want)
	}
}

func TestWarningsAndWaitsAreAlwaysShown(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	wait := &ghapi.Wait{Reason: "GitHub API rate limit: 49 requests left", Duration: 12 * time.Minute,
		Until: time.Date(2026, 12, 3, 14, 5, 0, 0, time.Local)}
	api := scenario()
	api.warn = "more than 1000 runs were created at 2026-12-01T00:00:00Z"
	api.wait = wait
	res := invoke(t, context.Background(), testDeps(t, api))
	want := "GitHub API rate limit: 49 requests left; waiting 12m00s, until 14:05:00\n" +
		"warning: more than 1000 runs were created at 2026-12-01T00:00:00Z\n"
	if res.code != ExitOK || res.stderr != want {
		t.Errorf("exit %d, stderr %q, want %q", res.code, res.stderr, want)
	}

	// On a terminal, a wait or a warning first clears the progress line,
	// so the two do not run together.
	// The reason is shorter than the progress line, which would show
	// past its end if it were not cleared.
	api = scenario()
	api.wait = &ghapi.Wait{Reason: "secondary rate limit", Duration: time.Minute, Until: wait.Until}
	api.warn = "page 3 was short"
	d := testDeps(t, api)
	d.stderrTTY = true
	res = invoke(t, context.Background(), d)
	want2 := []string{
		"secondary rate limit; waiting 1m00s, until 14:05:00",
		"warning: page 3 was short",
		"Synced 5 runs: 5 fetched, 0 from the cache",
		"",
	}
	if got := screen(res.stderr); !slices.Equal(got, want2) {
		t.Errorf("terminal shows %q, want %q", got, want2)
	}
}

func TestExpiryErrorsOnlyWarn(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	d := testDeps(t, scenario())
	invoke(t, context.Background(), d, "--days", "400")

	// Make removing run 106 fail.
	path, _ := d.cachePath()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TRIGGER fail BEFORE DELETE ON runs BEGIN SELECT RAISE(ABORT, 'disk on fire'); END")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}

	d.now = func() time.Time { return now.Add(370 * 24 * time.Hour) }
	res := invoke(t, context.Background(), d, "--json")
	if res.code != ExitOK || !strings.Contains(res.stdout, `"runs": 0`) {
		t.Errorf("exit %d, stdout %q, want the report", res.code, res.stdout)
	}
	if !strings.HasPrefix(res.stderr, "warning: removing expired runs from the cache: ") || !strings.Contains(res.stderr, "disk on fire") {
		t.Errorf("stderr %q, want a warning", res.stderr)
	}
}

func TestEnterpriseHost(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	api := scenario()
	d := testDeps(t, api)
	var host string
	d.newAPI = func(r repository.Repository, o ghapi.Options) (githubAPI, error) {
		host = r.Host
		api.opts = o
		return api, nil
	}
	invoke(t, context.Background(), d)

	// The same owner and name on another host is another repository, with
	// a cache of its own.
	api.jobCalls = nil
	var stdout, stderr bytes.Buffer
	code := runWith(context.Background(), []string{"--repo", "ghe.example.com/octo/widgets", "--json"}, &stdout, &stderr, d)
	if code != ExitOK || host != "ghe.example.com" {
		t.Fatalf("exit %d, host %q, stderr %q", code, host, stderr.String())
	}
	if len(api.jobCalls) != 5 {
		t.Errorf("fetched jobs of %v, want all 5 runs: the github.com cache is not this host's", api.jobCalls)
	}
	if !strings.Contains(stdout.String(), `"host": "ghe.example.com",`) {
		t.Errorf("report does not name the host:\n%s", stdout.String())
	}
}

func TestOldRunsExpire(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	api := scenario()
	d := testDeps(t, api)
	invoke(t, context.Background(), d, "--days", "400")

	// A year later, run 106 is more than 400 days old.
	d.now = func() time.Time { return now.Add(370 * 24 * time.Hour) }
	invoke(t, context.Background(), d)

	path, _ := d.cachePath()
	s, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var ids []int64
	err = s.Repo("github.com", "octo", "widgets").Load(context.Background(),
		store.Window{Since: now.Add(-1000 * 24 * time.Hour), Until: now}, func(r store.Run) error {
			ids = append(ids, r.ID)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(ids, 106) || !slices.Contains(ids, 101) {
		t.Errorf("cached runs %v, want 106 expired and 101 kept", ids)
	}
}

func TestCacheErrors(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	d := testDeps(t, scenario())
	d.cachePath = func() (string, error) { return "", errors.New("finding the cache directory: $HOME is not defined") }
	res := invoke(t, context.Background(), d)
	if res.code != ExitError || res.stderr != "gh flaky: finding the cache directory: $HOME is not defined\n" {
		t.Errorf("exit %d, stderr %q", res.code, res.stderr)
	}

	d = testDeps(t, scenario())
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.cachePath = func() (string, error) { return filepath.Join(file, "cache.db"), nil }
	if res := invoke(t, context.Background(), d); res.code != ExitError || !strings.HasPrefix(res.stderr, "gh flaky: creating cache directory: ") {
		t.Errorf("exit %d, stderr %q", res.code, res.stderr)
	}
}

func TestClientError(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	d := testDeps(t, scenario())
	d.newAPI = func(repository.Repository, ghapi.Options) (githubAPI, error) {
		return nil, errors.New("authentication token not found for host github.com")
	}
	res := invoke(t, context.Background(), d)
	if res.code != ExitError || res.stderr != "gh flaky: authentication token not found for host github.com\n" {
		t.Errorf("exit %d, stderr %q", res.code, res.stderr)
	}
}

func TestRenamedWorkflowShowsThePath(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	day := now.Add(-24 * time.Hour)
	a, b := ghRun(201, testWorkflow, "push", "fff", 1, day), ghRun(202, testWorkflow, "push", "fff", 1, day.Add(time.Hour))
	a.Name, b.Name = "Tests", "Test suite"
	api := &fakeAPI{
		runs: []ghapi.Run{a, b},
		jobs: map[int64][]ghapi.Job{
			201: {ghJob(2011, 201, 1, "test", "failure", day, time.Minute)},
			202: {ghJob(2021, 202, 1, "test", "success", day.Add(time.Hour), time.Minute)},
		},
	}
	d := testDeps(t, api)
	d.stdoutTTY = true
	res := invoke(t, context.Background(), d)
	if !strings.Contains(res.stdout, "test  .github/workflows/test.yml  push") {
		t.Errorf("want the workflow shown by path:\n%s", res.stdout)
	}
}

func TestSeparateRunsCureOnlyPushes(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	day := now.Add(-24 * time.Hour)
	api := scenario()
	// Two Dependabot updates on the same commit: one fails, a different one
	// passes. That is not a retry.
	dependabot := ghapi.Workflow{ID: 3, Name: "Dependabot Updates", Path: "dynamic/dependabot/dependabot-updates"}
	a, b := ghRun(201, dependabot, "dynamic", "fff", 1, day), ghRun(202, dependabot, "dynamic", "fff", 1, day.Add(time.Hour))
	a.Name, b.Name = "npm_and_yarn in / for ws - Update #1", "go_modules in /. - Update #2"
	api.jobs[201] = []ghapi.Job{ghJob(2011, 201, 1, "Dependabot", "failure", day, time.Minute)}
	api.jobs[202] = []ghapi.Job{ghJob(2021, 202, 1, "Dependabot", "success", day.Add(time.Hour), time.Minute)}
	// A triage job that fails on one issue comment and passes on the next.
	triage := ghapi.Workflow{ID: 5, Name: "Triage", Path: ".github/workflows/triage.yml"}
	c, e := ghRun(203, triage, "issue_comment", "fff", 1, day), ghRun(204, triage, "issue_comment", "fff", 1, day.Add(time.Hour))
	api.jobs[203] = []ghapi.Job{ghJob(2031, 203, 1, "label", "failure", day, time.Minute)}
	api.jobs[204] = []ghapi.Job{ghJob(2041, 204, 1, "label", "success", day.Add(time.Hour), time.Minute)}
	api.runs = append(api.runs, a, b, c, e)

	res := invoke(t, context.Background(), testDeps(t, api), "--json")
	if res.code != ExitOK {
		t.Fatalf("exit %d, stderr %q", res.code, res.stderr)
	}
	if strings.Contains(res.stdout, "Dependabot") || strings.Contains(res.stdout, `"job": "label"`) ||
		!strings.Contains(res.stdout, `"runs": 9,`) || !strings.Contains(res.stdout, `"jobs_analyzed": 6,`) {
		t.Errorf("want the Dependabot and triage runs analyzed and not flaky:\n%s", res.stdout)
	}
}

func TestRunWithoutAPathIsKeyedByName(t *testing.T) {
	t.Setenv("GH_HOST", "github.com")
	noPath := ghapi.Workflow{ID: 4, Name: "Legacy"}
	day := now.Add(-24 * time.Hour)
	api := &fakeAPI{
		runs: []ghapi.Run{ghRun(301, noPath, "push", "ggg", 2, day)},
		jobs: map[int64][]ghapi.Job{301: {
			ghJob(3011, 301, 1, "test", "failure", day, time.Minute),
			ghJob(3012, 301, 2, "test", "success", day.Add(time.Hour), time.Minute),
		}},
	}
	res := invoke(t, context.Background(), testDeps(t, api))
	if want := "test\tLegacy\tpush\t1\t1\t1\t1\t60\t0\n"; res.stdout != want {
		t.Errorf("stdout %q, want %q", res.stdout, want)
	}
}
