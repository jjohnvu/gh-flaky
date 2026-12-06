package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cache", "cache.db")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

// testRun returns a completed run created at t0 plus offset, with two jobs
// from two attempts.
func testRun(id int64, offset time.Duration) Run {
	created := t0.Add(offset)
	return Run{
		ID:           id,
		WorkflowID:   7,
		WorkflowName: "Test",
		WorkflowPath: ".github/workflows/test.yml",
		Event:        "push",
		HeadSHA:      "abc123",
		HeadBranch:   "main",
		Attempt:      2,
		Status:       "completed",
		Conclusion:   "success",
		CreatedAt:    created,
		UpdatedAt:    created.Add(20 * time.Minute),
		URL:          "https://github.com/o/r/actions/runs/1",
		Jobs: []Job{
			{ID: id*10 + 1, Attempt: 1, Name: "test", Conclusion: "failure",
				StartedAt: created.Add(time.Minute), CompletedAt: created.Add(5 * time.Minute), URL: "u1"},
			{ID: id*10 + 2, Attempt: 2, Name: "test", Conclusion: "success",
				StartedAt: created.Add(10 * time.Minute), CompletedAt: created.Add(15 * time.Minute), URL: "u2"},
		},
	}
}

func window(since, until time.Duration) Window {
	return Window{Since: t0.Add(since), Until: t0.Add(until)}
}

func load(t *testing.T, r *Repo, w Window) []Run {
	t.Helper()
	runs := []Run{}
	err := r.Load(context.Background(), w, func(run Run) error {
		runs = append(runs, run)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

func ids(runs []Run) []int64 {
	out := []int64{}
	for _, r := range runs {
		out = append(out, r.ID)
	}
	return out
}

func TestSaveLoadRoundTrip(t *testing.T) {
	s, _ := openTemp(t)
	r := s.Repo("github.com", "o", "r")
	ctx := context.Background()

	want := testRun(1, 0)
	// A job that never started has no times; an incomplete one has no
	// conclusion.
	want.Jobs = append(want.Jobs, Job{ID: 13, Attempt: 2, Name: "lint", URL: "u3"})
	if err := r.Save(ctx, want); err != nil {
		t.Fatal(err)
	}
	got := load(t, r, window(-time.Hour, time.Hour))
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("Load = %+v\nwant %+v", got, []Run{want})
	}
	// Missing times are stored as NULL, not as year 1.
	var nulls int
	if err := s.db.QueryRow("SELECT count(*) FROM jobs WHERE started_at IS NULL AND completed_at IS NULL").Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("%d jobs with NULL times, %v; want 1", nulls, err)
	}
}

func TestSaveTruncatesToSeconds(t *testing.T) {
	s, _ := openTemp(t)
	r := s.Repo("github.com", "o", "r")
	run := testRun(1, 0)
	run.UpdatedAt = run.UpdatedAt.Add(700 * time.Millisecond)
	if err := r.Save(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	got := load(t, r, window(0, 0))
	if len(got) != 1 || !got[0].UpdatedAt.Equal(run.UpdatedAt.Truncate(time.Second)) {
		t.Errorf("Load = %+v, want UpdatedAt %v", got, run.UpdatedAt.Truncate(time.Second))
	}
}

func TestSaveReplacesJobs(t *testing.T) {
	s, _ := openTemp(t)
	r := s.Repo("github.com", "o", "r")
	ctx := context.Background()

	run := testRun(1, 0)
	if err := r.Save(ctx, run); err != nil {
		t.Fatal(err)
	}
	// A third attempt: the run changes and one job replaces both.
	run.Attempt = 3
	run.Conclusion = "failure"
	run.Jobs = []Job{{ID: 99, Attempt: 3, Name: "test", Conclusion: "failure", URL: "u"}}
	if err := r.Save(ctx, run); err != nil {
		t.Fatal(err)
	}
	got := load(t, r, window(0, 0))
	if len(got) != 1 || !reflect.DeepEqual(got[0], run) {
		t.Errorf("Load = %+v\nwant %+v", got, []Run{run})
	}
}

func TestSaveFailureKeepsOldJobs(t *testing.T) {
	s, _ := openTemp(t)
	r := s.Repo("github.com", "o", "r")
	ctx := context.Background()

	run := testRun(1, 0)
	if err := r.Save(ctx, run); err != nil {
		t.Fatal(err)
	}
	// The next attempt fails on its last job, after the run row has been
	// updated and the old jobs deleted. All of it must roll back.
	_, err := s.db.Exec(`CREATE TRIGGER refuse_99 BEFORE INSERT ON jobs WHEN NEW.job_id = 99
		BEGIN SELECT RAISE(ABORT, 'job 99 refused'); END`)
	if err != nil {
		t.Fatal(err)
	}
	broken := testRun(1, 0)
	broken.Attempt, broken.Conclusion = 3, "failure"
	broken.Jobs = []Job{{ID: 98, Attempt: 3, Name: "test", Conclusion: "failure"}, {ID: 99, Attempt: 3, Name: "lint"}}
	if err := r.Save(ctx, broken); err == nil || !strings.Contains(err.Error(), "saving run 1") {
		t.Fatalf("Save = %v, want an error naming the run", err)
	}
	got := load(t, r, window(0, 0))
	if len(got) != 1 || !reflect.DeepEqual(got[0], run) {
		t.Errorf("after a failed save, Load = %+v\nwant %+v", got, []Run{run})
	}
}

func TestLoadWindow(t *testing.T) {
	s, _ := openTemp(t)
	r := s.Repo("github.com", "o", "r")
	ctx := context.Background()

	for i, off := range []time.Duration{-time.Second, 0, time.Hour, time.Hour + time.Second} {
		if err := r.Save(ctx, testRun(int64(i+1), off)); err != nil {
			t.Fatal(err)
		}
	}
	other := testRun(5, time.Minute)
	other.WorkflowID = 8
	if err := r.Save(ctx, other); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		w    Window
		want []int64
	}{
		{"bounds are inclusive, newest first", window(0, time.Hour), []int64{3, 5, 2}},
		{"sub-second bounds are truncated",
			Window{Since: t0.Add(500 * time.Millisecond), Until: t0.Add(time.Hour + 900*time.Millisecond)},
			[]int64{3, 5, 2}},
		{"one workflow", Window{Since: t0, Until: t0.Add(time.Hour), WorkflowID: 7}, []int64{3, 2}},
		{"empty", window(2*time.Hour, 3*time.Hour), []int64{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := load(t, r, tt.w)
			if !reflect.DeepEqual(ids(got), tt.want) {
				t.Errorf("Load = %v, want %v", ids(got), tt.want)
			}
			for _, run := range got {
				if len(run.Jobs) != 2 {
					t.Errorf("run %d has %d jobs, want 2", run.ID, len(run.Jobs))
				}
			}
		})
	}
}

func TestRepoScope(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()

	if err := s.Repo("github.com", "Owner", "Repo").Save(ctx, testRun(1, 0)); err != nil {
		t.Fatal(err)
	}
	if err := s.Repo("github.com", "owner", "other").Save(ctx, testRun(2, 0)); err != nil {
		t.Fatal(err)
	}
	// Run IDs are unique per host only: the same ID on another host is
	// another run.
	if err := s.Repo("ghe.example.com", "owner", "repo").Save(ctx, testRun(1, 0)); err != nil {
		t.Fatal(err)
	}

	w := window(0, 0)
	if got := ids(load(t, s.Repo("GitHub.com", "OWNER", "repo"), w)); !reflect.DeepEqual(got, []int64{1}) {
		t.Errorf("case-insensitive repo: Load = %v, want [1]", got)
	}
	if got := ids(load(t, s.Repo("github.com", "owner", "other"), w)); !reflect.DeepEqual(got, []int64{2}) {
		t.Errorf("other repo: Load = %v, want [2]", got)
	}
	ghe := s.Repo("ghe.example.com", "owner", "repo")
	if _, err := ghe.Prune(ctx, w, nil); err != nil {
		t.Fatal(err)
	}
	if got := ids(load(t, s.Repo("github.com", "owner", "repo"), w)); !reflect.DeepEqual(got, []int64{1}) {
		t.Errorf("pruning on another host removed this one: Load = %v, want [1]", got)
	}
	if got := load(t, s.Repo("github.com", "owner", "repo"), w); len(got[0].Jobs) != 2 {
		t.Errorf("pruning on another host removed jobs here: %+v", got[0].Jobs)
	}
	if got := load(t, ghe, w); len(got) != 0 {
		t.Errorf("after Prune, Load = %v, want none", ids(got))
	}
}

func TestRenamedRepoMovesRun(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	if err := s.Repo("github.com", "o", "old").Save(ctx, testRun(1, 0)); err != nil {
		t.Fatal(err)
	}
	if err := s.Repo("github.com", "o", "new").Save(ctx, testRun(1, 0)); err != nil {
		t.Fatal(err)
	}
	if got := load(t, s.Repo("github.com", "o", "old"), window(0, 0)); len(got) != 0 {
		t.Errorf("old name still has %v", ids(got))
	}
	if got := load(t, s.Repo("github.com", "o", "new"), window(0, 0)); len(got) != 1 {
		t.Errorf("new name has %v, want [1]", ids(got))
	}
}

func TestStamps(t *testing.T) {
	s, _ := openTemp(t)
	r := s.Repo("github.com", "o", "r")
	ctx := context.Background()

	running := testRun(2, 0)
	running.Status, running.Conclusion, running.UpdatedAt = "in_progress", "", time.Time{}
	// Completed, but one of its jobs was still queued when it was saved.
	stuck := testRun(5, 0)
	stuck.Jobs[1].Conclusion = ""
	for _, run := range []Run{testRun(1, 0), running, stuck} {
		if err := r.Save(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Repo("github.com", "o", "elsewhere").Save(ctx, testRun(3, 0)); err != nil {
		t.Fatal(err)
	}

	got, err := r.Stamps(ctx, []int64{1, 2, 3, 4, 5})
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64]Stamp{
		1: {Attempt: 2, Status: "completed", UpdatedAt: t0.Add(20 * time.Minute)},
		2: {Attempt: 2, Status: "in_progress"},
		5: {Attempt: 2, Status: "completed", UpdatedAt: t0.Add(20 * time.Minute), Pending: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Stamps = %+v, want %+v", got, want)
	}

	if got, err := r.Stamps(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("Stamps(nil) = %v, %v; want empty", got, err)
	}
}

func TestStampsManyIDs(t *testing.T) {
	s, _ := openTemp(t)
	r := s.Repo("github.com", "o", "r")
	ctx := context.Background()

	// More IDs than one query takes, with cached runs in every chunk.
	var all []int64
	for id := int64(1); id <= 2*stampChunk+10; id++ {
		all = append(all, id)
	}
	cached := []int64{1, stampChunk, stampChunk + 1, 2*stampChunk + 10}
	for _, id := range cached {
		if err := r.Save(ctx, testRun(id, 0)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.Stamps(ctx, all)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(cached) {
		t.Errorf("Stamps found %d runs, want %d", len(got), len(cached))
	}
	for _, id := range cached {
		if _, ok := got[id]; !ok {
			t.Errorf("Stamps is missing run %d", id)
		}
	}
}

func TestPrune(t *testing.T) {
	s, _ := openTemp(t)
	r := s.Repo("github.com", "o", "r")
	ctx := context.Background()

	for i, off := range []time.Duration{-time.Second, 0, time.Minute, time.Hour} {
		if err := r.Save(ctx, testRun(int64(i+1), off)); err != nil {
			t.Fatal(err)
		}
	}
	other := testRun(5, time.Minute)
	other.WorkflowID = 8
	if err := r.Save(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := s.Repo("github.com", "o", "elsewhere").Save(ctx, testRun(6, time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Runs 2, 3 and 4 are in the window and workflow; only 3 was listed.
	w := Window{Since: t0, Until: t0.Add(time.Hour), WorkflowID: 7}
	all := window(-time.Hour, 2*time.Hour)
	n, err := r.Unlisted(ctx, w, map[int64]bool{3: true})
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("Unlisted = %d, want 2", n)
	}
	if got := ids(load(t, r, all)); !reflect.DeepEqual(got, []int64{4, 5, 3, 2, 1}) {
		t.Errorf("after Unlisted, Load = %v, want every run kept", got)
	}

	n, err = r.Prune(ctx, w, map[int64]bool{3: true})
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("Prune removed %d runs, want 2", n)
	}
	if got := ids(load(t, r, all)); !reflect.DeepEqual(got, []int64{5, 3, 1}) {
		t.Errorf("after Prune, Load = %v, want [5 3 1]", got)
	}
	if got := load(t, s.Repo("github.com", "o", "elsewhere"), all); len(got) != 1 {
		t.Errorf("Prune touched another repository: %v", ids(got))
	}

	// Pruned runs leave no jobs behind.
	var jobs int
	if err := s.db.QueryRow("SELECT count(*) FROM jobs WHERE run_id IN (2, 4)").Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 0 {
		t.Errorf("%d jobs of pruned runs remain", jobs)
	}
}

func TestReopenKeepsData(t *testing.T) {
	s, path := openTemp(t)
	ctx := context.Background()
	if err := s.Repo("github.com", "o", "r").Save(ctx, testRun(1, 0)); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if got := load(t, s2.Repo("github.com", "o", "r"), window(0, 0)); len(got) != 1 {
		t.Errorf("after reopening, Load = %v, want [1]", ids(got))
	}
}

func TestOtherSchemaVersionIsRebuilt(t *testing.T) {
	ctx := context.Background()
	for _, version := range []int{0, schemaVersion + 1} {
		path := filepath.Join(t.TempDir(), "cache.db")
		// A file from another release: a table this one does not know,
		// and a runs table with another layout.
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			"CREATE TABLE runs (id INTEGER)",
			"INSERT INTO runs VALUES (1)",
			"CREATE TABLE extra (x)",
			fmt.Sprintf("PRAGMA user_version = %d", version),
		} {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
		db.Close()

		s, err := Open(ctx, path)
		if err != nil {
			t.Fatalf("version %d: %v", version, err)
		}
		r := s.Repo("github.com", "o", "r")
		if err := r.Save(ctx, testRun(1, 0)); err != nil {
			t.Errorf("version %d: Save after rebuild: %v", version, err)
		}
		if got := load(t, r, window(0, 0)); len(got) != 1 {
			t.Errorf("version %d: Load = %v, want [1]", version, ids(got))
		}
		var v int
		if err := s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != schemaVersion {
			t.Errorf("version %d: user_version = %d, %v; want %d", version, v, err, schemaVersion)
		}
		s.Close()
	}
}

func TestOpenCreatesPrivateDirectory(t *testing.T) {
	_, path := openTemp(t)
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("cache directory mode %v, want no access for group or others", perm)
	}
}

func TestOpenErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	for _, bad := range []string{filepath.Join(dir, "a?b.db"), "file:" + filepath.Join(dir, "c.db")} {
		if _, err := Open(ctx, bad); err == nil {
			t.Errorf("Open accepted %q", bad)
		}
	}

	notDB := filepath.Join(dir, "garbage.db")
	if err := os.WriteFile(notDB, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, notDB); err == nil || !strings.Contains(err.Error(), notDB) {
		t.Errorf("Open of a non-database = %v, want an error naming the file", err)
	}

	// The parent "directory" is a file.
	if _, err := Open(ctx, filepath.Join(notDB, "cache.db")); err == nil {
		t.Error("Open succeeded under a file")
	}
}

// TestTwoStoresShareAFile runs two stores on one file at the same time, as
// two gh-flaky processes would: one saves new versions of a run while the
// other loads it and also saves and prunes a run of its own. Every load must
// see one version whole, and no call may fail with "database is locked".
func TestTwoStoresShareAFile(t *testing.T) {
	writer, path := openTemp(t)
	ctx := context.Background()
	reader, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	// Version a is attempt 2 with two jobs; version b is attempt 3 with
	// one job of its own.
	a := testRun(1, 0)
	b := testRun(1, 0)
	b.Attempt, b.Conclusion = 3, "failure"
	b.Jobs = []Job{{ID: 30, Attempt: 3, Name: "test", Conclusion: "failure", URL: "u3"}}
	wr, rr := writer.Repo("github.com", "o", "r"), reader.Repo("github.com", "o", "r")
	if err := wr.Save(ctx, a); err != nil {
		t.Fatal(err)
	}

	const rounds = 200
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range rounds {
			if err := wr.Save(ctx, []Run{a, b}[i%2]); err != nil {
				t.Errorf("Save: %v", err)
				return
			}
			if _, err := wr.Prune(ctx, window(time.Hour, 2*time.Hour), nil); err != nil {
				t.Errorf("Prune: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		// Prune reads before it deletes, so two writers that each began
		// with a read would conflict when the second tries to write.
		other := testRun(2, time.Hour)
		for range rounds {
			if err := rr.Save(ctx, other); err != nil {
				t.Errorf("second writer Save: %v", err)
				return
			}
			if _, err := rr.Prune(ctx, window(time.Hour, time.Hour), nil); err != nil {
				t.Errorf("second writer Prune: %v", err)
				return
			}
			err := rr.Load(ctx, window(0, 0), func(got Run) error {
				if !reflect.DeepEqual(got, a) && !reflect.DeepEqual(got, b) {
					return fmt.Errorf("loaded a mix of versions: attempt %d with %+v", got.Attempt, got.Jobs)
				}
				return nil
			})
			if err != nil {
				t.Errorf("Load: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestConcurrentCreate(t *testing.T) {
	// Several processes starting on a machine with no cache yet: each must
	// wait for the others, not fail.
	for range 20 {
		path := filepath.Join(t.TempDir(), "cache.db")
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s, err := Open(context.Background(), path)
				if err != nil {
					t.Errorf("Open: %v", err)
					return
				}
				s.Close()
			}()
		}
		wg.Wait()
		if t.Failed() {
			return
		}
	}
}

func TestOpenSettings(t *testing.T) {
	s, path := openTemp(t)
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v; want wal", mode, err)
	}
	var timeout int
	if err := s.db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 5000 {
		t.Errorf("busy_timeout = %d, %v; want 5000", timeout, err)
	}
	// A write creates the -wal file, which must be as private as the
	// database.
	if err := s.Repo("github.com", "o", "r").Save(context.Background(), testRun(1, 0)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{path, path + "-wal"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Errorf("%s has mode %v, want no access for group or others", filepath.Base(name), perm)
		}
	}
}

// TestStampsUsesPrimaryKey guards the query plan: with a full page of IDs
// and no statistics, SQLite would otherwise scan every cached run of the
// repository through the time index.
func TestStampsUsesPrimaryKey(t *testing.T) {
	s, _ := openTemp(t)
	for _, n := range []int{1, 100, stampChunk} {
		args := []any{"github.com", "o/r"}
		for i := range n {
			args = append(args, i)
		}
		rows, err := s.db.Query("EXPLAIN QUERY PLAN "+stampsQuery(n), args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		if len(plan) == 0 || !strings.Contains(plan[0], "sqlite_autoindex_runs_1 (host=? AND run_id=?)") {
			t.Errorf("%d IDs: plan %q, want a primary key search on runs", n, plan)
		}
	}
}

func TestExpire(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	a, b := s.Repo("github.com", "o", "a"), s.Repo("ghe.example.com", "o", "b")
	for _, save := range []struct {
		r   *Repo
		run Run
	}{
		{a, testRun(1, -2*time.Hour)},
		{a, testRun(2, -time.Second)},
		{a, testRun(3, 0)},
		{b, testRun(4, -time.Hour)},
		{b, testRun(5, time.Hour)},
	} {
		if err := save.r.Save(ctx, save.run); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.Expire(ctx, t0)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("Expire removed %d runs, want 3", n)
	}
	all := window(-24*time.Hour, 24*time.Hour)
	if got := ids(load(t, a, all)); !reflect.DeepEqual(got, []int64{3}) {
		t.Errorf("repo a keeps %v, want [3]", got)
	}
	if got := ids(load(t, b, all)); !reflect.DeepEqual(got, []int64{5}) {
		t.Errorf("repo b keeps %v, want [5]", got)
	}
	var jobs int
	if err := s.db.QueryRow("SELECT count(*) FROM jobs").Scan(&jobs); err != nil || jobs != 4 {
		t.Errorf("%d jobs remain, %v; want 4", jobs, err)
	}
}

func TestLoadVisit(t *testing.T) {
	s, _ := openTemp(t)
	r := s.Repo("github.com", "o", "r")
	ctx := context.Background()

	// A run with no jobs, such as one waiting for approval, is loaded
	// with none.
	waiting := testRun(1, 0)
	waiting.Jobs = nil
	for _, run := range []Run{waiting, testRun(2, time.Second), testRun(3, 2*time.Second)} {
		if err := r.Save(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	got := load(t, r, window(0, time.Hour))
	if len(got) != 3 || got[2].ID != 1 || got[2].Jobs != nil {
		t.Errorf("Load = %+v, want run 1 last with no jobs", got)
	}

	// visit may write to the store while the load is under way.
	err := r.Load(ctx, window(0, time.Hour), func(run Run) error {
		run.Conclusion = "failure"
		return r.Save(ctx, run)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range load(t, r, window(0, time.Hour)) {
		if run.Conclusion != "failure" {
			t.Errorf("run %d not updated from inside visit", run.ID)
		}
	}

	// An error from visit stops the load.
	stop := errors.New("stop")
	calls := 0
	err = r.Load(ctx, window(0, time.Hour), func(Run) error {
		calls++
		return stop
	})
	if err != stop || calls != 1 {
		t.Errorf("Load = %v after %d calls, want %v after 1", err, calls, stop)
	}
}

func TestDefaultPath(t *testing.T) {
	path, err := DefaultPath()
	if err != nil {
		t.Skipf("no user cache directory: %v", err)
	}
	if !strings.HasSuffix(path, filepath.Join("gh-flaky", "cache.db")) {
		t.Errorf("DefaultPath = %q, want it to end in gh-flaky/cache.db", path)
	}
}

func TestCancelledContext(t *testing.T) {
	s, _ := openTemp(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := s.Repo("github.com", "o", "r")
	if err := r.Save(ctx, testRun(1, 0)); err == nil {
		t.Error("Save succeeded with a cancelled context")
	}
	if err := r.Load(ctx, window(0, 0), func(Run) error { return nil }); err == nil {
		t.Error("Load succeeded with a cancelled context")
	}
}
