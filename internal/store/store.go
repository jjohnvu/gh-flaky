// Package store caches workflow runs and their jobs in SQLite, so that a
// repeated analysis fetches only what changed on GitHub.
//
// The cache holds nothing that cannot be fetched again. When the schema
// changes, the old data is dropped instead of migrated.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// schemaVersion is kept in the database's user_version. A database with
// any other version is emptied and rebuilt.
const schemaVersion = 1

// Times are Unix seconds, the precision GitHub reports, and NULL when
// GitHub reports none. Hosts and repository names are stored in lower case,
// as GitHub compares them.
const schema = `
CREATE TABLE runs (
	host          TEXT    NOT NULL,
	repo          TEXT    NOT NULL,
	run_id        INTEGER NOT NULL,
	workflow_id   INTEGER NOT NULL,
	workflow_name TEXT    NOT NULL,
	workflow_path TEXT    NOT NULL,
	event         TEXT    NOT NULL,
	head_sha      TEXT    NOT NULL,
	head_branch   TEXT    NOT NULL,
	run_attempt   INTEGER NOT NULL,
	status        TEXT    NOT NULL,
	conclusion    TEXT    NOT NULL,
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER,
	html_url      TEXT    NOT NULL,
	PRIMARY KEY (host, run_id)
);
CREATE INDEX runs_by_time ON runs (host, repo, created_at);

CREATE TABLE jobs (
	host         TEXT    NOT NULL,
	job_id       INTEGER NOT NULL,
	run_id       INTEGER NOT NULL,
	run_attempt  INTEGER NOT NULL,
	name         TEXT    NOT NULL,
	conclusion   TEXT    NOT NULL,
	started_at   INTEGER,
	completed_at INTEGER,
	html_url     TEXT    NOT NULL,
	PRIMARY KEY (host, job_id)
);
CREATE INDEX jobs_by_run ON jobs (host, run_id);
`

// Run is a workflow run as last listed, with the jobs of all its attempts.
type Run struct {
	ID           int64
	WorkflowID   int64
	WorkflowName string
	WorkflowPath string
	Event        string
	HeadSHA      string
	HeadBranch   string
	// Attempt is the run's latest attempt.
	Attempt int
	Status  string
	// Conclusion is empty while the run has not completed.
	Conclusion string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	URL        string
	Jobs       []Job
}

// Job is one job of one attempt of a run.
type Job struct {
	ID      int64
	Attempt int
	Name    string
	// Conclusion is empty while the job has not completed.
	Conclusion  string
	StartedAt   time.Time
	CompletedAt time.Time
	URL         string
}

// Stamp is what the cache records about a run's state: enough to tell
// whether its jobs may have changed since they were saved.
type Stamp struct {
	Attempt   int
	Status    string
	UpdatedAt time.Time
}

// Window selects runs by creation time.
type Window struct {
	// Since and Until bound the creation time, both inclusive, at
	// one-second precision.
	Since, Until time.Time
	// WorkflowID limits the runs to one workflow when non-zero.
	WorkflowID int64
}

// Store is an open cache database. It is safe for use by one goroutine at a
// time, and other processes may use the same file concurrently.
type Store struct {
	db *sql.DB
}

// DefaultPath returns where the cache lives unless told otherwise:
// gh-flaky/cache.db in the user's cache directory.
func DefaultPath() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("finding the cache directory: %w", err)
	}
	return filepath.Join(dir, "gh-flaky", "cache.db"), nil
}

// Open opens the cache at path, creating it and its directory if needed.
// The directory is created readable only by the user, since the cache holds
// branch and job names from private repositories.
func Open(ctx context.Context, path string) (*Store, error) {
	// The driver reads everything after a '?' as options.
	if strings.ContainsRune(path, '?') {
		return nil, fmt.Errorf("cache path %q must not contain '?'", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("creating cache directory: %w", err)
	}
	// WAL lets another gh-flaky read while this one writes, and the busy
	// timeout makes a second writer wait instead of failing. Write
	// transactions take the write lock when they begin, so two writers
	// cannot both read and then deadlock upgrading. NORMAL sync can lose
	// the last transactions in a power cut, which a cache can afford.
	dsn := path + "?_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening cache %s: %w", path, err)
	}
	// Requests are serial; one connection keeps every statement on the
	// same SQLite connection and its settings.
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.prepare(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("opening cache %s: %w", path, err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// prepare creates the schema, or rebuilds it when the file holds another
// version. The check runs inside the write transaction, so two processes
// opening an old cache at once rebuild it only once.
func (s *Store) prepare(ctx context.Context) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version == schemaVersion {
			return nil
		}
		stmts := []string{"DROP TABLE IF EXISTS jobs", "DROP TABLE IF EXISTS runs", schema,
			fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)}
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) inTx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

// Repo returns the part of the cache that holds one repository's runs.
func (s *Store) Repo(host, owner, name string) *Repo {
	return &Repo{
		s:    s,
		host: strings.ToLower(host),
		name: strings.ToLower(owner + "/" + name),
	}
}

// Repo is the cache of one repository.
type Repo struct {
	s    *Store
	host string
	name string
}

// stampChunk bounds the number of IDs in one query.
const stampChunk = 500

// Stamps returns the stored state of the runs with the given IDs. Runs that
// are not cached are absent from the map.
func (r *Repo) Stamps(ctx context.Context, ids []int64) (map[int64]Stamp, error) {
	stamps := make(map[int64]Stamp, len(ids))
	for start := 0; start < len(ids); start += stampChunk {
		chunk := ids[start:min(start+stampChunk, len(ids))]
		args := []any{r.host, r.name}
		for _, id := range chunk {
			args = append(args, id)
		}
		q := `SELECT run_id, run_attempt, status, updated_at FROM runs
			WHERE host = ? AND repo = ? AND run_id IN (?` + strings.Repeat(", ?", len(chunk)-1) + `)`
		rows, err := r.s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("reading cached runs: %w", err)
		}
		for rows.Next() {
			var (
				id      int64
				st      Stamp
				updated sql.NullInt64
			)
			if err := rows.Scan(&id, &st.Attempt, &st.Status, &updated); err != nil {
				rows.Close()
				return nil, fmt.Errorf("reading cached runs: %w", err)
			}
			st.UpdatedAt = fromUnix(updated)
			stamps[id] = st
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, fmt.Errorf("reading cached runs: %w", err)
		}
	}
	return stamps, nil
}

// Save stores a run and replaces its cached jobs with run.Jobs, in one
// transaction, so an interrupted sync never leaves a run with only some of
// its jobs.
func (r *Repo) Save(ctx context.Context, run Run) error {
	err := r.s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO runs (host, repo, run_id, workflow_id, workflow_name, workflow_path,
				event, head_sha, head_branch, run_attempt, status, conclusion,
				created_at, updated_at, html_url)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (host, run_id) DO UPDATE SET
				repo = excluded.repo,
				workflow_id = excluded.workflow_id,
				workflow_name = excluded.workflow_name,
				workflow_path = excluded.workflow_path,
				event = excluded.event,
				head_sha = excluded.head_sha,
				head_branch = excluded.head_branch,
				run_attempt = excluded.run_attempt,
				status = excluded.status,
				conclusion = excluded.conclusion,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at,
				html_url = excluded.html_url`,
			r.host, r.name, run.ID, run.WorkflowID, run.WorkflowName, run.WorkflowPath,
			run.Event, run.HeadSHA, run.HeadBranch, run.Attempt, run.Status, run.Conclusion,
			toUnix(run.CreatedAt), toUnix(run.UpdatedAt), run.URL)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM jobs WHERE host = ? AND run_id = ?", r.host, run.ID); err != nil {
			return err
		}
		ins, err := tx.PrepareContext(ctx, `
			INSERT OR REPLACE INTO jobs (host, job_id, run_id, run_attempt, name, conclusion,
				started_at, completed_at, html_url)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer ins.Close()
		for _, j := range run.Jobs {
			_, err := ins.ExecContext(ctx, r.host, j.ID, run.ID, j.Attempt, j.Name, j.Conclusion,
				toUnix(j.StartedAt), toUnix(j.CompletedAt), j.URL)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("saving run %d: %w", run.ID, err)
	}
	return nil
}

// Delete removes a run and its jobs.
func (r *Repo) Delete(ctx context.Context, runID int64) error {
	err := r.s.inTx(ctx, func(tx *sql.Tx) error {
		return deleteRuns(ctx, tx, r.host, []int64{runID})
	})
	if err != nil {
		return fmt.Errorf("deleting run %d: %w", runID, err)
	}
	return nil
}

func deleteRuns(ctx context.Context, tx *sql.Tx, host string, ids []int64) error {
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "DELETE FROM jobs WHERE host = ? AND run_id = ?", host, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM runs WHERE host = ? AND run_id = ?", host, id); err != nil {
			return err
		}
	}
	return nil
}

// windowClause selects the runs of this repository in w. The bounds are
// truncated to the second, as ghapi lists them.
func (r *Repo) windowClause(w Window) (string, []any) {
	clause := "host = ? AND repo = ? AND created_at BETWEEN ? AND ?"
	args := []any{r.host, r.name, w.Since.Unix(), w.Until.Unix()}
	if w.WorkflowID != 0 {
		clause += " AND workflow_id = ?"
		args = append(args, w.WorkflowID)
	}
	return clause, args
}

// Prune deletes the runs in w that keep does not hold, with their jobs, and
// returns how many it deleted. After a complete listing of w, those are runs
// that were deleted on GitHub.
func (r *Repo) Prune(ctx context.Context, w Window, keep map[int64]bool) (int, error) {
	var gone []int64
	err := r.s.inTx(ctx, func(tx *sql.Tx) error {
		clause, args := r.windowClause(w)
		rows, err := tx.QueryContext(ctx, "SELECT run_id FROM runs WHERE "+clause, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			if !keep[id] {
				gone = append(gone, id)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		return deleteRuns(ctx, tx, r.host, gone)
	})
	if err != nil {
		return 0, fmt.Errorf("removing deleted runs from the cache: %w", err)
	}
	return len(gone), nil
}

// Load returns the cached runs in w with their jobs, newest run first and
// each run's jobs by attempt.
func (r *Repo) Load(ctx context.Context, w Window) ([]Run, error) {
	runs, err := r.loadRuns(ctx, w)
	if err != nil {
		return nil, fmt.Errorf("reading cached runs: %w", err)
	}
	if err := r.loadJobs(ctx, w, runs); err != nil {
		return nil, fmt.Errorf("reading cached jobs: %w", err)
	}
	return runs, nil
}

func (r *Repo) loadRuns(ctx context.Context, w Window) ([]Run, error) {
	clause, args := r.windowClause(w)
	rows, err := r.s.db.QueryContext(ctx, `
		SELECT run_id, workflow_id, workflow_name, workflow_path, event, head_sha, head_branch,
			run_attempt, status, conclusion, created_at, updated_at, html_url
		FROM runs WHERE `+clause+` ORDER BY created_at DESC, run_id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []Run
	for rows.Next() {
		var (
			run              Run
			created, updated sql.NullInt64
		)
		err := rows.Scan(&run.ID, &run.WorkflowID, &run.WorkflowName, &run.WorkflowPath,
			&run.Event, &run.HeadSHA, &run.HeadBranch, &run.Attempt, &run.Status,
			&run.Conclusion, &created, &updated, &run.URL)
		if err != nil {
			return nil, err
		}
		run.CreatedAt, run.UpdatedAt = fromUnix(created), fromUnix(updated)
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

func (r *Repo) loadJobs(ctx context.Context, w Window, runs []Run) error {
	index := make(map[int64]int, len(runs))
	for i, run := range runs {
		index[run.ID] = i
	}
	clause, args := r.windowClause(w)
	rows, err := r.s.db.QueryContext(ctx, `
		SELECT job_id, run_id, run_attempt, name, conclusion, started_at, completed_at, html_url
		FROM jobs WHERE host = ? AND run_id IN (SELECT run_id FROM runs WHERE `+clause+`)
		ORDER BY run_id, run_attempt, job_id`, append([]any{r.host}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			j                  Job
			runID              int64
			started, completed sql.NullInt64
		)
		err := rows.Scan(&j.ID, &runID, &j.Attempt, &j.Name, &j.Conclusion, &started, &completed, &j.URL)
		if err != nil {
			return err
		}
		j.StartedAt, j.CompletedAt = fromUnix(started), fromUnix(completed)
		if i, ok := index[runID]; ok {
			runs[i].Jobs = append(runs[i].Jobs, j)
		}
	}
	return rows.Err()
}

func toUnix(t time.Time) sql.NullInt64 {
	if t.IsZero() {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.Unix(), Valid: true}
}

func fromUnix(n sql.NullInt64) time.Time {
	if !n.Valid {
		return time.Time{}
	}
	return time.Unix(n.Int64, 0).UTC()
}
