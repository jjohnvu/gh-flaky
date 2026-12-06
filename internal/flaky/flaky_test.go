package flaky

import (
	"math"
	"testing"
	"time"
)

var (
	base    = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	testKey = Key{Workflow: ".github/workflows/ci.yml", Name: "test", Event: "push"}
)

// ex builds an execution of testKey on commit "a" in the given run and
// attempt. Runs are created an hour apart; attempts within a run start ten
// minutes apart, and each execution takes durMin minutes.
func ex(run int64, attempt int, conclusion string, durMin int) Execution {
	runCreated := base.Add(time.Duration(run) * time.Hour)
	started := runCreated.Add(time.Duration(attempt*10) * time.Minute)
	return Execution{
		Key:        testKey,
		SHA:        "a",
		RunID:      run,
		RunCreated: runCreated,
		Attempt:    attempt,
		Conclusion: conclusion,
		Started:    started,
		Completed:  started.Add(time.Duration(durMin) * time.Minute),
	}
}

func onSHA(e Execution, sha string) Execution    { e.SHA = sha; return e }
func withKey(e Execution, k Key) Execution       { e.Key = k; return e }
func withEvent(e Execution, ev string) Execution { e.Key.Event = ev; return e }

// copyOf returns the copy GitHub makes of e when failed jobs of its run are
// re-run: same timestamps and conclusion, later attempt.
func copyOf(e Execution, attempt int) Execution {
	e.Attempt = attempt
	return e
}

func TestClassify(t *testing.T) {
	tests := map[string]Outcome{
		"success":         Pass,
		"failure":         Fail,
		"timed_out":       Fail,
		"cancelled":       Ignored,
		"skipped":         Ignored,
		"neutral":         Ignored,
		"action_required": Ignored,
		"startup_failure": Ignored,
		"stale":           Ignored,
		"":                Ignored,
		"something_new":   Ignored,
	}
	for conclusion, want := range tests {
		if got := Classify(conclusion); got != want {
			t.Errorf("Classify(%q) = %v, want %v", conclusion, got, want)
		}
	}
}

func TestAnalyzeSingleKey(t *testing.T) {
	tests := []struct {
		name  string
		execs []Execution
		// wantKey is the key of the result; testKey when zero.
		wantKey Key
		want    Stats // Key and Failures are not compared; see wantFailures.
		// wantFailures lists the (run, attempt) of each expected flaky failure.
		wantFailures [][2]int
	}{
		{
			name:  "pass only",
			execs: []Execution{ex(1, 1, "success", 5)},
			want:  Stats{Commits: 1, Executions: 1},
		},
		{
			name:  "fail only is a real failure, not a flake",
			execs: []Execution{ex(1, 1, "failure", 5), ex(1, 2, "failure", 5)},
			want:  Stats{Commits: 1, Executions: 2},
		},
		{
			name:         "fail then pass in a re-run",
			execs:        []Execution{ex(1, 1, "failure", 7), ex(1, 2, "success", 5)},
			want:         Stats{Commits: 1, FlakyCommits: 1, Executions: 2, Wasted: 7 * time.Minute},
			wantFailures: [][2]int{{1, 1}},
		},
		{
			name:         "input order does not matter",
			execs:        []Execution{ex(1, 2, "success", 5), ex(1, 1, "failure", 7)},
			want:         Stats{Commits: 1, FlakyCommits: 1, Executions: 2, Wasted: 7 * time.Minute},
			wantFailures: [][2]int{{1, 1}},
		},
		{
			name: "several failures before the pass all count",
			execs: []Execution{
				ex(1, 1, "failure", 4), ex(1, 2, "timed_out", 30), ex(1, 3, "success", 5),
			},
			want:         Stats{Commits: 1, FlakyCommits: 1, Executions: 3, Wasted: 34 * time.Minute},
			wantFailures: [][2]int{{1, 1}, {1, 2}},
		},
		{
			name: "fail then pass across runs on the same commit",
			execs: []Execution{
				ex(1, 1, "failure", 6), ex(2, 1, "success", 5),
			},
			want:         Stats{Commits: 1, FlakyCommits: 1, Executions: 2, Wasted: 6 * time.Minute},
			wantFailures: [][2]int{{1, 1}},
		},
		{
			name: "a later run cures only for events whose runs repeat their input",
			execs: []Execution{
				withEvent(ex(1, 1, "failure", 6), "schedule"), withEvent(ex(2, 1, "success", 5), "schedule"),
			},
			wantKey: Key{Workflow: testKey.Workflow, Name: testKey.Name, Event: "schedule"},
			want:    Stats{Commits: 1, Executions: 2},
		},
		{
			name: "a re-run cures for any event",
			execs: []Execution{
				withEvent(ex(1, 1, "failure", 6), "issue_comment"), withEvent(ex(1, 2, "success", 5), "issue_comment"),
				// A pass in another run does not cure the failure that
				// follows it in this one, and a failure after it is not
				// pass-then-fail.
				withEvent(ex(2, 1, "failure", 3), "issue_comment"),
			},
			wantKey:      Key{Workflow: testKey.Workflow, Name: testKey.Name, Event: "issue_comment"},
			want:         Stats{Commits: 1, FlakyCommits: 1, Executions: 3, Wasted: 6 * time.Minute},
			wantFailures: [][2]int{{1, 1}},
		},
		{
			name: "a later run cures on merge_group",
			execs: []Execution{
				withEvent(ex(1, 1, "failure", 6), "merge_group"), withEvent(ex(2, 1, "success", 5), "merge_group"),
			},
			wantKey:      Key{Workflow: testKey.Workflow, Name: testKey.Name, Event: "merge_group"},
			want:         Stats{Commits: 1, FlakyCommits: 1, Executions: 2, Wasted: 6 * time.Minute},
			wantFailures: [][2]int{{1, 1}},
		},
		{
			name: "a later pull_request run does not cure",
			execs: []Execution{
				withEvent(ex(1, 1, "failure", 6), "pull_request"), withEvent(ex(2, 1, "success", 5), "pull_request"),
				withEvent(ex(3, 1, "failure", 6), "pull_request"),
			},
			wantKey: Key{Workflow: testKey.Workflow, Name: testKey.Name, Event: "pull_request"},
			want:    Stats{Commits: 1, Executions: 3},
		},
		{
			name: "cancelled attempts are ignored",
			execs: []Execution{
				ex(1, 1, "failure", 6), ex(1, 2, "cancelled", 1), ex(1, 3, "success", 5),
			},
			want:         Stats{Commits: 1, FlakyCommits: 1, Executions: 2, Wasted: 6 * time.Minute},
			wantFailures: [][2]int{{1, 1}},
		},
		{
			name: "a cancelled run then a pass is not a flake",
			execs: []Execution{
				ex(1, 1, "cancelled", 2), ex(1, 2, "success", 5),
			},
			want: Stats{Commits: 1, Executions: 1},
		},
		{
			name: "skipped and unfinished executions are ignored",
			execs: []Execution{
				ex(1, 1, "skipped", 0), ex(1, 2, "", 0),
			},
			want: Stats{},
		},
		{
			name: "pass then fail is counted apart and wastes nothing",
			execs: []Execution{
				ex(1, 1, "success", 5), ex(1, 2, "failure", 5),
			},
			want: Stats{Commits: 1, PassThenFail: 1, Executions: 2},
		},
		{
			name: "fail pass fail pass",
			execs: []Execution{
				ex(1, 1, "failure", 1), ex(1, 2, "success", 1),
				ex(1, 3, "failure", 2), ex(1, 4, "success", 1),
			},
			want:         Stats{Commits: 1, FlakyCommits: 1, PassThenFail: 1, Executions: 4, Wasted: 3 * time.Minute},
			wantFailures: [][2]int{{1, 1}, {1, 3}},
		},
		{
			name: "copies from re-running failed jobs are removed",
			execs: []Execution{
				// Attempt 1: test failed. Attempt 2 re-ran it and it passed.
				ex(1, 1, "failure", 6), ex(1, 2, "success", 5),
				// On another commit, attempt 1 passed and attempt 2 is
				// GitHub's copy of it, not a second pass.
				onSHA(ex(2, 1, "success", 5), "b"), onSHA(copyOf(ex(2, 1, "success", 5), 2), "b"),
			},
			want:         Stats{Commits: 2, FlakyCommits: 1, Executions: 3, Wasted: 6 * time.Minute},
			wantFailures: [][2]int{{1, 1}},
		},
		{
			name: "fail and pass in the same attempt are side-by-side jobs, not a retry",
			execs: []Execution{
				// Matrix legs with a static name share a key. Identical
				// timestamps must not make one look like a copy of the other.
				ex(1, 1, "failure", 5), ex(1, 1, "success", 5),
			},
			want: Stats{Commits: 1, Executions: 2},
		},
		{
			name: "same-attempt legs then a re-run of the failed leg",
			execs: []Execution{
				ex(1, 1, "failure", 4), ex(1, 1, "success", 5),
				// Attempt 2 re-runs the failed leg and copies the passing one.
				ex(1, 2, "success", 4), copyOf(ex(1, 1, "success", 5), 2),
			},
			want:         Stats{Commits: 1, FlakyCommits: 1, Executions: 3, Wasted: 4 * time.Minute},
			wantFailures: [][2]int{{1, 1}},
		},
		{
			name: "order follows start time, not run creation",
			execs: func() []Execution {
				// Run 1 fails, run 2 passes, then run 1 is re-run and fails
				// again after run 2's pass.
				pass := ex(2, 1, "success", 5)
				late := ex(1, 2, "failure", 5)
				late.Started = pass.Completed.Add(10 * time.Minute)
				late.Completed = late.Started.Add(5 * time.Minute)
				return []Execution{ex(1, 1, "failure", 6), pass, late}
			}(),
			want:         Stats{Commits: 1, FlakyCommits: 1, PassThenFail: 1, Executions: 3, Wasted: 6 * time.Minute},
			wantFailures: [][2]int{{1, 1}},
		},
		{
			name: "flake rate is per commit",
			execs: []Execution{
				ex(1, 1, "failure", 2), ex(1, 2, "success", 1),
				onSHA(ex(2, 1, "success", 1), "b"),
				onSHA(ex(3, 1, "success", 1), "c"),
				onSHA(ex(4, 1, "failure", 1), "d"),
			},
			want:         Stats{Commits: 4, FlakyCommits: 1, Executions: 5, Wasted: 2 * time.Minute},
			wantFailures: [][2]int{{1, 1}},
		},
		{
			name: "missing timestamps waste nothing but still count",
			execs: func() []Execution {
				f := ex(1, 1, "failure", 3)
				f.Started = time.Time{}
				return []Execution{f, ex(1, 2, "success", 1)}
			}(),
			want:         Stats{Commits: 1, FlakyCommits: 1, Executions: 2},
			wantFailures: [][2]int{{1, 1}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Analyze(tt.execs)
			if tt.want.Commits == 0 {
				if len(got) != 0 {
					t.Fatalf("Analyze() = %+v, want no stats", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("Analyze() returned %d stats, want 1: %+v", len(got), got)
			}
			s := got[0]
			wantKey := tt.wantKey
			if wantKey == (Key{}) {
				wantKey = testKey
			}
			if s.Key != wantKey {
				t.Errorf("Key = %+v, want %+v", s.Key, wantKey)
			}
			if s.Commits != tt.want.Commits || s.FlakyCommits != tt.want.FlakyCommits ||
				s.PassThenFail != tt.want.PassThenFail || s.Executions != tt.want.Executions ||
				s.Wasted != tt.want.Wasted {
				t.Errorf("Analyze() = {Commits:%d FlakyCommits:%d PassThenFail:%d Executions:%d Wasted:%v}, "+
					"want {Commits:%d FlakyCommits:%d PassThenFail:%d Executions:%d Wasted:%v}",
					s.Commits, s.FlakyCommits, s.PassThenFail, s.Executions, s.Wasted,
					tt.want.Commits, tt.want.FlakyCommits, tt.want.PassThenFail, tt.want.Executions, tt.want.Wasted)
			}
			if len(s.Failures) != len(tt.wantFailures) {
				t.Fatalf("got %d failures %+v, want %v", len(s.Failures), s.Failures, tt.wantFailures)
			}
			for i, f := range s.Failures {
				if want := tt.wantFailures[i]; f.RunID != int64(want[0]) || f.Attempt != want[1] {
					t.Errorf("failure %d = run %d attempt %d, want run %d attempt %d",
						i, f.RunID, f.Attempt, want[0], want[1])
				}
			}
			if s.Flaky() != (len(tt.wantFailures) > 0) {
				t.Errorf("Flaky() = %v, want %v", s.Flaky(), len(tt.wantFailures) > 0)
			}
		})
	}
}

func TestAnalyzeKeepsKeysApart(t *testing.T) {
	linux := Key{Workflow: "ci.yml", Name: "test (ubuntu-latest)", Event: "push"}
	mac := Key{Workflow: "ci.yml", Name: "test (macos-latest)", Event: "push"}

	got := Analyze([]Execution{
		// Matrix variants are separate keys: the Linux failure is not
		// cured by the macOS pass.
		withKey(ex(1, 1, "failure", 3), linux),
		withKey(ex(1, 1, "success", 3), mac),
		// The same job on another event is a separate key: a fork pull
		// request failing without secrets and then passing on push is not
		// a flake.
		withEvent(ex(2, 1, "failure", 3), "pull_request"),
		ex(3, 1, "success", 3),
	})

	if len(got) != 4 {
		t.Fatalf("Analyze() returned %d stats, want 4: %+v", len(got), got)
	}
	for _, s := range got {
		if s.Flaky() {
			t.Errorf("%+v reported as flaky", s.Key)
		}
	}
}

func TestAnalyzeSortsByWastedTime(t *testing.T) {
	small := Key{Workflow: "ci.yml", Name: "lint", Event: "push"}
	large := Key{Workflow: "ci.yml", Name: "e2e", Event: "push"}
	stable := Key{Workflow: "ci.yml", Name: "build", Event: "push"}

	got := Analyze([]Execution{
		withKey(ex(1, 1, "failure", 2), small), withKey(ex(1, 2, "success", 2), small),
		withKey(ex(1, 1, "failure", 40), large), withKey(ex(1, 2, "success", 40), large),
		withKey(ex(1, 1, "success", 1), stable),
	})

	var names []string
	for _, s := range got {
		names = append(names, s.Key.Name)
	}
	want := []string{"e2e", "lint", "build"}
	if len(names) != len(want) {
		t.Fatalf("order = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("order = %v, want %v", names, want)
		}
	}
}

func TestAnalyzeDoesNotModifyInput(t *testing.T) {
	in := []Execution{ex(1, 2, "success", 1), ex(1, 1, "failure", 1), copyOf(ex(1, 1, "failure", 1), 3)}
	before := append([]Execution(nil), in...)
	Analyze(in)
	for i := range in {
		if in[i] != before[i] {
			t.Fatalf("input changed at %d: %+v, was %+v", i, in[i], before[i])
		}
	}
}

func TestRunsRepeatInput(t *testing.T) {
	for event, want := range map[string]bool{
		"push": true, "merge_group": true,
		"pull_request": false, "pull_request_target": false, "schedule": false,
		"issue_comment": false, "workflow_dispatch": false, "dynamic": false, "": false,
	} {
		if got := RunsRepeatInput(event); got != want {
			t.Errorf("RunsRepeatInput(%q) = %v, want %v", event, got, want)
		}
	}
}

func TestFlakeRate(t *testing.T) {
	if got := (Stats{}).FlakeRate(); got != 0 {
		t.Errorf("FlakeRate() with no commits = %v, want 0", got)
	}
	if got := (Stats{Commits: 8, FlakyCommits: 2}).FlakeRate(); math.Abs(got-0.25) > 1e-9 {
		t.Errorf("FlakeRate() = %v, want 0.25", got)
	}
}

func TestDuration(t *testing.T) {
	e := ex(1, 1, "success", 5)
	if got := e.Duration(); got != 5*time.Minute {
		t.Errorf("Duration() = %v, want 5m", got)
	}
	e.Completed = e.Started.Add(-time.Second)
	if got := e.Duration(); got != 0 {
		t.Errorf("Duration() with completed before started = %v, want 0", got)
	}
}

func TestAnalyzeKeepsJobIDs(t *testing.T) {
	fail := ex(1, 1, "failure", 3)
	fail.JobID = 42
	fail.URL = "https://github.com/octo/widgets/actions/runs/1/job/42"

	got := Analyze([]Execution{fail, ex(1, 2, "success", 3)})
	if len(got) != 1 || len(got[0].Failures) != 1 {
		t.Fatalf("Analyze() = %+v, want one flaky failure", got)
	}
	f := got[0].Failures[0]
	if f.JobID != 42 || f.URL != fail.URL || f.SHA != "a" || f.Duration != 3*time.Minute {
		t.Errorf("failure = %+v, want job 42 on commit a lasting 3m with its URL", f)
	}
}
