// Package flaky detects flaky executions: ones that failed and then passed on
// the same commit.
//
// The package works on Executions, not on GitHub API types, and performs no
// I/O. Callers decide what an execution is (today a GitHub Actions job,
// later possibly a single test from a JUnit report) and how its Key is built.
// See docs/design.md for the reasoning behind each rule.
package flaky

import (
	"cmp"
	"slices"
	"time"
)

// Key identifies the thing whose flakiness is measured, such as one job of
// one workflow triggered by one event.
type Key struct {
	Workflow string
	Name     string
	Event    string
}

func compareKeys(a, b Key) int {
	return cmp.Or(
		cmp.Compare(a.Workflow, b.Workflow),
		cmp.Compare(a.Name, b.Name),
		cmp.Compare(a.Event, b.Event),
	)
}

// Execution is one run of a Key on a commit, in one attempt of one run.
type Execution struct {
	Key        Key
	SHA        string
	RunID      int64
	RunCreated time.Time
	Attempt    int
	// Conclusion is the GitHub conclusion string, such as "success" or
	// "cancelled". Executions that have not completed have an empty
	// conclusion.
	Conclusion string
	Started    time.Time
	Completed  time.Time
	// JobID is the GitHub job ID, which the logs endpoint takes. Zero when
	// the execution is not a GitHub job.
	JobID int64
	URL   string
}

// Duration is the wall-clock time the execution took, or zero when the
// timestamps are missing or inconsistent.
func (e Execution) Duration() time.Duration {
	if e.Started.IsZero() || e.Completed.IsZero() || e.Completed.Before(e.Started) {
		return 0
	}
	return e.Completed.Sub(e.Started)
}

// Outcome is how an execution counts toward flakiness.
type Outcome int

const (
	// Ignored executions say nothing about the job's behavior: they were
	// cancelled, skipped, never started, or have not finished.
	Ignored Outcome = iota
	Pass
	Fail
)

func (o Outcome) String() string {
	switch o {
	case Pass:
		return "pass"
	case Fail:
		return "fail"
	default:
		return "ignored"
	}
}

// Classify maps a GitHub conclusion to an Outcome.
func Classify(conclusion string) Outcome {
	switch conclusion {
	case "success":
		return Pass
	case "failure", "timed_out":
		return Fail
	default:
		// cancelled, skipped, neutral, action_required, startup_failure,
		// stale, and "" for executions that have not completed.
		return Ignored
	}
}

// Failure is a failed execution that was followed by a pass on the same
// commit, in a re-run or, where RunsRepeatInput allows, in another run.
type Failure struct {
	JobID     int64
	RunID     int64
	Attempt   int
	SHA       string
	Completed time.Time
	Duration  time.Duration
	URL       string
}

// Stats summarizes one Key over the analyzed executions.
type Stats struct {
	Key Key
	// Commits is the number of commits where the key passed or failed at
	// least once.
	Commits int
	// FlakyCommits is the number of commits with at least one flaky
	// failure.
	FlakyCommits int
	// PassThenFail is the number of commits where a pass was later followed
	// by a failure.
	PassThenFail int
	// Executions is the number of passing or failing executions, after
	// copies from partial re-runs are removed.
	Executions int
	// Failures lists every flaky failure, oldest first.
	Failures []Failure
	// Wasted is the total duration of Failures.
	Wasted time.Duration
}

// FlakeRate is FlakyCommits / Commits, or zero when there are no commits.
func (s Stats) FlakeRate() float64 {
	if s.Commits == 0 {
		return 0
	}
	return float64(s.FlakyCommits) / float64(s.Commits)
}

// Flaky reports whether the key had at least one flaky failure.
func (s Stats) Flaky() bool { return len(s.Failures) > 0 }

// Analyze computes Stats for every key that passed or failed at least once.
// The result is sorted with the most wasted time first, then by number of
// flaky failures, then by key. The input slice is not modified.
func Analyze(execs []Execution) []Stats {
	type groupID struct {
		key Key
		sha string
	}
	groups := map[groupID][]Execution{}
	for _, e := range dedupe(execs) {
		if Classify(e.Conclusion) == Ignored {
			continue
		}
		id := groupID{e.Key, e.SHA}
		groups[id] = append(groups[id], e)
	}

	byKey := map[Key]*Stats{}
	for id, group := range groups {
		s, ok := byKey[id.key]
		if !ok {
			s = &Stats{Key: id.key}
			byKey[id.key] = s
		}
		s.add(group)
	}

	out := make([]Stats, 0, len(byKey))
	for _, s := range byKey {
		slices.SortFunc(s.Failures, func(a, b Failure) int {
			return cmp.Or(a.Completed.Compare(b.Completed), cmp.Compare(a.RunID, b.RunID))
		})
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b Stats) int {
		return cmp.Or(
			cmp.Compare(b.Wasted, a.Wasted),
			cmp.Compare(len(b.Failures), len(a.Failures)),
			compareKeys(a.Key, b.Key),
		)
	})
	return out
}

// add folds one commit's executions of s.Key into s.
func (s *Stats) add(group []Execution) {
	slices.SortFunc(group, compareExecutions)

	s.Commits++
	s.Executions += len(group)

	flaky, passThenFail := false, false
	for i, e := range group {
		if Classify(e.Conclusion) != Fail {
			continue
		}
		if passInOtherAttempt(e, group[i+1:]) {
			flaky = true
			d := e.Duration()
			s.Wasted += d
			s.Failures = append(s.Failures, Failure{
				JobID:     e.JobID,
				RunID:     e.RunID,
				Attempt:   e.Attempt,
				SHA:       e.SHA,
				Completed: e.Completed,
				Duration:  d,
				URL:       e.URL,
			})
		}
		if passInOtherAttempt(e, group[:i]) {
			passThenFail = true
		}
	}
	if flaky {
		s.FlakyCommits++
	}
	if passThenFail {
		s.PassThenFail++
	}
}

// passInOtherAttempt reports whether execs holds a pass that retried e: a
// later or earlier attempt of e's run, or, for events whose runs on a commit
// all test the same thing, another run. Executions in the same attempt ran
// side by side, for example matrix legs that share a static job name, so a
// pass among them is not a retry of e. Groups are a handful of executions,
// so a linear scan per failure is cheap.
func passInOtherAttempt(e Execution, execs []Execution) bool {
	for _, o := range execs {
		if Classify(o.Conclusion) != Pass {
			continue
		}
		if o.RunID == e.RunID && o.Attempt != e.Attempt {
			return true
		}
		if o.RunID != e.RunID && RunsRepeatInput(e.Key.Event) {
			return true
		}
	}
	return false
}

// RunsRepeatInput reports whether two runs triggered by event on the same
// commit test the same thing, so that a pass in one shows a failure in the
// other was flaky.
//
// That holds for push and merge_group: the commit is exactly what ran.
// Other events differ between runs even on one commit. A pull_request run
// tests a merge with the base branch, which moves between runs.
// issue_comment, issues, schedule, workflow_dispatch, workflow_run and
// similar events run on the default branch's head with a different
// comment, issue, input or upstream run each time, and dynamic workflows
// (Dependabot, Copilot) do a different task in each run. For those only a
// re-run of the same run, which replays its input, can show a flake.
func RunsRepeatInput(event string) bool {
	return event == "push" || event == "merge_group"
}

// compareExecutions orders executions of one commit by when they started.
// Run creation time is not enough across runs: a re-run of an older run can
// start after a newer run has finished.
func compareExecutions(a, b Execution) int {
	return cmp.Or(
		startTime(a).Compare(startTime(b)),
		cmp.Compare(a.RunID, b.RunID),
		cmp.Compare(a.Attempt, b.Attempt),
	)
}

// startTime is when e started, or its run's creation time if that is
// unknown.
func startTime(e Execution) time.Time {
	if !e.Started.IsZero() {
		return e.Started
	}
	return e.RunCreated
}

// dedupe removes the copies GitHub makes when only failed jobs are re-run.
// The jobs that had already passed reappear in the new attempt with a new
// ID but the same name, conclusion and timestamps. For each such set the
// earliest attempt is kept. Only an execution from another attempt can be a
// copy: two jobs with the same name and timestamps in one attempt are
// distinct jobs, such as matrix legs that share a static name.
func dedupe(execs []Execution) []Execution {
	type copyID struct {
		key        Key
		runID      int64
		conclusion string
		started    time.Time
		completed  time.Time
	}
	sorted := slices.Clone(execs)
	slices.SortStableFunc(sorted, func(a, b Execution) int {
		return cmp.Compare(a.Attempt, b.Attempt)
	})

	firstAttempt := map[copyID]int{}
	out := sorted[:0]
	for _, e := range sorted {
		// An execution without timestamps cannot be told apart from a copy,
		// and it never ran anyway, so it is never treated as one.
		if !e.Started.IsZero() && !e.Completed.IsZero() {
			id := copyID{e.Key, e.RunID, e.Conclusion, e.Started.UTC(), e.Completed.UTC()}
			first, seen := firstAttempt[id]
			if !seen {
				firstAttempt[id] = e.Attempt
			} else if first != e.Attempt {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}
