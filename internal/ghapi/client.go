// Package ghapi reads GitHub Actions workflow runs and jobs through the REST
// API. It handles pagination, waits out rate limits and retries transient
// failures, so callers see plain runs and jobs.
package ghapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
	"github.com/cli/go-gh/v2/pkg/repository"
)

// requestTimeout bounds one request, including reading its body, so a
// stalled connection fails and is retried instead of hanging.
const requestTimeout = time.Minute

// Requester issues one REST request. go-gh's *api.RESTClient implements it:
// it resolves paths against the host's API URL, passes absolute URLs (such
// as pagination links) through, adds authentication, and turns non-2xx
// responses into *api.HTTPError.
//
// It cannot set per-request headers, and go-gh reports a 304 as an error, so
// conditional requests with ETags will need a wider interface.
type Requester interface {
	RequestWithContext(ctx context.Context, method, path string, body io.Reader) (*http.Response, error)
}

// Clock is the source of time for waits. Tests replace it so they never
// sleep.
type Clock interface {
	Now() time.Time
	// Sleep waits for d or until ctx is done, whichever comes first.
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Wait describes a pause the client is about to take.
type Wait struct {
	// Reason says why, for example "GitHub API rate limit: 49 requests
	// left" or "GitHub API returned HTTP 502".
	Reason   string
	Duration time.Duration
}

// Options configures a Client. The zero value is ready to use.
type Options struct {
	// Clock defaults to the system clock.
	Clock Clock
	// OnWait is called before every pause for a rate limit or a retry, so
	// the caller can tell the user why nothing is happening.
	OnWait func(Wait)
	// OnWarning receives problems that do not stop the work, such as runs
	// that could not be listed.
	OnWarning func(msg string)
	// Reserve is how many requests of the hourly quota to leave unused.
	// When that few remain, the client waits for the quota to reset, so
	// other gh commands keep working during a long sync. Defaults to 50; a
	// negative value keeps no reserve.
	Reserve int
	// MaxRetries bounds retries of one request after a rate limit, a server
	// error or a network error. Defaults to 5; a negative value disables
	// retries.
	MaxRetries int
}

// Client reads Actions data for one repository. It is not safe for
// concurrent use: GitHub asks clients to make requests for one token
// serially, so there is nothing to gain from it.
type Client struct {
	rest       Requester
	repo       repository.Repository
	clock      Clock
	onWait     func(Wait)
	onWarning  func(string)
	reserve    int
	maxRetries int
	// runCap is how many runs the run list returns for one filtered query.
	// It is a field only so tests can lower it.
	runCap int

	quota    quota
	requests int
}

// quota is the rate limit as of the last response that reported one.
type quota struct {
	// known is false until a response carries rate-limit headers. GitHub
	// Enterprise Server may not send them at all.
	known     bool
	remaining int
	// reset is on the local clock; see observe.
	reset time.Time
}

// New returns a client for repo that sends requests through rest.
func New(rest Requester, repo repository.Repository, opts Options) *Client {
	c := &Client{
		rest:       rest,
		repo:       repo,
		clock:      opts.Clock,
		onWait:     opts.OnWait,
		onWarning:  opts.OnWarning,
		reserve:    defaultInt(opts.Reserve, 50),
		maxRetries: defaultInt(opts.MaxRetries, 5),
		runCap:     1000,
	}
	if c.clock == nil {
		c.clock = realClock{}
	}
	if c.onWait == nil {
		c.onWait = func(Wait) {}
	}
	if c.onWarning == nil {
		c.onWarning = func(string) {}
	}
	return c
}

// defaultInt returns def for zero, zero for negative values, and v
// otherwise.
func defaultInt(v, def int) int {
	switch {
	case v == 0:
		return def
	case v < 0:
		return 0
	default:
		return v
	}
}

// NewForRepo returns a client that authenticates the way gh does for
// repo's host.
func NewForRepo(repo repository.Repository, opts Options) (*Client, error) {
	rest, err := api.NewRESTClient(api.ClientOptions{Host: repo.Host, Timeout: requestTimeout})
	if err != nil {
		return nil, err
	}
	return New(rest, repo, opts), nil
}

// Requests returns how many HTTP requests the client has sent, retries
// included.
func (c *Client) Requests() int { return c.requests }

// Quota returns the remaining requests and the local time the quota resets,
// as of the last response. ok is false if no response has reported them.
func (c *Client) Quota() (remaining int, reset time.Time, ok bool) {
	return c.quota.remaining, c.quota.reset, c.quota.known
}

// repoPath returns the API path for the repository followed by suffix.
func (c *Client) repoPath(suffix string) string {
	return fmt.Sprintf("repos/%s/%s/%s", c.repo.Owner, c.repo.Name, suffix)
}

// getPages fetches path and every following page, decoding each page into a
// fresh T and passing it to visit. visit returns false to stop early, or an
// error to stop and return it.
func getPages[T any](ctx context.Context, c *Client, path string, visit func(T) (bool, error)) error {
	fetched := map[string]bool{}
	for path != "" {
		if fetched[path] {
			return fmt.Errorf("pagination loop: %s was already fetched", path)
		}
		fetched[path] = true

		var page T
		next, err := c.get(ctx, path, &page)
		if err != nil {
			return err
		}
		more, err := visit(page)
		if err != nil || !more {
			return err
		}
		path = next
	}
	return nil
}

// get fetches one page into v and returns the URL of the next page, or "" if
// there is none.
func (c *Client) get(ctx context.Context, path string, v any) (string, error) {
	for attempt := 0; ; attempt++ {
		if err := c.waitForQuota(ctx); err != nil {
			return "", err
		}

		next, wait, retry, err := c.try(ctx, path, v, attempt)
		if err == nil {
			return next, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if !retry || attempt >= c.maxRetries {
			return "", err
		}
		if err := c.pause(ctx, wait); err != nil {
			return "", err
		}
	}
}

// try sends one request. On failure it also says whether and after how long
// to retry.
func (c *Client) try(ctx context.Context, path string, v any, attempt int) (next string, wait Wait, retry bool, err error) {
	c.requests++
	resp, err := c.rest.RequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		var httpErr *api.HTTPError
		if errors.As(err, &httpErr) {
			c.observe(httpErr.Headers)
			wait, retry = c.retryDelay(httpErr, attempt)
			return "", wait, retry, err
		}
		// Connection resets, timeouts and the like. GET is idempotent.
		return "", Wait{
			Reason:   fmt.Sprintf("request failed: %v", err),
			Duration: backoff(time.Second, 30*time.Second, attempt),
		}, true, err
	}

	c.observe(resp.Header)
	err = json.NewDecoder(resp.Body).Decode(v)
	resp.Body.Close()
	if err != nil {
		// Usually a body cut off mid-transfer.
		return "", Wait{
			Reason:   "could not read the GitHub API response",
			Duration: backoff(time.Second, 30*time.Second, attempt),
		}, true, fmt.Errorf("reading response from %s: %w", path, err)
	}
	return nextLink(resp.Header.Get("Link")), Wait{}, false, nil
}

func (c *Client) pause(ctx context.Context, w Wait) error {
	c.onWait(w)
	return c.clock.Sleep(ctx, w.Duration)
}

// observe records the quota a response reports. The reset time is converted
// to the local clock through the response's Date header, so waits are right
// even when the local clock is off.
func (c *Client) observe(h http.Header) {
	remaining, err := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	if err != nil {
		return
	}
	resetUnix, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil {
		// Without a reset time an older one would be stale.
		c.quota = quota{}
		return
	}
	reset := time.Unix(resetUnix, 0)
	if date, err := http.ParseTime(h.Get("Date")); err == nil {
		reset = c.clock.Now().Add(reset.Sub(date))
	}
	c.quota = quota{known: true, remaining: remaining, reset: reset}
}

// waitForQuota sleeps until the quota resets when no more than the reserve
// of requests remain.
func (c *Client) waitForQuota(ctx context.Context) error {
	if !c.quota.known || c.quota.remaining > c.reserve {
		return nil
	}
	d := c.quota.reset.Sub(c.clock.Now()) + time.Second
	if d <= 0 {
		return nil
	}
	err := c.pause(ctx, Wait{
		Reason:   fmt.Sprintf("GitHub API rate limit: %d requests left", c.quota.remaining),
		Duration: d,
	})
	// The next response reports the new quota.
	c.quota.known = false
	return err
}

// retryDelay decides whether a failed request is worth retrying and after
// how long, following GitHub's guidance for rate limits:
// https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api
// observe must already have run on err's headers.
func (c *Client) retryDelay(err *api.HTTPError, attempt int) (Wait, bool) {
	secondary := func() Wait {
		// No hint from GitHub: wait at least a minute, then back off.
		return Wait{Reason: "GitHub API secondary rate limit", Duration: backoff(time.Minute, 15*time.Minute, attempt)}
	}

	switch err.StatusCode {
	case http.StatusForbidden, http.StatusTooManyRequests:
		if s, convErr := strconv.Atoi(err.Headers.Get("Retry-After")); convErr == nil && s >= 0 {
			return Wait{Reason: "GitHub API secondary rate limit", Duration: time.Duration(s) * time.Second}, true
		}
		if err.Headers.Get("X-RateLimit-Remaining") == "0" {
			if !c.quota.known {
				// No usable reset time in the response.
				w := secondary()
				w.Reason = "GitHub API rate limit exhausted"
				return w, true
			}
			d := c.quota.reset.Sub(c.clock.Now()) + time.Second
			return Wait{Reason: "GitHub API rate limit exhausted", Duration: max(d, time.Second)}, true
		}
		msg := strings.ToLower(err.Message)
		if err.StatusCode == http.StatusTooManyRequests ||
			strings.Contains(msg, "secondary rate limit") ||
			// Older GitHub Enterprise Server releases word it this way.
			strings.Contains(msg, "abuse detection") {
			return secondary(), true
		}
		// A plain 403 is a permission problem; retrying will not help.
		return Wait{}, false
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return Wait{
			Reason:   fmt.Sprintf("GitHub API returned HTTP %d", err.StatusCode),
			Duration: backoff(time.Second, 30*time.Second, attempt),
		}, true
	default:
		return Wait{}, false
	}
}

// backoff returns base * 2^attempt, capped at limit.
func backoff(base, limit time.Duration, attempt int) time.Duration {
	d := base
	for range attempt {
		d *= 2
		if d >= limit {
			return limit
		}
	}
	return d
}

var linkNextRE = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// nextLink extracts the rel="next" URL from a Link header.
func nextLink(header string) string {
	if m := linkNextRE.FindStringSubmatch(header); m != nil {
		return m[1]
	}
	return ""
}
