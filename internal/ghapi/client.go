// Package ghapi reads GitHub Actions workflow runs and jobs through the REST
// API. It handles pagination, waits out rate limits and retries transient
// failures, so callers see plain slices of runs and jobs.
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

// Requester issues one REST request. go-gh's *api.RESTClient implements it:
// it resolves paths against the host's API URL, passes absolute URLs (such
// as pagination links) through, adds authentication, and turns non-2xx
// responses into *api.HTTPError.
type Requester interface {
	RequestWithContext(ctx context.Context, method, path string, body io.Reader) (*http.Response, error)
}

// Clock is the source of time for rate-limit waits. Tests replace it so they
// never sleep.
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

// Options configures a Client. The zero value is ready to use.
type Options struct {
	// Clock defaults to the system clock.
	Clock Clock
	// Notify receives messages the user should see, such as why the client
	// is waiting. Nil discards them.
	Notify func(msg string)
	// Reserve is how many requests of the hourly quota to leave unused.
	// When fewer remain, the client waits for the quota to reset. Defaults
	// to 50, so other gh commands keep working during a long sync.
	Reserve int
	// MaxRetries bounds retries of one request after a rate-limit or
	// server error. Defaults to 5.
	MaxRetries int
}

// Client reads Actions data for one repository. It is not safe for
// concurrent use: GitHub asks clients to make requests for one token
// serially, so there is nothing to gain from it.
type Client struct {
	rest       Requester
	repo       repository.Repository
	clock      Clock
	notify     func(string)
	reserve    int
	maxRetries int

	// Quota as of the last response. known is false until a response
	// carried rate-limit headers; GitHub Enterprise Server may not send
	// them at all.
	quota struct {
		known     bool
		remaining int
		reset     time.Time
	}
	requests int
}

// New returns a client for repo that sends requests through rest.
func New(rest Requester, repo repository.Repository, opts Options) *Client {
	c := &Client{
		rest:       rest,
		repo:       repo,
		clock:      opts.Clock,
		notify:     opts.Notify,
		reserve:    opts.Reserve,
		maxRetries: opts.MaxRetries,
	}
	if c.clock == nil {
		c.clock = realClock{}
	}
	if c.notify == nil {
		c.notify = func(string) {}
	}
	if c.reserve <= 0 {
		c.reserve = 50
	}
	if c.maxRetries <= 0 {
		c.maxRetries = 5
	}
	return c
}

// NewForRepo returns a client that authenticates the way gh does for
// repo's host.
func NewForRepo(repo repository.Repository, opts Options) (*Client, error) {
	rest, err := api.NewRESTClient(api.ClientOptions{Host: repo.Host})
	if err != nil {
		return nil, err
	}
	return New(rest, repo, opts), nil
}

// Requests returns how many HTTP requests the client has sent, retries
// included.
func (c *Client) Requests() int { return c.requests }

// repoPath returns the API path for the repository followed by suffix.
func (c *Client) repoPath(suffix string) string {
	return fmt.Sprintf("repos/%s/%s/%s", c.repo.Owner, c.repo.Name, suffix)
}

// getPages fetches path and every following page, decoding each page into a
// fresh T and passing it to visit. Returning false from visit stops early.
func getPages[T any](ctx context.Context, c *Client, path string, visit func(T) bool) error {
	for path != "" {
		var page T
		next, err := c.get(ctx, path, &page)
		if err != nil {
			return err
		}
		if !visit(page) {
			return nil
		}
		path = next
	}
	return nil
}

// get fetches one page into v and returns the URL of the next page, or "" if
// there is none.
func (c *Client) get(ctx context.Context, path string, v any) (next string, err error) {
	for attempt := 0; ; attempt++ {
		if err := c.waitForQuota(ctx); err != nil {
			return "", err
		}

		c.requests++
		resp, err := c.rest.RequestWithContext(ctx, http.MethodGet, path, nil)
		if err != nil {
			var httpErr *api.HTTPError
			if !errors.As(err, &httpErr) {
				return "", err
			}
			c.observe(httpErr.Headers)
			wait, why, retry := c.retryDelay(httpErr, attempt)
			if !retry || attempt >= c.maxRetries {
				return "", err
			}
			c.notify(fmt.Sprintf("%s; retrying in %s", why, wait.Round(time.Second)))
			if err := c.clock.Sleep(ctx, wait); err != nil {
				return "", err
			}
			continue
		}

		c.observe(resp.Header)
		err = json.NewDecoder(resp.Body).Decode(v)
		resp.Body.Close()
		if err != nil {
			return "", fmt.Errorf("decoding response from %s: %w", path, err)
		}
		return nextLink(resp.Header.Get("Link")), nil
	}
}

// observe records the quota reported by a response.
func (c *Client) observe(h http.Header) {
	remaining, err1 := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	reset, err2 := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if err1 != nil || err2 != nil {
		return
	}
	c.quota.known = true
	c.quota.remaining = remaining
	c.quota.reset = time.Unix(reset, 0)
}

// waitForQuota sleeps until the quota resets when fewer than the reserve of
// requests remain.
func (c *Client) waitForQuota(ctx context.Context) error {
	if !c.quota.known || c.quota.remaining >= c.reserve {
		return nil
	}
	wait := c.quota.reset.Sub(c.clock.Now()) + time.Second
	if wait <= 0 {
		return nil
	}
	c.notify(fmt.Sprintf("GitHub API rate limit: %d requests left; waiting %s until it resets at %s",
		c.quota.remaining, wait.Round(time.Second), c.quota.reset.Local().Format("15:04")))
	if err := c.clock.Sleep(ctx, wait); err != nil {
		return err
	}
	// The next response reports the new quota.
	c.quota.known = false
	return nil
}

// retryDelay decides whether a failed request is worth retrying and after
// how long, following GitHub's guidance for rate limits:
// https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api
func (c *Client) retryDelay(err *api.HTTPError, attempt int) (wait time.Duration, why string, retry bool) {
	switch err.StatusCode {
	case http.StatusForbidden, http.StatusTooManyRequests:
		if s, convErr := strconv.Atoi(err.Headers.Get("Retry-After")); convErr == nil && s >= 0 {
			return time.Duration(s) * time.Second, "GitHub API secondary rate limit", true
		}
		if err.Headers.Get("X-RateLimit-Remaining") == "0" {
			wait := c.quota.reset.Sub(c.clock.Now()) + time.Second
			return max(wait, time.Second), "GitHub API rate limit exhausted", true
		}
		if err.StatusCode == http.StatusTooManyRequests ||
			strings.Contains(strings.ToLower(err.Message), "secondary rate limit") {
			// No hint from GitHub: wait at least a minute, then back off.
			return backoff(time.Minute, 15*time.Minute, attempt), "GitHub API secondary rate limit", true
		}
		// A plain 403 is a permission problem; retrying will not help.
		return 0, "", false
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return backoff(time.Second, 30*time.Second, attempt),
			fmt.Sprintf("GitHub API returned HTTP %d", err.StatusCode), true
	default:
		return 0, "", false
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
