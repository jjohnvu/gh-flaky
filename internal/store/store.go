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

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// schemaVersion is kept in the database's user_version. A database with
// any other version is emptied and rebuilt.
const schemaVersion = 1

// busyTimeout is how long a statement waits for another connection or
// process to release the database.
const busyTimeout = 5 * time.Second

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
	// Pending reports that at least one cached job had not completed when
	// it was saved.
	Pending bool
}

// Window selects runs by creation time.
type Window struct {
	// Since and Until bound the creation time, both inclusive, at
	// one-second precision.
	Since, Until time.Time
	// WorkflowID limits the runs to one workflow when non-zero.
	WorkflowID int64
}

// Store is an open cache database. It is safe for concurrent use, and other
// processes may use the same file at the same time.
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
// A new directory and a new file are readable only by the user, since the
// cache holds branch and job names from private repositories.
func Open(ctx context.Context, path string) (*Store, error) {
	// The driver reads everything after a '?' as options, and SQLite reads
	// a name that starts with "file:" as a URI.
	if strings.ContainsRune(path, '?') || strings.HasPrefix(path, "file:") {
		return nil, fmt.Errorf("cache path %q must not contain '?' or start with \"file:\"", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("creating cache directory: %w", err)
	}
	// SQLite creates its -wal and -shm files with the permissions of the
	// database file, so creating that first covers all three.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening cache %s: %w", path, err)
	}
	f.Close()

	// The busy timeout makes a statement wait for another process instead
	// of failing. Write transactions take the write lock when they begin,
	// so two writers cannot both read and then deadlock upgrading. NORMAL
	// sync can lose the last transactions in a power cut, which a cache can
	// afford.
	dsn := fmt.Sprintf("%s?_busy_timeout=%d&_synchronous=NORMAL&_txlock=immediate",
		path, busyTimeout.Milliseconds())
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening cache %s: %w", path, err)
	}
	s := &Store{db: db}
	if err := s.useWAL(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("opening cache %s: %w", path, err)
	}
	if err := s.prepare(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("opening cache %s: %w", path, err)
	}
	return s, nil
}

// useWAL switches the file to write-ahead logging, which lets one process
// read while another writes. The mode is stored in the file, so this is set
// once rather than on every connection. Changing it needs the file to
// itself, and SQLite reports BUSY at once instead of waiting when another
// process has it open, so the switch is retried here.
func (s *Store) useWAL(ctx context.Context) error {
	deadline := time.Now().Add(busyTimeout)
	for {
		var mode string
		err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode)
		if err == nil {
			if !strings.EqualFold(mode, "wal") {
				return fmt.Errorf("journal mode is %q, want wal", mode)
			}
			return nil
		}
		if !isBusy(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func isBusy(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_BUSY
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

// Expire deletes the runs of every repository created before before, with
// their jobs, and returns how many it deleted. GitHub keeps runs for at most
// 400 days, so runs older than that can never be listed again and would
// otherwise stay in the cache for good. SQLite reuses the freed space; the
// file does not shrink.
func (s *Store) Expire(ctx context.Context, before time.Time) (int, error) {
	var n int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		cutoff := before.Unix()
		_, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE (host, run_id) IN
			(SELECT host, run_id FROM runs WHERE created_at < ?)`, cutoff)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "DELETE FROM runs WHERE created_at < ?", cutoff)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("removing expired runs from the cache: %w", err)
	}
	return int(n), nil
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

// stampsQuery selects the stamps of n runs. The unary + on repo keeps
// SQLite from choosing the (host, repo, created_at) index, which would read
// every cached run of the repository, over the primary key. Without
// statistics it makes that choice once the IN list is long.
func stampsQuery(n int) string {
	return `SELECT run_id, run_attempt, status, updated_at,
			EXISTS (SELECT 1 FROM jobs
				WHERE jobs.host = runs.host AND jobs.run_id = runs.run_id AND jobs.conclusion = '')
		FROM runs
		WHERE host = ? AND +repo = ? AND run_id IN (?` + strings.Repeat(", ?", n-1) + `)`
}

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
		rows, err := r.s.db.QueryContext(ctx, stampsQuery(len(chunk)), args...)
		if err != nil {
			return nil, fmt.Errorf("reading cached runs: %w", err)
		}
		for rows.Next() {
			var (
				id      int64
				st      Stamp
				updated sql.NullInt64
			)
			if err := rows.Scan(&id, &st.Attempt, &st.Status, &updated, &st.Pending); err != nil {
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

// windowClause selects the runs of this repository in w, with column names
// prefixed by prefix. The bounds are truncated to the second, as ghapi
// lists them.
func (r *Repo) windowClause(w Window, prefix string) (string, []any) {
	clause := fmt.Sprintf("%[1]shost = ? AND %[1]srepo = ? AND %[1]screated_at BETWEEN ? AND ?", prefix)
	args := []any{r.host, r.name, w.Since.Unix(), w.Until.Unix()}
	if w.WorkflowID != 0 {
		clause += fmt.Sprintf(" AND %sworkflow_id = ?", prefix)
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
		var err error
		if gone, err = r.unlisted(ctx, tx, w, keep); err != nil {
			return err
		}
		for _, id := range gone {
			if _, err := tx.ExecContext(ctx, "DELETE FROM jobs WHERE host = ? AND run_id = ?", r.host, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM runs WHERE host = ? AND run_id = ?", r.host, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("removing deleted runs from the cache: %w", err)
	}
	return len(gone), nil
}

// Unlisted returns how many runs in w keep does not hold: the number Prune
// would delete, without deleting them.
func (r *Repo) Unlisted(ctx context.Context, w Window, keep map[int64]bool) (int, error) {
	ids, err := r.unlisted(ctx, r.s.db, w, keep)
	if err != nil {
		return 0, fmt.Errorf("reading the cache: %w", err)
	}
	return len(ids), nil
}

// querier is what *sql.DB and *sql.Tx share for reading.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// unlisted returns the IDs of the runs in w that keep does not hold.
func (r *Repo) unlisted(ctx context.Context, q querier, w Window, keep map[int64]bool) ([]int64, error) {
	clause, args := r.windowClause(w, "")
	rows, err := q.QueryContext(ctx, "SELECT run_id FROM runs WHERE "+clause, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if !keep[id] {
			ids = append(ids, id)
		}
	}
	return ids, errors.Join(rows.Err(), rows.Close())
}

// Load passes each cached run in w to visit, with its jobs, newest run
// first and each run's jobs by attempt. An error from visit stops the load
// and is returned as is.
//
// Runs are read one at a time, so memory does not grow with the window.
// They come from a single query, which sees one snapshot of the cache: a
// sync saving at the same time never mixes one version of a run with
// another's jobs. visit may use the Store.
func (r *Repo) Load(ctx context.Context, w Window, visit func(Run) error) error {
	clause, args := r.windowClause(w, "r.")
	rows, err := r.s.db.QueryContext(ctx, `
		SELECT r.run_id, r.workflow_id, r.workflow_name, r.workflow_path, r.event,
			r.head_sha, r.head_branch, r.run_attempt, r.status, r.conclusion,
			r.created_at, r.updated_at, r.html_url,
			j.job_id, j.run_attempt, j.name, j.conclusion, j.started_at, j.completed_at, j.html_url
		FROM runs r LEFT JOIN jobs j ON j.host = r.host AND j.run_id = r.run_id
		WHERE `+clause+`
		ORDER BY r.created_at DESC, r.run_id DESC, j.run_attempt, j.job_id`, args...)
	if err != nil {
		return fmt.Errorf("reading the cache: %w", err)
	}
	defer rows.Close()

	var (
		run  Run
		have bool
	)
	for rows.Next() {
		var (
			row                Run
			created, updated   sql.NullInt64
			jobID, jobAttempt  sql.NullInt64
			name, concl, url   sql.NullString
			started, completed sql.NullInt64
		)
		err := rows.Scan(&row.ID, &row.WorkflowID, &row.WorkflowName, &row.WorkflowPath, &row.Event,
			&row.HeadSHA, &row.HeadBranch, &row.Attempt, &row.Status, &row.Conclusion,
			&created, &updated, &row.URL,
			&jobID, &jobAttempt, &name, &concl, &started, &completed, &url)
		if err != nil {
			return fmt.Errorf("reading the cache: %w", err)
		}
		if !have || row.ID != run.ID {
			if have {
				if err := visit(run); err != nil {
					return err
				}
			}
			run, have = row, true
			run.CreatedAt, run.UpdatedAt = fromUnix(created), fromUnix(updated)
		}
		if jobID.Valid {
			run.Jobs = append(run.Jobs, Job{
				ID:          jobID.Int64,
				Attempt:     int(jobAttempt.Int64),
				Name:        name.String,
				Conclusion:  concl.String,
				StartedAt:   fromUnix(started),
				CompletedAt: fromUnix(completed),
				URL:         url.String,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading the cache: %w", err)
	}
	if have {
		return visit(run)
	}
	return nil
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
