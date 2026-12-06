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
// reaches it through go-gh's REST client, as in production. Its clock is a
// fakeClock at t0 unless clk is given.
func newTestClient(t *testing.T, handler http.Handler, opts Options, clk ...*fakeClock) *Client {
	t.Helper()
	return newTestClientTimeout(t, handler, opts, 0, clk...)
}

// newTestClientTimeout is newTestClient with a per-request timeout.
func newTestClientTimeout(t *testing.T, handler http.Handler, opts Options, timeout time.Duration, clk ...*fakeClock) *Client {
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
		Timeout:      timeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(rest, nodeRepo, opts)
	c.clock = &fakeClock{now: t0}
	if len(clk) > 0 {
		c.clock = clk[0]
	}
	return c
}

// collectRuns lists runs and returns them with every page and whether the
// listing was complete.
func collectRuns(ctx context.Context, c *Client, q RunsQuery) ([]Run, []RunsPage, bool, error) {
	var (
		runs  []Run
		pages []RunsPage
	)
	complete, err := c.ListRuns(ctx, q, func(p RunsPage) error {
		runs = append(runs, p.Runs...)
		pages = append(pages, p)
		return nil
	})
	return runs, pages, complete, err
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

// checkRequest reports a request whose path or query differs from the
// expected ones, and answers it with 418 so the client fails at once.
func checkRequest(t *testing.T, w http.ResponseWriter, r *http.Request, path, query string) bool {
	t.Helper()
	if r.URL.Path != path || r.URL.RawQuery != query {
		t.Errorf("request to %s?%s, want %s?%s", r.URL.Path, r.URL.RawQuery, path, query)
		w.WriteHeader(http.StatusTeapot)
		return false
	}
	return true
}
