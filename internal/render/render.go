// Package render prints an analysis as a table for people or as JSON for
// programs.
//
// The table follows gh's conventions: on a terminal it has a title, column
// headers and a summary, and fits the terminal's width; piped, it prints
// tab-separated rows with raw values and nothing else, so scripts can read
// it with cut or awk. It is drawn with the standard library rather than
// go-gh's tableprinter, which would add two modules for the same result.
package render

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
// when another flaky job's workflow has the same name, since workflow names
// are not unique.
func (r Report) workflowLabels(jobs []flaky.Stats) map[string]string {
	paths := map[string]map[string]bool{}
	for _, s := range jobs {
		name := r.workflowName(s.Key.Workflow)
		if paths[name] == nil {
			paths[name] = map[string]bool{}
		}
		paths[name][s.Key.Workflow] = true
	}
	labels := map[string]string{}
	for _, s := range jobs {
		path := s.Key.Workflow
		name := r.workflowName(path)
		if len(paths[name]) > 1 {
			labels[path] = path
		} else {
			labels[path] = name
		}
	}
	return labels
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
	}
	for _, s := range jobs {
		t.rows = append(t.rows, []string{
			s.Key.Name,
			labels[s.Key.Workflow],
			s.Key.Event,
			fmt.Sprintf("%s of %s", Count(s.FlakyCommits), Count(s.Commits)),
			fmt.Sprintf("%.1f%%", 100*s.FlakeRate()),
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

// tsv prints one tab-separated line per flaky job, with raw values: job,
// workflow path, event, flaky commits, commits, flake rate, flaky reruns,
// wasted seconds, pass-then-fail commits.
func tsv(w io.Writer, r Report, jobs []flaky.Stats) error {
	for _, s := range jobs {
		fields := []string{
			tsvField(s.Key.Name),
			tsvField(s.Key.Workflow),
			tsvField(s.Key.Event),
			strconv.Itoa(s.FlakyCommits),
			strconv.Itoa(s.Commits),
			strconv.FormatFloat(s.FlakeRate(), 'f', 4, 64),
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

// tsvField keeps a value on one field: job names are free text and may hold
// tabs or newlines.
func tsvField(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return ' '
		}
		return r
	}, s)
}

// table lays out columns separated by two spaces, numbers right-aligned.
type table struct {
	header []string
	right  []bool
	rows   [][]string
}

const gap = 2

// write prints the table within width columns, cutting the columns in
// shrink, in that order, when it does not fit. A column is not cut below
// minColumn characters, so a very narrow terminal gets a wider table rather
// than an unreadable one.
func (t table) write(w io.Writer, width int, shrink []int) error {
	widths := make([]int, len(t.header))
	for _, row := range append([][]string{t.header}, t.rows...) {
		for i, cell := range row {
			widths[i] = max(widths[i], utf8.RuneCountInString(cell))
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

	for _, row := range append([][]string{t.header}, t.rows...) {
		var b strings.Builder
		for i, cell := range row {
			cell = truncate(cell, widths[i])
			pad := strings.Repeat(" ", widths[i]-utf8.RuneCountInString(cell))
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

// truncate shortens s to n characters, ending in "..." when it cuts.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 3 {
		return string(r[:n])
	}
	return string(r[:n-3]) + "..."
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
	return enc.Encode(out)
}

// Duration formats d compactly for people: "45s", "3m20s", "1h05m". Hours
// drop the seconds, which no longer matter at that scale.
func Duration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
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
