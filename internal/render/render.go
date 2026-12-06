// Package render prints an analysis as a table for people or as JSON for
// programs.
//
// The table follows gh's conventions: on a terminal it has a title, column
// headers and a summary, and fits the terminal's width; piped, it prints
// tab-separated rows with raw values and nothing else, so scripts can read
// it with cut or awk. It is drawn here rather than with go-gh's
// tableprinter, which would add 14 modules for the same result.
package render

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rivo/uniseg"

	"github.com/jjohnvu/gh-flaky/internal/flaky"
)

// Report is one analysis, ready to print.
type Report struct {
	// Host and Repo name the repository, Repo as "owner/name".
	Host, Repo string
	// Since and Until bound the window the runs were created in.
	Since, Until time.Time
	// Workflow is the --workflow argument, or empty for all workflows.
	Workflow string
	// Runs is the number of runs analyzed.
	Runs int
	// Stats is the analysis, in the order flaky.Analyze returns it: jobs
	// that are not flaky are left out of the output.
	Stats []flaky.Stats
	// WorkflowNames maps the workflow in each key, a workflow file path,
	// to the workflow's name. A path without a name is shown as is.
	WorkflowNames map[string]string
}

// flakyJobs returns the stats of flaky jobs, keeping their order.
func (r Report) flakyJobs() []flaky.Stats {
	var out []flaky.Stats
	for _, s := range r.Stats {
		if s.Flaky() {
			out = append(out, s)
		}
	}
	return out
}

// workflowLabels returns how to show each workflow: its name, or its path
// when that name would not tell it apart from another flaky job's workflow,
// since workflow names are not unique. Paths are unique, so replacing
// clashing labels with paths until none clash ends.
func (r Report) workflowLabels(jobs []flaky.Stats) map[string]string {
	labels := map[string]string{}
	for _, s := range jobs {
		labels[s.Key.Workflow] = r.workflowName(s.Key.Workflow)
	}
	for {
		paths := map[string][]string{}
		for path, label := range labels {
			paths[label] = append(paths[label], path)
		}
		changed := false
		for label, ps := range paths {
			if len(ps) < 2 {
				continue
			}
			for _, path := range ps {
				if path != label {
					labels[path] = path
					changed = true
				}
			}
		}
		if !changed {
			return labels
		}
	}
}

func (r Report) workflowName(path string) string {
	if name := r.WorkflowNames[path]; name != "" {
		return name
	}
	return path
}

func (r Report) wasted(jobs []flaky.Stats) time.Duration {
	var total time.Duration
	for _, s := range jobs {
		total += s.Wasted
	}
	return total
}

// Table prints the flaky jobs as a table. tty selects the terminal layout,
// and width is the terminal's width in columns.
//
// The terminal columns are the job, its workflow and event, the commits
// with a flaky failure out of the commits where the job ran ("3 of 71"),
// that ratio as the flake rate, the number of flaky failures, the time they
// took, and the commits where a pass was followed by a failure.
func Table(w io.Writer, r Report, tty bool, width int) error {
	jobs := r.flakyJobs()
	if !tty {
		return tsv(w, r, jobs)
	}

	scope := r.Repo
	if r.Workflow != "" {
		scope += ", workflow " + r.Workflow
	}
	scope = fmt.Sprintf("%s, %s to %s (%s %s)", scope,
		r.Since.UTC().Format(time.DateOnly), r.Until.UTC().Format(time.DateOnly),
		Count(r.Runs), plural(r.Runs, "run", "runs"))
	if len(jobs) == 0 {
		_, err := fmt.Fprintf(w, "No flaky jobs in %s.\n", scope)
		return err
	}
	if _, err := fmt.Fprintf(w, "Flaky jobs in %s\n\n", scope); err != nil {
		return err
	}

	labels := r.workflowLabels(jobs)
	t := table{
		header: []string{"JOB", "WORKFLOW", "EVENT", "FLAKY", "RATE", "RERUNS", "WASTED", "PASS-FAIL"},
		right:  []bool{false, false, false, true, true, true, true, true},
		// Matrix legs differ at the end of their names, as in "test
		// (ubuntu, shard 1)" and "test (ubuntu, shard 2)", so job names are
		// cut in the middle.
		middle: []bool{true, false, false, false, false, false, false, false},
	}
	for _, s := range jobs {
		t.rows = append(t.rows, []string{
			s.Key.Name,
			labels[s.Key.Workflow],
			s.Key.Event,
			fmt.Sprintf("%s of %s", Count(s.FlakyCommits), Count(s.Commits)),
			rate(s),
			Count(len(s.Failures)),
			Duration(s.Wasted),
			Count(s.PassThenFail),
		})
	}
	// Workflow and job names are the long, variable columns; they give way
	// when the terminal is narrow, the workflow first, since the job is
	// what the row is about.
	if err := t.write(w, width, []int{1, 0}); err != nil {
		return err
	}

	reruns := 0
	for _, s := range jobs {
		reruns += len(s.Failures)
	}
	_, err := fmt.Fprintf(w, "\n%s flaky %s failed %s %s before passing, wasting %s of CI time.\n",
		Count(len(jobs)), plural(len(jobs), "job", "jobs"),
		Count(reruns), plural(reruns, "time", "times"), Duration(r.wasted(jobs)))
	return err
}

// rate formats the flake rate with one decimal. A rate that rounds to 0%
// or 100% but is neither shows as "<0.1%" or ">99.9%", so that a job that
// was flaky once in thousands of commits does not read as never flaky.
func rate(s flaky.Stats) string {
	pct := 100 * s.FlakeRate()
	switch {
	case s.FlakyCommits > 0 && pct < 0.05:
		return "<0.1%"
	case s.FlakyCommits < s.Commits && pct >= 99.95:
		return ">99.9%"
	}
	return fmt.Sprintf("%.1f%%", pct)
}

// tsv prints one tab-separated line per flaky job, with raw values: job,
// workflow path, event, flaky commits, commits, flake rate, flaky reruns,
// wasted seconds, pass-then-fail commits. The flake rate is printed in
// full, as JSON prints it.
func tsv(w io.Writer, r Report, jobs []flaky.Stats) error {
	for _, s := range jobs {
		fields := []string{
			clean(s.Key.Name),
			clean(s.Key.Workflow),
			clean(s.Key.Event),
			strconv.Itoa(s.FlakyCommits),
			strconv.Itoa(s.Commits),
			strconv.FormatFloat(s.FlakeRate(), 'f', -1, 64),
			strconv.Itoa(len(s.Failures)),
			strconv.FormatInt(int64(s.Wasted.Seconds()), 10),
			strconv.Itoa(s.PassThenFail),
		}
		if _, err := fmt.Fprintln(w, strings.Join(fields, "\t")); err != nil {
			return err
		}
	}
	return nil
}

// clean replaces control characters with spaces. Job and workflow names
// come from workflow files anyone can write, in a pull request from a fork
// for example. A tab or newline would split a field or a row, a carriage
// return would let a name overwrite its own row on a terminal, and a
// bidirectional override would show the row's text in another order.
// go-gh already replaces escape sequences in API responses with "^[".
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return ' '
		}
		return r
	}, s)
}

// table lays out columns separated by two spaces, numbers right-aligned.
// Widths are terminal columns: a CJK character or an emoji takes two.
type table struct {
	header []string
	right  []bool
	// middle marks the columns cut in the middle rather than at the end.
	middle []bool
	rows   [][]string
}

const gap = 2

// write prints the table within width columns, cutting the columns in
// shrink, in that order, when it does not fit. A column is not cut below
// minColumn characters, so a very narrow terminal gets a wider table rather
// than an unreadable one.
func (t table) write(w io.Writer, width int, shrink []int) error {
	rows := make([][]string, 0, len(t.rows)+1)
	for _, row := range append([][]string{t.header}, t.rows...) {
		cells := make([]string, len(row))
		for i, cell := range row {
			cells[i] = clean(cell)
		}
		rows = append(rows, cells)
	}
	widths := make([]int, len(t.header))
	for _, row := range rows {
		for i, cell := range row {
			widths[i] = max(widths[i], uniseg.StringWidth(cell))
		}
	}
	total := gap * (len(widths) - 1)
	for _, n := range widths {
		total += n
	}
	for _, i := range shrink {
		if width <= 0 || total <= width {
			break
		}
		cut := min(total-width, widths[i]-min(widths[i], minColumn))
		widths[i] -= cut
		total -= cut
	}

	for _, row := range rows {
		var b strings.Builder
		for i, cell := range row {
			if t.middle[i] {
				cell = truncateMiddle(cell, widths[i])
			} else {
				cell = truncate(cell, widths[i])
			}
			pad := strings.Repeat(" ", widths[i]-uniseg.StringWidth(cell))
			switch {
			case t.right[i]:
				b.WriteString(pad + cell)
			case i < len(row)-1:
				b.WriteString(cell + pad)
			default:
				b.WriteString(cell)
			}
			if i < len(row)-1 {
				b.WriteString(strings.Repeat(" ", gap))
			}
		}
		if _, err := fmt.Fprintln(w, b.String()); err != nil {
			return err
		}
	}
	return nil
}

const minColumn = 10

// truncate shortens s to at most n columns, ending in "..." when it cuts.
// It cuts between graphemes, so an accent or an emoji is never split.
func truncate(s string, n int) string {
	if uniseg.StringWidth(s) <= n {
		return s
	}
	if n <= 3 {
		return Clip(s, n)
	}
	return Clip(s, n-3) + "..."
}

// truncateMiddle shortens s to at most n columns, keeping its start and end
// around "..." when it cuts. The end gets the odd column: it is where matrix
// legs differ.
func truncateMiddle(s string, n int) string {
	if uniseg.StringWidth(s) <= n {
		return s
	}
	if n <= 3 {
		return Clip(s, n)
	}
	keep := n - 3
	return Clip(s, keep/2) + "..." + tail(s, keep-keep/2)
}

// Clip returns the longest start of s that fits in n terminal columns,
// cutting between graphemes.
func Clip(s string, n int) string {
	used, end := 0, 0
	state := -1
	for rest := s; rest != ""; {
		var cluster string
		var w int
		cluster, rest, w, state = uniseg.FirstGraphemeClusterInString(rest, state)
		if used+w > n {
			break
		}
		used += w
		end += len(cluster)
	}
	return s[:end]
}

// tail returns the longest end of s that fits in n columns.
func tail(s string, n int) string {
	var clusters []string
	var widths []int
	state := -1
	for rest := s; rest != ""; {
		var cluster string
		var w int
		cluster, rest, w, state = uniseg.FirstGraphemeClusterInString(rest, state)
		clusters = append(clusters, cluster)
		widths = append(widths, w)
	}
	used, start := 0, len(s)
	for i := len(clusters) - 1; i >= 0 && used+widths[i] <= n; i-- {
		used += widths[i]
		start -= len(clusters[i])
	}
	return s[start:]
}

// The JSON output. Field names are part of the interface: add fields, but
// do not rename or remove them.
type jsonReport struct {
	Host          string    `json:"host"`
	Repository    string    `json:"repository"`
	Since         time.Time `json:"since"`
	Until         time.Time `json:"until"`
	Workflow      string    `json:"workflow,omitempty"`
	Runs          int       `json:"runs"`
	JobsAnalyzed  int       `json:"jobs_analyzed"`
	WastedSeconds int64     `json:"wasted_seconds"`
	FlakyJobs     []jsonJob `json:"flaky_jobs"`
}

type jsonJob struct {
	Job           string        `json:"job"`
	Workflow      string        `json:"workflow"`
	WorkflowPath  string        `json:"workflow_path"`
	Event         string        `json:"event"`
	Commits       int           `json:"commits"`
	FlakyCommits  int           `json:"flaky_commits"`
	FlakeRate     float64       `json:"flake_rate"`
	FlakyReruns   int           `json:"flaky_reruns"`
	WastedSeconds int64         `json:"wasted_seconds"`
	PassThenFail  int           `json:"pass_then_fail"`
	Executions    int           `json:"executions"`
	Failures      []jsonFailure `json:"failures"`
}

type jsonFailure struct {
	RunID           int64     `json:"run_id"`
	JobID           int64     `json:"job_id"`
	Attempt         int       `json:"attempt"`
	SHA             string    `json:"sha"`
	CompletedAt     time.Time `json:"completed_at"`
	DurationSeconds int64     `json:"duration_seconds"`
	URL             string    `json:"url"`
}

// JSON prints the report as indented JSON. Durations are whole seconds and
// times are RFC 3339 in UTC. Each flaky failure carries its job ID, which is
// what GitHub's job logs endpoint takes.
func JSON(w io.Writer, r Report) error {
	jobs := r.flakyJobs()
	out := jsonReport{
		Host:          r.Host,
		Repository:    r.Repo,
		Since:         r.Since.UTC(),
		Until:         r.Until.UTC(),
		Workflow:      r.Workflow,
		Runs:          r.Runs,
		JobsAnalyzed:  len(r.Stats),
		WastedSeconds: int64(r.wasted(jobs).Seconds()),
		FlakyJobs:     make([]jsonJob, 0, len(jobs)),
	}
	for _, s := range jobs {
		j := jsonJob{
			Job:           s.Key.Name,
			Workflow:      r.workflowName(s.Key.Workflow),
			WorkflowPath:  s.Key.Workflow,
			Event:         s.Key.Event,
			Commits:       s.Commits,
			FlakyCommits:  s.FlakyCommits,
			FlakeRate:     s.FlakeRate(),
			FlakyReruns:   len(s.Failures),
			WastedSeconds: int64(s.Wasted.Seconds()),
			PassThenFail:  s.PassThenFail,
			Executions:    s.Executions,
			Failures:      make([]jsonFailure, 0, len(s.Failures)),
		}
		for _, f := range s.Failures {
			j.Failures = append(j.Failures, jsonFailure{
				RunID:           f.RunID,
				JobID:           f.JobID,
				Attempt:         f.Attempt,
				SHA:             f.SHA,
				CompletedAt:     f.Completed.UTC(),
				DurationSeconds: int64(f.Duration.Seconds()),
				URL:             f.URL,
			})
		}
		out.FlakyJobs = append(out.FlakyJobs, j)
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	// Job names are printed as written: "<" and "&" need no escaping
	// outside HTML.
	enc.SetEscapeHTML(false)
	return enc.Encode(out)
}

// Duration formats d compactly for people: "45s", "3m20s", "1h05m". Hours
// drop the seconds, which no longer matter at that scale. Each form rounds
// to its last unit.
func Duration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		d = d.Round(time.Minute)
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

// Count formats n with thousands separators.
func Count(n int) string {
	if n < 0 {
		return "-" + Count(-n)
	}
	s := strconv.Itoa(n)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
