package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/cli/go-gh/v2/pkg/repository"
	"github.com/cli/go-gh/v2/pkg/term"
	"github.com/rivo/uniseg"
	xterm "golang.org/x/term"

	"github.com/jjohnvu/gh-flaky/internal/flaky"
	"github.com/jjohnvu/gh-flaky/internal/ghapi"
	"github.com/jjohnvu/gh-flaky/internal/ingest"
	"github.com/jjohnvu/gh-flaky/internal/render"
	"github.com/jjohnvu/gh-flaky/internal/store"
)

// githubAPI is what the CLI needs from the GitHub client.
type githubAPI interface {
	ingest.API
	FindWorkflow(ctx context.Context, arg string) (ghapi.Workflow, error)
}

// deps is everything run takes from outside the process, so tests can
// replace it.
type deps struct {
	// resolveRepo returns the repository to analyze when --repo is not
	// given.
	resolveRepo func() (repository.Repository, error)
	newAPI      func(repository.Repository, ghapi.Options) (githubAPI, error)
	cachePath   func() (string, error)
	now         func() time.Time
	// stdoutTTY and width describe stdout. stderrTTY decides whether
	// progress is shown, and stderrWidth is how much of a line it may take.
	stdoutTTY, stderrTTY bool
	width, stderrWidth   int
}

// systemDeps returns the real dependencies. Terminal detection follows gh:
// GH_FORCE_TTY makes stdout a terminal, which also sets its width.
func systemDeps(stdout, stderr io.Writer) deps {
	d := deps{
		resolveRepo: repository.Current,
		newAPI: func(r repository.Repository, o ghapi.Options) (githubAPI, error) {
			return ghapi.NewForRepo(r, o)
		},
		cachePath:   store.DefaultPath,
		now:         time.Now,
		width:       80,
		stderrWidth: 80,
	}
	if stdout == os.Stdout {
		t := term.FromEnv()
		d.stdoutTTY = t.IsTerminalOutput()
		if w, _, err := t.Size(); err == nil && w > 0 {
			d.width = w
		}
	}
	if f, ok := stderr.(*os.File); ok {
		d.stderrTTY = term.IsTerminal(f)
		// go-gh measures stdout only, which may be piped while stderr is
		// not. golang.org/x/term is what go-gh measures with.
		if w, _, err := xterm.GetSize(int(f.Fd())); err == nil && w > 0 {
			d.stderrWidth = w
		}
	}
	return d
}

// run syncs the cache with GitHub, analyzes the window and prints the
// report.
func run(ctx context.Context, opts Options, stdout, stderr io.Writer, d deps) error {
	until := d.now().UTC().Truncate(time.Second)
	since := until.Add(-time.Duration(opts.Days) * 24 * time.Hour)
	name := opts.Repo.Owner + "/" + opts.Repo.Name

	// synced counts the runs fetched so far, for the message on Ctrl-C,
	// which can come at any step.
	var synced ingest.Stats
	fail := func(err error) error {
		if ctx.Err() != nil {
			return interrupted(synced.Fetched)
		}
		return explain(err, name)
	}

	path, err := d.cachePath()
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, path)
	if err != nil {
		return fail(err)
	}
	defer st.Close()

	p := &progress{w: stderr, tty: d.stderrTTY, width: d.stderrWidth, repo: name}
	client, err := d.newAPI(opts.Repo, ghapi.Options{OnWait: p.wait, OnWarning: p.warn})
	if err != nil {
		return err
	}

	q := ghapi.RunsQuery{Since: since, Until: until}
	if opts.Workflow != "" {
		wf, err := client.FindWorkflow(ctx, opts.Workflow)
		if err != nil {
			return fail(err)
		}
		q.WorkflowID = wf.ID
	}

	repo := st.Repo(opts.Repo.Host, opts.Repo.Owner, opts.Repo.Name)
	synced, err = ingest.Sync(ctx, client, repo, ingest.Options{
		Query:      q,
		Refresh:    opts.Refresh,
		OnProgress: p.sync,
	})
	p.clear()
	if err != nil {
		return fail(err)
	}
	p.done(synced)
	if n := synced.Unverified; n > 0 {
		p.warn(fmt.Sprintf("kept %s cached %s that GitHub did not return, since its answer may be incomplete",
			render.Count(n), plural(n, "run", "runs")))
	}

	// Expiry only keeps the cache small: a report is still right without
	// it.
	if _, err := st.Expire(ctx, until.Add(-maxDays*24*time.Hour)); err != nil {
		if ctx.Err() != nil {
			return fail(err)
		}
		p.warn(err.Error())
	}

	execs, names, runs, err := load(ctx, repo, ingest.Window(q))
	if err != nil {
		return fail(err)
	}
	report := render.Report{
		Host:          opts.Repo.Host,
		Repo:          name,
		Since:         since,
		Until:         until,
		Workflow:      opts.Workflow,
		Runs:          runs,
		Stats:         flaky.Analyze(execs),
		WorkflowNames: names,
	}
	if opts.JSON {
		return render.JSON(stdout, report)
	}
	return render.Table(stdout, report, d.stdoutTTY, d.width)
}

// interrupted is the error for a run stopped by Ctrl-C after fetching the
// jobs of fetched runs.
func interrupted(fetched int) error {
	if fetched == 0 {
		return errors.New("interrupted")
	}
	return fmt.Errorf("interrupted; the %s %s fetched so far %s cached, so running the same command again continues from there",
		render.Count(fetched), plural(fetched, "run", "runs"), plural(fetched, "is", "are"))
}

// explain adds what the user can do about errors GitHub reports for access.
func explain(err error, repo string) error {
	switch {
	case errors.Is(err, ghapi.ErrNotFound):
		return fmt.Errorf("%w\n%s was not found, or your token cannot see it; check the name and `gh auth status`", err, repo)
	case errors.Is(err, ghapi.ErrForbidden):
		return fmt.Errorf("%w\nyour token may lack access to Actions in %s; check `gh auth status`", err, repo)
	}
	return err
}

// load reads the window from the cache as executions for flaky.Analyze. It
// also returns the name of each workflow, by path, and the number of runs
// analyzed.
//
// The key's workflow is the workflow file's path, not its name: names are
// not unique within a repository, and a renamed workflow keeps its path. A
// run without a path is keyed by its name. A path is shown by its runs'
// name, unless its runs disagree, as they do when a workflow is renamed
// within the window; then it is shown by path.
func load(ctx context.Context, repo *store.Repo, w store.Window) ([]flaky.Execution, map[string]string, int, error) {
	var (
		execs []flaky.Execution
		names = map[string]string{}
		runs  int
	)
	err := repo.Load(ctx, w, func(r store.Run) error {
		runs++
		workflow := r.WorkflowPath
		if workflow == "" {
			workflow = r.WorkflowName
		}
		if name, ok := names[workflow]; !ok {
			names[workflow] = r.WorkflowName
		} else if name != r.WorkflowName {
			names[workflow] = ""
		}
		for _, j := range r.Jobs {
			execs = append(execs, flaky.Execution{
				Key:        flaky.Key{Workflow: workflow, Name: j.Name, Event: r.Event},
				SHA:        r.HeadSHA,
				RunID:      r.ID,
				RunCreated: r.CreatedAt,
				Attempt:    j.Attempt,
				Conclusion: j.Conclusion,
				Started:    j.StartedAt,
				Completed:  j.CompletedAt,
				JobID:      j.ID,
				URL:        j.URL,
			})
		}
		return nil
	})
	return execs, names, runs, err
}

// progress reports the sync on stderr. The progress line is shown only on
// a terminal, where it is redrawn in place. Waits and warnings are always
// shown, each on a line of its own: a wait of up to an hour with no output
// would look like a hang, in a terminal or in a CI log.
//
// The line is redrawn with a carriage return and cleared with spaces rather
// than escape sequences, which a Windows console shows as text unless they
// are enabled for stderr. It is cut to the terminal's width, less one
// column: a line that wraps cannot be redrawn with a carriage return.
type progress struct {
	w     io.Writer
	tty   bool
	width int
	repo  string
	// drawn is the width of the progress line on screen, or zero.
	drawn int
}

func (p *progress) sync(s ingest.Stats, covered float64) {
	if !p.tty {
		return
	}
	line := fmt.Sprintf("Syncing %s: %d%% of the window, %s %s listed, %s fetched",
		p.repo, int(100*covered), render.Count(s.Listed), plural(s.Listed, "run", "runs"), render.Count(s.Fetched))
	// The line never gets shorter, since the counts only grow, so drawing
	// over it leaves nothing behind.
	line = render.Clip(line, max(p.width, 20)-1)
	fmt.Fprint(p.w, "\r"+line)
	p.drawn = max(p.drawn, uniseg.StringWidth(line))
}

// clear erases the progress line, if one is drawn.
func (p *progress) clear() {
	if p.drawn > 0 {
		fmt.Fprint(p.w, "\r"+strings.Repeat(" ", p.drawn)+"\r")
		p.drawn = 0
	}
}

func (p *progress) wait(w ghapi.Wait) {
	p.clear()
	fmt.Fprintf(p.w, "%s; waiting %s, until %s\n", w.Reason, render.Duration(w.Duration), w.Until.Format("15:04:05"))
}

func (p *progress) warn(msg string) {
	p.clear()
	fmt.Fprintf(p.w, "warning: %s\n", msg)
}

// done prints what the sync did, on a terminal.
func (p *progress) done(s ingest.Stats) {
	if !p.tty {
		return
	}
	fmt.Fprintf(p.w, "Synced %s %s: %s fetched, %s from the cache",
		render.Count(s.Listed), plural(s.Listed, "run", "runs"), render.Count(s.Fetched), render.Count(s.Unchanged))
	if s.Missing > 0 {
		fmt.Fprintf(p.w, ", %s no longer on GitHub", render.Count(s.Missing))
	}
	if s.Removed > 0 {
		fmt.Fprintf(p.w, ", %s removed from the cache", render.Count(s.Removed))
	}
	fmt.Fprintln(p.w)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
