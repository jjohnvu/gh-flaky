package ghapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
	"github.com/cli/go-gh/v2/pkg/repository"
)

const testToken = "test-token"

var (
	nodeRepo = repository.Repository{Host: "github.com", Owner: "nodejs", Name: "node"}
	t0       = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
)

// fakeClock advances only when Sleep is called, and records every sleep.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	slept []time.Duration
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.slept = append(f.slept, d)
	f.now = f.now.Add(d)
	return nil
}

func (f *fakeClock) sleeps() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.slept...)
}

// redirect sends every request to target, keeping its path and query. The
// client under test still builds real api.github.com URLs, and pagination
// links in responses can use them too.
type redirect struct{ target *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = r.target.Scheme
	req.URL.Host = r.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

// newTestClient serves handler from a local server and returns a Client that
// reaches it through go-gh's REST client, as in production.
func newTestClient(t *testing.T, handler http.Handler, opts Options) *Client {
	t.Helper()
	// go-gh reads api_host from the gh config; keep the developer's config
	// out of the tests.
	t.Setenv("GH_CONFIG_DIR", t.TempDir())

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	rest, err := api.NewRESTClient(api.ClientOptions{
		Host:         "github.com",
		AuthToken:    testToken,
		Transport:    redirect{target},
		LogIgnoreEnv: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Clock == nil {
		opts.Clock = &fakeClock{now: t0}
	}
	return New(rest, nodeRepo, opts)
}

// collectRuns lists runs and returns them with the Total of every page.
func collectRuns(ctx context.Context, c *Client, q RunsQuery) ([]Run, []int, error) {
	var (
		runs   []Run
		totals []int
	)
	err := c.ListRuns(ctx, q, func(p RunsPage) error {
		runs = append(runs, p.Runs...)
		totals = append(totals, p.Total)
		return nil
	})
	return runs, totals, err
}

// serveFile responds with a recorded fixture from testdata.
func serveFile(t *testing.T, w http.ResponseWriter, name string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		// Handlers run outside the test goroutine, so they cannot call
		// t.Fatal. 418 is not retried, so the request fails at once.
		t.Error(err)
		w.WriteHeader(http.StatusTeapot)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(body)
}

// writeJSON writes body as a JSON response with the given status.
func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
