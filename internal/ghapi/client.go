// Package ghapi reads GitHub Actions workflow runs and jobs through the REST
// API. It handles pagination, waits out rate limits and retries transient
// failures, so callers see plain runs and jobs.
package ghapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
	"github.com/cli/go-gh/v2/pkg/repository"
)

const (
	// requestTimeout bounds one request, including reading its body, so a
	// stalled connection fails and is retried instead of hanging.
	requestTimeout = time.Minute
	// maxWait bounds every pause, apart from a second of margin added to
	// waits for a reset. GitHub's rate-limit window is an hour, so a longer
	// wait can only come from a bad header or clock.
	maxWait = time.Hour
	// defaultReserve is how many requests of the quota are left unused.
	defaultReserve = 50
	// defaultMaxRetries bounds retries of one request.
	defaultMaxRetries = 5
)

// Errors that callers can test for with errors.Is. The returned error also
// wraps the underlying error from go-gh.
var (
	// ErrNotFound means the repository, workflow or run does not exist, or
	// the token cannot see it.
	ErrNotFound = errors.New("not found")
	// ErrForbidden means the token lacks permission, for example the
	// actions:read scope on a private repository.
	ErrForbidden = errors.New("forbidden")
)

// apiError tags an error with one of the sentinel errors above while keeping
// its message.
type apiError struct {
	kind error
	err  error
}

func (e *apiError) Error() string   { return e.err.Error() }
func (e *apiError) Unwrap() []error { return []error{e.kind, e.err} }

// requester issues one REST request. go-gh's *api.RESTClient implements it:
// it resolves paths against the host's API URL, passes absolute URLs (such
// as pagination links) through, adds authentication, and turns non-2xx
// responses into *api.HTTPError.
//
// It cannot set per-request headers, and go-gh reports a 304 as an error, so
// conditional requests with ETags would need a wider interface.
type requester interface {
	RequestWithContext(ctx context.Context, method, path string, body io.Reader) (*http.Response, error)
}

// clock is the source of time for waits. Tests replace it so they never
// sleep.
type clock interface {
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
	// Until is when the pause ends, on the local clock.
	Until time.Time
}

// Options configures a Client. The zero value is ready to use.
type Options struct {
	// OnWait is called before every pause for a rate limit or a retry, so
	// the caller can tell the user why nothing is happening.
	OnWait func(Wait)
	// OnWarning receives problems that do not stop the work, such as runs
	// that could not be listed.
	OnWarning func(msg string)
	// Reserve is how many requests of the hourly quota to leave unused.
	// When that few remain, the client waits for the quota to reset, so
	// other gh commands keep working during a long sync. Zero means the
	// default of 50; a negative value keeps no reserve.
	Reserve int
	// MaxRetries bounds retries of one request after a rate limit, a server
	// error, a network error or a response that could not be read. Zero
	// means the default of 5; a negative value disables retries.
	MaxRetries int
}

// Client reads Actions data for one repository. It is not safe for
// concurrent use: GitHub asks clients to make requests for one token
// serially, so there is nothing to gain from it. Callbacks such as the one
// passed to ListRuns may call other methods of the same Client.
type Client struct {
	rest       requester
	repo       repository.Repository
	clock      clock
	onWait     func(Wait)
	onWarning  func(string)
	reserve    int
	maxRetries int
	// runCap is how many runs the run list returns for one filtered query.
	// It is a field only so tests can lower it.
	runCap int
	// jobPageSizes are the page sizes ListJobs tries, largest first. GitHub
	// can fail with a 5xx on a page of a large run at 100 jobs per page,
	// every time, while serving the same jobs in smaller pages. It is a
	// field only so tests can change it.
	jobPageSizes []int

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

// NewForRepo returns a client for repo that authenticates the way gh does
// for repo's host.
func NewForRepo(repo repository.Repository, opts Options) (*Client, error) {
	rest, err := api.NewRESTClient(api.ClientOptions{Host: repo.Host, Timeout: requestTimeout})
	if err != nil {
		return nil, err
	}
	return newClient(rest, repo, opts), nil
}

func newClient(rest requester, repo repository.Repository, opts Options) *Client {
	c := &Client{
		rest:       rest,
		repo:       repo,
		clock:      realClock{},
		onWait:     opts.OnWait,
		onWarning:  opts.OnWarning,
		reserve:    defaultInt(opts.Reserve, defaultReserve),
		maxRetries: defaultInt(opts.MaxRetries, defaultMaxRetries),
		runCap:     1000,

		jobPageSizes: []int{100, 50, 25},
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

// Requests returns how many requests the client has attempted, retries
// included.
func (c *Client) Requests() int { return c.requests }

// Quota returns the remaining requests and the local time the quota resets.
// ok is false when the last response that reported a quota is not usable:
// none has been seen yet, the last one lacked a reset time, or the client
// has just waited for a reset and not yet seen the new quota.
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
			return "", classify(err, retry)
		}
		if err := c.pause(ctx, wait); err != nil {
			return "", err
		}
	}
}

// classify tags errors that callers act on differently. A 403 counts as
// forbidden only if it was not a rate limit (retryable is false).
func classify(err error, retryable bool) error {
	var httpErr *api.HTTPError
	if !errors.As(err, &httpErr) {
		return err
	}
	switch httpErr.StatusCode {
	case http.StatusNotFound:
		return &apiError{kind: ErrNotFound, err: err}
	case http.StatusForbidden:
		if retryable {
			return err
		}
		return &apiError{kind: ErrForbidden, err: err}
	default:
		return err
	}
}

// try sends one request. On failure it also says whether and after how long
// to retry.
func (c *Client) try(ctx context.Context, path string, v any, attempt int) (next string, wait Wait, retry bool, err error) {
	c.requests++
	resp, err := c.rest.RequestWithContext(ctx, http.MethodGet, path, nil)
	if err == nil && (resp.StatusCode < 200 || resp.StatusCode > 299) {
		// go-gh already turns these into errors; this keeps the client
		// correct with any requester.
		err = api.HandleHTTPError(resp)
		resp.Body.Close()
	}
	if err != nil {
		var httpErr *api.HTTPError
		if errors.As(err, &httpErr) {
			c.observe(httpErr.Headers)
			wait, retry = c.retryDelay(httpErr, attempt)
			return "", wait, retry, err
		}
		if !transient(err) {
			return "", Wait{}, false, err
		}
		// GET is idempotent, so a request that failed in transit is safe
		// to send again.
		return "", c.wait(fmt.Sprintf("request failed: %v", err), backoff(time.Second, 30*time.Second, attempt)),
			true, err
	}

	c.observe(resp.Header)
	err = json.NewDecoder(resp.Body).Decode(v)
	resp.Body.Close()
	if err != nil {
		err = fmt.Errorf("reading response from %s: %w", path, err)
		if !truncated(err) {
			// The response is complete but not what was expected; asking
			// again will not change it.
			return "", Wait{}, false, err
		}
		return "", c.wait("could not read the GitHub API response", backoff(time.Second, 30*time.Second, attempt)),
			true, err
	}
	return nextLink(resp.Header.Get("Link")), Wait{}, false, nil
}

// transient reports whether a request that failed without an HTTP status is
// worth retrying: dropped connections, resets and timeouts are; malformed
// URLs, certificate errors and redirect loops are not.
func transient(err error) bool {
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr)
}

// truncated reports whether a decode error means the body was cut off or
// garbled in transit, rather than well-formed JSON of an unexpected shape.
func truncated(err error) bool {
	var syntaxErr *json.SyntaxError
	return errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &syntaxErr) || transient(err)
}

// wait builds a Wait of d. Callers bound d.
func (c *Client) wait(reason string, d time.Duration) Wait {
	return Wait{Reason: reason, Duration: d, Until: c.clock.Now().Add(d)}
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
		// Bounded so a bad header cannot produce an absurd wait.
		reset = c.clock.Now().Add(min(reset.Sub(date), maxWait))
	}
	c.quota = quota{known: true, remaining: remaining, reset: reset}
}

// untilReset returns how long to wait for the quota to reset, with a second
// of margin, or zero if the reset time has passed.
func (c *Client) untilReset() time.Duration {
	d := c.quota.reset.Sub(c.clock.Now())
	if d <= 0 {
		return 0
	}
	return min(d, maxWait) + time.Second
}

// waitForQuota sleeps until the quota resets when no more than the reserve
// of requests remain.
func (c *Client) waitForQuota(ctx context.Context) error {
	if !c.quota.known || c.quota.remaining > c.reserve {
		return nil
	}
	d := c.untilReset()
	if d == 0 {
		return nil
	}
	err := c.pause(ctx, c.wait(fmt.Sprintf("GitHub API rate limit: %d requests left", c.quota.remaining), d))
	// The next response reports the new quota.
	c.quota.known = false
	return err
}

// retryDelay decides whether a failed request is worth retrying and after
// how long, following GitHub's guidance for rate limits:
// https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api
// observe must already have run on err's headers.
func (c *Client) retryDelay(err *api.HTTPError, attempt int) (Wait, bool) {
	const secondary = "GitHub API secondary rate limit"
	// Without a hint from GitHub, wait at least a minute, then back off.
	noHint := backoff(time.Minute, 15*time.Minute, attempt)

	switch err.StatusCode {
	case http.StatusForbidden, http.StatusTooManyRequests:
		if d, ok := c.retryAfter(err.Headers); ok {
			// Never retry at once, even when told to.
			return c.wait(secondary, max(d, time.Second)), true
		}
		if err.Headers.Get("X-RateLimit-Remaining") == "0" {
			const exhausted = "GitHub API rate limit exhausted"
			if !c.quota.known {
				// No usable reset time in the response.
				return c.wait(exhausted, noHint), true
			}
			return c.wait(exhausted, max(c.untilReset(), time.Second)), true
		}
		msg := strings.ToLower(err.Message)
		if err.StatusCode == http.StatusTooManyRequests ||
			strings.Contains(msg, "secondary rate limit") ||
			// Older GitHub Enterprise Server releases word it this way.
			strings.Contains(msg, "abuse detection") {
			return c.wait(secondary, noHint), true
		}
		// A plain 403 is a permission problem; retrying will not help.
		return Wait{}, false
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return c.wait(fmt.Sprintf("GitHub API returned HTTP %d", err.StatusCode),
			backoff(time.Second, 30*time.Second, attempt)), true
	default:
		return Wait{}, false
	}
}

// retryAfter returns the wait a Retry-After header asks for, at most
// maxWait. The header holds either a number of seconds or an HTTP date. A
// date is measured from the response's Date header when there is one, as
// the quota's reset is, so a wrong local clock does not change the wait; a
// date that has passed gives zero or less. ok is false when the header is
// missing or invalid.
func (c *Client) retryAfter(h http.Header) (d time.Duration, ok bool) {
	v := h.Get("Retry-After")
	if s, err := strconv.ParseInt(v, 10, 64); err == nil {
		if s < 0 {
			return 0, false
		}
		if s >= int64(maxWait/time.Second) {
			return maxWait, true
		}
		return time.Duration(s) * time.Second, true
	}
	at, err := http.ParseTime(v)
	if err != nil {
		return 0, false
	}
	now := c.clock.Now()
	if date, err := http.ParseTime(h.Get("Date")); err == nil {
		now = date
	}
	return min(at.Sub(now), maxWait), true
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
