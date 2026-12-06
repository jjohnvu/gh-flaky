package render

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"

	"github.com/jjohnvu/gh-flaky/internal/flaky"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// golden compares got with testdata/name, or rewrites it with -update.
func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -update to create it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("output differs from %s (run go test -update if the change is intended)\n got:\n%s\nwant:\n%s", path, got, want)
	}
}

// failure is a flaky failure of run id that took d.
func failure(id int64, attempt int, d time.Duration) flaky.Failure {
	return flaky.Failure{
		JobID: id * 10, RunID: id, Attempt: attempt, SHA: "0123456789abcdef",
		Completed: t0.Add(time.Duration(id) * time.Minute), Duration: d,
		URL: "https://github.com/octo/widgets/actions/runs/1/job/2",
	}
}

func stats(workflow, name, event string, commits, flakyCommits, passThenFail int, failures ...flaky.Failure) flaky.Stats {
	s := flaky.Stats{
		Key:          flaky.Key{Workflow: workflow, Name: name, Event: event},
		Commits:      commits,
		FlakyCommits: flakyCommits,
		PassThenFail: passThenFail,
		Executions:   commits + len(failures),
		Failures:     failures,
	}
	for _, f := range failures {
		s.Wasted += f.Duration
	}
	return s
}

func testReport() Report {
	return Report{
		Host:  "github.com",
		Repo:  "octo/widgets",
		Since: t0.Add(-30 * 24 * time.Hour),
		Until: t0,
		Runs:  3242,
		Stats: []flaky.Stats{
			stats(".github/workflows/test.yml", "test (ubuntu-latest, node 22, shard 3 of 4)", "pull_request", 1071, 3, 1,
				failure(11, 1, 42*time.Minute+10*time.Second),
				failure(12, 1, 38*time.Minute),
				failure(13, 2, 9*time.Minute+5*time.Second)),
			stats(".github/workflows/lint.yml", "lint", "push", 40, 1, 0,
				failure(21, 1, 95*time.Second)),
			stats(".github/workflows/test.yml", "build", "push", 40, 0, 2),
		},
		WorkflowNames: map[string]string{
			".github/workflows/test.yml": "Test",
			".github/workflows/lint.yml": "Lint",
		},
	}
}

func renderTable(t *testing.T, r Report, tty bool, width int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := Table(&b, r, tty, width); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestTableTerminal(t *testing.T) {
	golden(t, "table.golden", renderTable(t, testReport(), true, 120))
}

func TestTableNarrowTerminal(t *testing.T) {
	out := renderTable(t, testReport(), true, 80)
	golden(t, "table-narrow.golden", out)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n")[2:5] {
		if n := uniseg.StringWidth(line); n > 80 {
			t.Errorf("table row is %d characters wide, want at most 80: %q", n, line)
		}
	}
}

func TestTablePiped(t *testing.T) {
	golden(t, "table.tsv.golden", renderTable(t, testReport(), false, 0))
}

func TestTableWorkflowFilter(t *testing.T) {
	r := testReport()
	r.Workflow = "test.yml"
	out := string(renderTable(t, r, true, 120))
	want := "Flaky jobs in octo/widgets, workflow test.yml, 2026-11-03 to 2026-12-03 (3,242 runs)\n"
	if !strings.HasPrefix(out, want) {
		t.Errorf("title = %q, want %q", strings.SplitN(out, "\n", 2)[0]+"\n", want)
	}
}

func TestTableNoFlakyJobs(t *testing.T) {
	r := testReport()
	r.Stats = r.Stats[2:]
	r.Runs = 1
	if got, want := string(renderTable(t, r, true, 120)), "No flaky jobs in octo/widgets, 2026-11-03 to 2026-12-03 (1 run).\n"; got != want {
		t.Errorf("terminal output = %q, want %q", got, want)
	}
	if got := renderTable(t, r, false, 0); len(got) != 0 {
		t.Errorf("piped output = %q, want nothing", got)
	}
}

func TestSharedWorkflowNamesShowPaths(t *testing.T) {
	r := testReport()
	r.Stats = []flaky.Stats{
		stats(".github/workflows/perfetto.yml", "build", "push", 10, 1, 0, failure(1, 1, time.Minute)),
		stats(".github/workflows/perfetto-cross.yml", "build", "push", 10, 1, 0, failure(2, 1, time.Minute)),
		stats(".github/workflows/lint.yml", "lint", "push", 10, 1, 0, failure(3, 1, time.Minute)),
	}
	r.WorkflowNames = map[string]string{
		".github/workflows/perfetto.yml":       "Cross build Perfetto tools",
		".github/workflows/perfetto-cross.yml": "Cross build Perfetto tools",
		".github/workflows/lint.yml":           "Lint",
	}
	out := string(renderTable(t, r, true, 200))
	for _, want := range []string{".github/workflows/perfetto.yml", ".github/workflows/perfetto-cross.yml", "  Lint  "} {
		if !strings.Contains(out, want) {
			t.Errorf("table does not show %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Cross build Perfetto tools") {
		t.Errorf("table shows the shared name, which cannot tell the workflows apart:\n%s", out)
	}
}

func TestTSVKeepsOneLinePerJob(t *testing.T) {
	r := testReport()
	r.Stats = []flaky.Stats{stats("w.yml", "odd\tname\nhere", "push", 1, 1, 0, failure(1, 1, time.Second))}
	got := string(renderTable(t, r, false, 0))
	if want := "odd name here\tw.yml\tpush\t1\t1\t1\t1\t1\t0\n"; got != want {
		t.Errorf("TSV = %q, want %q", got, want)
	}
}

func TestJSON(t *testing.T) {
	var b bytes.Buffer
	if err := JSON(&b, testReport()); err != nil {
		t.Fatal(err)
	}
	golden(t, "report.json.golden", b.Bytes())
}

func TestJSONNoFlakyJobs(t *testing.T) {
	r := testReport()
	r.Stats = r.Stats[2:]
	var b bytes.Buffer
	if err := JSON(&b, r); err != nil {
		t.Fatal(err)
	}
	var got struct {
		FlakyJobs    []any `json:"flaky_jobs"`
		JobsAnalyzed int   `json:"jobs_analyzed"`
	}
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.FlakyJobs == nil || len(got.FlakyJobs) != 0 || got.JobsAnalyzed != 1 {
		t.Errorf("got %s, want an empty flaky_jobs list and 1 job analyzed", b.String())
	}
}

func TestDuration(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{0, "0s"},
		{1500 * time.Millisecond, "2s"},
		{59 * time.Second, "59s"},
		{time.Minute, "1m00s"},
		{3*time.Minute + 20*time.Second, "3m20s"},
		{59*time.Minute + 59*time.Second + 600*time.Millisecond, "1h00m"},
		{time.Hour + 5*time.Minute + 29*time.Second, "1h05m"},
		{time.Hour + 5*time.Minute + 30*time.Second, "1h06m"},
		{49 * time.Hour, "49h00m"},
	}
	for _, tt := range tests {
		if got := Duration(tt.d); got != tt.want {
			t.Errorf("Duration(%v) = %q, want %q", tt.d, got, tt.want)
		}
	}
}

func TestCount(t *testing.T) {
	for n, want := range map[int]string{0: "0", 7: "7", 999: "999", 1000: "1,000", 3242: "3,242", 1234567: "1,234,567", -1500: "-1,500"} {
		if got := Count(n); got != want {
			t.Errorf("Count(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestTruncate(t *testing.T) {
	tests := []struct {
		s    string
		n    int
		want string
	}{
		{"lint", 10, "lint"},
		{"lint", 4, "lint"},
		{"test (ubuntu)", 10, "test (u..."},
		{"héllo wörld", 8, "héllo..."},
		// "e" and a combining accent are one grapheme of one column.
		{"he\u0301llo wo\u0308rld", 8, "he\u0301llo..."},
		{"abcdef", 3, "abc"},
		// Wide characters take two columns and are never split.
		{"测试测试测试", 8, "测试..."},
		{"测试测试测试", 9, "测试测..."},
		{"🧪🧪🧪🧪🧪🧪", 7, "🧪🧪..."},
	}
	for _, tt := range tests {
		if got := truncate(tt.s, tt.n); got != tt.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", tt.s, tt.n, got, tt.want)
		}
	}
}

func TestTruncateMiddle(t *testing.T) {
	tests := []struct {
		s    string
		n    int
		want string
	}{
		{"lint", 4, "lint"},
		{"test (ubuntu, shard 1 of 4)", 16, "test (...1 of 4)"},
		{"test (ubuntu, shard 2 of 4)", 16, "test (...2 of 4)"},
		{"测试测试测试", 8, "测...试"},
		{"abcdef", 3, "abc"},
	}
	for _, tt := range tests {
		got := truncateMiddle(tt.s, tt.n)
		if got != tt.want {
			t.Errorf("truncateMiddle(%q, %d) = %q, want %q", tt.s, tt.n, got, tt.want)
		}
		if w := uniseg.StringWidth(got); w > tt.n {
			t.Errorf("truncateMiddle(%q, %d) is %d columns wide", tt.s, tt.n, w)
		}
	}
}

func TestWideNamesKeepColumnsAligned(t *testing.T) {
	r := testReport()
	r.Stats = []flaky.Stats{
		stats("ci.yml", "测试 (ubuntu)", "push", 10, 1, 0, failure(1, 1, time.Minute)),
		stats("ci.yml", "🧪 e2e", "push", 10, 1, 0, failure(2, 1, time.Minute)),
		stats("ci.yml", "plain", "push", 10, 1, 0, failure(3, 1, time.Minute)),
	}
	r.WorkflowNames = map[string]string{"ci.yml": "CI"}
	out := string(renderTable(t, r, true, 120))
	for _, name := range []string{"测试 (ubuntu)", "🧪 e2e"} {
		if !strings.Contains(out, name+"  ") {
			t.Errorf("table does not show %q whole:\n%s", name, out)
		}
	}
	lines := strings.Split(out, "\n")[2:6]
	col := -1
	for _, line := range lines {
		// The workflow column starts at the same terminal column on every
		// row.
		i := strings.Index(line, "CI")
		if strings.HasPrefix(line, "JOB") {
			i = strings.Index(line, "WORKFLOW")
		}
		at := uniseg.StringWidth(line[:i])
		if col == -1 {
			col = at
		} else if at != col {
			t.Errorf("workflow column starts at %d, want %d:\n%s", at, col, strings.Join(lines, "\n"))
		}
	}
}

func TestNarrowTableFitsWideNames(t *testing.T) {
	r := testReport()
	r.Stats = []flaky.Stats{stats("ci.yml", strings.Repeat("测试", 30), "push", 10, 1, 0, failure(1, 1, time.Minute))}
	r.WorkflowNames = map[string]string{"ci.yml": "CI"}
	out := strings.Split(string(renderTable(t, r, true, 80)), "\n")
	for _, line := range out[2:4] {
		if w := uniseg.StringWidth(line); w > 80 {
			t.Errorf("row is %d columns wide, want at most 80: %q", w, line)
		}
	}
}

func TestControlCharactersCannotForgeRows(t *testing.T) {
	r := testReport()
	r.Stats = []flaky.Stats{stats("ci.yml", "build\r\nfake  CI  push  9 of 9\x7f\u0085\u202e", "push", 10, 1, 0, failure(1, 1, time.Minute))}
	r.WorkflowNames = map[string]string{"ci.yml": "Lint\tx"}
	r.Workflow = "ci.yml"
	for _, tty := range []bool{true, false} {
		out := string(renderTable(t, r, tty, 120))
		if strings.ContainsAny(out, "\r\x7f\u0085\u202e") {
			t.Errorf("output has control characters: %q", out)
		}
		want := 1
		if tty {
			want = 6 // title, blank, header, one row, blank, summary
		}
		if n := strings.Count(out, "\n"); n != want {
			t.Errorf("output has %d lines, want %d: %q", n, want, out)
		}
	}
}

func TestRate(t *testing.T) {
	for _, tt := range []struct {
		flaky, commits int
		want           string
	}{
		{1, 3000, "<0.1%"},
		{1, 2000, "0.1%"},
		{1, 3, "33.3%"},
		{2999, 3000, ">99.9%"},
		{3, 3, "100.0%"},
	} {
		if got := rate(flaky.Stats{FlakyCommits: tt.flaky, Commits: tt.commits}); got != tt.want {
			t.Errorf("rate(%d of %d) = %q, want %q", tt.flaky, tt.commits, got, tt.want)
		}
	}
}

func TestJSONKeepsNamesAsWritten(t *testing.T) {
	r := testReport()
	r.Stats = []flaky.Stats{stats("ci.yml", "build <linux> & test", "push", 10, 1, 0, failure(1, 1, time.Minute))}
	var b bytes.Buffer
	if err := JSON(&b, r); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), `"job": "build <linux> & test"`) {
		t.Errorf("JSON escapes the job name:\n%s", b.String())
	}
}

func TestWorkflowLabelsNeverClash(t *testing.T) {
	r := testReport()
	// b.yml and c.yml share a name, so both are shown by path; a.yml is
	// named "b.yml", which would then clash with b.yml's label.
	r.Stats = []flaky.Stats{
		stats("a.yml", "x", "push", 1, 1, 0, failure(1, 1, time.Minute)),
		stats("b.yml", "x", "push", 1, 1, 0, failure(2, 1, time.Minute)),
		stats("c.yml", "x", "push", 1, 1, 0, failure(3, 1, time.Minute)),
		stats("d.yml", "x", "push", 1, 1, 0, failure(4, 1, time.Minute)),
	}
	r.WorkflowNames = map[string]string{"a.yml": "b.yml", "b.yml": "Same", "c.yml": "Same", "d.yml": "Docs"}
	got := r.workflowLabels(r.Stats)
	want := map[string]string{"a.yml": "a.yml", "b.yml": "b.yml", "c.yml": "c.yml", "d.yml": "Docs"}
	for path, label := range want {
		if got[path] != label {
			t.Errorf("label of %s = %q, want %q (all: %v)", path, got[path], label, got)
		}
	}
}

func TestNarrowTerminalCutsTheWorkflowFirst(t *testing.T) {
	r := testReport()
	r.Stats = []flaky.Stats{stats("ci.yml", "integration (ubuntu-latest)", "push", 10, 1, 0, failure(1, 1, time.Minute))}
	r.WorkflowNames = map[string]string{"ci.yml": "Continuous integration across every platform"}
	out := string(renderTable(t, r, true, 100))
	if !strings.Contains(out, "integration (ubuntu-latest)  Continuous integ") || strings.Contains(out, "every platform") {
		t.Errorf("want the job whole and the workflow cut:\n%s", out)
	}
}
