package ghapi

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
)

// step is one scripted response.
type step struct {
	status  int
	headers map[string]string
	body    string
	// hangUp closes the connection without a response.
	hangUp bool
	// stall delays the response.
	stall time.Duration
}

// scripted serves steps in order. At the end of the test it checks that
// every step was used: Go's HTTP transport silently resends a GET whose
// reused connection drops, which would otherwise hide a scripted failure.
type scripted struct {
	t     *testing.T
	clock *fakeClock
	steps []step

	mu   sync.Mutex
	hits int
}

// script returns a server for steps. Each response carries a Date header
// from clock, as GitHub's would, unless the step sets its own.
func script(t *testing.T, clock *fakeClock, steps ...step) *scripted {
	s := &scripted{t: t, clock: clock, steps: steps}
	t.Cleanup(func() {
		if s.hits != len(s.steps) {
			t.Errorf("server got %d requests, want %d", s.hits, len(s.steps))
		}
	})
	return s
}

func (s *scripted) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	i := s.hits
	s.hits++
	s.mu.Unlock()
	if i >= len(s.steps) {
		s.t.Errorf("unexpected request %d to %s", i+1, r.URL)
		w.WriteHeader(http.StatusTeapot)
		return
	}
	st := s.steps[i]
	if st.hangUp {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			s.t.Error(err)
			return
		}
		conn.Close()
		return
	}
	if st.stall > 0 {
		select {
		case <-time.After(st.stall):
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Date", s.clock.Now().Format(http.TimeFormat))
	for k, v := range st.headers {
		w.Header().Set(k, v)
	}
	if w.Header().Get("Date") == "" {
		// An empty Date in a step means the response has none; deleting the
		// key would let the server add its own.
		w.Header()["Date"] = nil
	}
	body := st.body
	if body == "" {
		body = `{"jobs":[]}`
	}
	writeJSON(w, st.status, body)
}

func rateHeaders(remaining int, reset time.Time) map[string]string {
	return map[string]string{
		"X-RateLimit-Remaining": strconv.Itoa(remaining),
		"X-RateLimit-Reset":     strconv.FormatInt(reset.Unix(), 10),
	}
}

func with(h map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range h {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

var (
	ok        = step{status: http.StatusOK}
	secondary = `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`
	exceeded  = `{"message":"API rate limit exceeded"}`
)

func TestRetries(t *testing.T) {
	reset := t0.Add(20 * time.Minute)
	tests := []struct {
		name string
		// clockAhead puts the local clock ahead of GitHub's.
		clockAhead   time.Duration
		maxRetries   int
		steps        []step
		wantErr      string
		wantSleeps   []time.Duration
		wantRequests int
	}{
		{
			name: "429 with Retry-After",
			steps: []step{
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "7"}, body: `{"message":"slow down"}`},
				ok,
			},
			wantSleeps: []time.Duration{7 * time.Second},
		},
		{
			name: "403 with Retry-After",
			steps: []step{
				{status: http.StatusForbidden, headers: map[string]string{"Retry-After": "3"}, body: secondary},
				ok,
			},
			wantSleeps: []time.Duration{3 * time.Second},
		},
		{
			name: "Retry-After 0 still pauses",
			steps: []step{
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "0"}, body: `{"message":"slow down"}`},
				ok,
			},
			wantSleeps: []time.Duration{time.Second},
		},
		{
			name: "negative Retry-After is no hint",
			steps: []step{
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "-5"}, body: `{"message":"slow down"}`},
				ok,
			},
			wantSleeps: []time.Duration{time.Minute},
		},
		{
			name: "huge Retry-After is capped at an hour",
			steps: []step{
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "9300000000"}, body: `{"message":"slow down"}`},
				ok,
			},
			wantSleeps: []time.Duration{time.Hour},
		},
		{
			name: "Retry-After as an HTTP date",
			steps: []step{
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": t0.Add(90 * time.Second).Format(http.TimeFormat)}, body: `{"message":"slow down"}`},
				ok,
			},
			wantSleeps: []time.Duration{90 * time.Second},
		},
		{
			name:       "Retry-After date waits on GitHub's clock when the local one is ahead",
			clockAhead: 25 * time.Minute,
			steps: []step{
				{status: http.StatusTooManyRequests, headers: map[string]string{
					"Retry-After": t0.Add(90 * time.Second).Format(http.TimeFormat),
					"Date":        t0.Format(http.TimeFormat),
				}, body: `{"message":"slow down"}`},
				ok,
			},
			wantSleeps: []time.Duration{90 * time.Second},
		},
		{
			name:       "Retry-After date without a Date header waits on the local clock",
			clockAhead: 30 * time.Second,
			steps: []step{
				{status: http.StatusTooManyRequests, headers: map[string]string{
					"Retry-After": t0.Add(150 * time.Second).Format(http.TimeFormat),
					"Date":        "",
				}, body: `{"message":"slow down"}`},
				ok,
			},
			// Not 60s, the wait without a hint.
			wantSleeps: []time.Duration{2 * time.Minute},
		},
		{
			name: "Retry-After date in the past still pauses",
			steps: []step{
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": t0.Add(-time.Minute).Format(http.TimeFormat)}, body: `{"message":"slow down"}`},
				ok,
			},
			wantSleeps: []time.Duration{time.Second},
		},
		{
			name: "Retry-After date far ahead waits an hour at most",
			steps: []step{
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": t0.Add(5 * time.Hour).Format(http.TimeFormat)}, body: `{"message":"slow down"}`},
				ok,
			},
			wantSleeps: []time.Duration{time.Hour},
		},
		{
			name: "unreadable Retry-After is no hint",
			steps: []step{
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "soon"}, body: `{"message":"slow down"}`},
				ok,
			},
			wantSleeps: []time.Duration{time.Minute},
		},
		{
			name: "429 without a hint backs off from one minute",
			steps: []step{
				{status: http.StatusTooManyRequests, body: `{"message":"too many"}`},
				{status: http.StatusTooManyRequests, body: `{"message":"too many"}`},
				ok,
			},
			wantSleeps: []time.Duration{time.Minute, 2 * time.Minute},
		},
		{
			name: "403 secondary rate limit without a hint backs off from one minute",
			steps: []step{
				{status: http.StatusForbidden, body: secondary},
				ok,
			},
			wantSleeps: []time.Duration{time.Minute},
		},
		{
			name: "403 abuse detection from older Enterprise Server",
			steps: []step{
				{status: http.StatusForbidden, body: `{"message":"You have triggered an abuse detection mechanism."}`},
				ok,
			},
			wantSleeps: []time.Duration{time.Minute},
		},
		{
			name: "403 with exhausted quota waits for the reset",
			steps: []step{
				{status: http.StatusForbidden, headers: rateHeaders(0, reset), body: exceeded},
				ok,
			},
			wantSleeps: []time.Duration{20*time.Minute + time.Second},
		},
		{
			name: "429 with exhausted quota waits for the reset",
			steps: []step{
				{status: http.StatusTooManyRequests, headers: rateHeaders(0, reset), body: exceeded},
				ok,
			},
			wantSleeps: []time.Duration{20*time.Minute + time.Second},
		},
		{
			name:       "exhausted quota waits on GitHub's clock when the local one is ahead",
			clockAhead: 25 * time.Minute,
			steps: []step{
				{status: http.StatusForbidden, headers: with(rateHeaders(0, reset), "Date", t0.Format(http.TimeFormat)), body: exceeded},
				ok,
			},
			wantSleeps: []time.Duration{20*time.Minute + time.Second},
		},
		{
			name: "exhausted quota whose reset has passed retries after a second",
			steps: []step{
				{status: http.StatusForbidden, headers: rateHeaders(0, t0.Add(-time.Minute)), body: exceeded},
				ok,
			},
			wantSleeps: []time.Duration{time.Second},
		},
		{
			name: "exhausted quota with a reset far in the future waits an hour at most",
			steps: []step{
				{status: http.StatusForbidden, headers: with(rateHeaders(0, t0), "X-RateLimit-Reset", "99999999999"), body: exceeded},
				ok,
			},
			wantSleeps: []time.Duration{time.Hour + time.Second},
		},
		{
			name: "exhausted quota with a stale Date header waits an hour at most",
			steps: []step{
				{status: http.StatusForbidden, headers: with(rateHeaders(0, t0.Add(time.Hour)), "Date", t0.Add(-24*time.Hour).Format(http.TimeFormat)), body: exceeded},
				ok,
			},
			wantSleeps: []time.Duration{time.Hour + time.Second},
		},
		{
			name: "exhausted quota without a reset time backs off",
			steps: []step{
				{status: http.StatusForbidden, headers: map[string]string{"X-RateLimit-Remaining": "0"}, body: exceeded},
				ok,
			},
			wantSleeps: []time.Duration{time.Minute},
		},
		{
			name: "server errors back off from one second",
			steps: []step{
				{status: http.StatusBadGateway, body: `{"message":"bad gateway"}`},
				{status: http.StatusServiceUnavailable, body: `{"message":"unavailable"}`},
				{status: http.StatusGatewayTimeout, body: `{"message":"timeout"}`},
				ok,
			},
			wantSleeps: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second},
		},
		{
			name:       "dropped connection is retried",
			steps:      []step{{hangUp: true}, ok},
			wantSleeps: []time.Duration{time.Second},
		},
		{
			name:       "truncated body is retried",
			steps:      []step{{status: http.StatusOK, body: `{"jobs":[{"id":1},`}, ok},
			wantSleeps: []time.Duration{time.Second},
		},
		{
			name:       "garbled body is retried",
			steps:      []step{{status: http.StatusOK, body: `{"jobs":[{"id":1}}`}, ok},
			wantSleeps: []time.Duration{time.Second},
		},
		{
			name:       "truncated bodies give up after MaxRetries",
			maxRetries: 1,
			steps: []step{
				{status: http.StatusOK, body: `{"jobs":[`},
				{status: http.StatusOK, body: `{"jobs":[`},
			},
			wantErr:    "reading response from",
			wantSleeps: []time.Duration{time.Second},
		},
		{
			name:    "a response of the wrong shape is not retried",
			steps:   []step{{status: http.StatusOK, body: `{"jobs":{"not":"a list"}}`}},
			wantErr: "cannot unmarshal object",
		},
		{
			name: "default MaxRetries is 5",
			steps: []step{
				{status: http.StatusInternalServerError, body: `{"message":"boom"}`},
				{status: http.StatusInternalServerError, body: `{"message":"boom"}`},
				{status: http.StatusInternalServerError, body: `{"message":"boom"}`},
				{status: http.StatusInternalServerError, body: `{"message":"boom"}`},
				{status: http.StatusInternalServerError, body: `{"message":"boom"}`},
				{status: http.StatusInternalServerError, body: `{"message":"boom"}`},
			},
			wantErr:    "HTTP 500: boom",
			wantSleeps: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second},
		},
		{
			name:       "negative MaxRetries disables retries",
			maxRetries: -1,
			steps:      []step{{status: http.StatusBadGateway, body: `{"message":"bad gateway"}`}},
			wantErr:    "HTTP 502",
		},
		{
			name:    "permission errors are not retried",
			steps:   []step{{status: http.StatusForbidden, body: `{"message":"Resource not accessible by integration"}`}},
			wantErr: "HTTP 403: Resource not accessible by integration",
		},
		{
			name:    "not found is not retried",
			steps:   []step{{status: http.StatusNotFound, body: `{"message":"Not Found"}`}},
			wantErr: "HTTP 404: Not Found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := &fakeClock{now: t0.Add(tt.clockAhead)}
			srv := script(t, clock, tt.steps...)
			var waits []Wait
			c := newTestClient(t, srv, Options{
				MaxRetries: tt.maxRetries,
				OnWait:     func(w Wait) { waits = append(waits, w) },
			}, clock)
			// These cases are about the retries of one request, not the
			// smaller page sizes ListJobs falls back to after them.
			c.jobPageSizes = []int{100}

			_, err := c.ListJobs(context.Background(), 1)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.Requests() != len(tt.steps) {
				t.Errorf("made %d requests, want %d", c.Requests(), len(tt.steps))
			}
			if got := clock.sleeps(); !slices.Equal(got, tt.wantSleeps) {
				t.Errorf("slept %v, want %v", got, tt.wantSleeps)
			}
			if len(waits) != len(tt.wantSleeps) {
				t.Fatalf("OnWait called %d times, want once per sleep", len(waits))
			}
			for i, w := range waits {
				if w.Duration != tt.wantSleeps[i] || w.Reason == "" {
					t.Errorf("wait %d = %+v, want a reason and %v", i, w, tt.wantSleeps[i])
				}
			}
		})
	}
}

func TestMalformedNextLinkIsNotRetried(t *testing.T) {
	clock := &fakeClock{now: t0}
	srv := script(t, clock, step{status: http.StatusOK, headers: map[string]string{"Link": `<https://api github.com/x>; rel="next"`}})
	c := newTestClient(t, srv, Options{}, clock)

	if _, err := c.ListJobs(context.Background(), 1); err == nil {
		t.Fatal("ListJobs() succeeded with a malformed next link, want an error")
	}
	if len(clock.sleeps()) != 0 {
		t.Errorf("slept %v, want no retries", clock.sleeps())
	}
}

func TestStalledRequestTimesOutAndIsRetried(t *testing.T) {
	clock := &fakeClock{now: t0}
	srv := script(t, clock, step{status: http.StatusOK, stall: time.Second}, ok)
	c := newTestClientTimeout(t, srv, Options{}, 100*time.Millisecond, clock)

	if _, err := c.ListJobs(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{time.Second}; !slices.Equal(clock.sleeps(), want) {
		t.Errorf("slept %v, want %v", clock.sleeps(), want)
	}
}

func TestTransient(t *testing.T) {
	timeout := &url.Error{Op: "Get", URL: "u", Err: &net.DNSError{IsTimeout: true}}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"connection closed", &url.Error{Op: "Get", URL: "u", Err: io.EOF}, true},
		{"body cut off", &url.Error{Op: "Get", URL: "u", Err: io.ErrUnexpectedEOF}, true},
		{"connection reset", &url.Error{Op: "Get", URL: "u", Err: &net.OpError{Op: "read", Err: errors.New("connection reset by peer")}}, true},
		{"timeout", timeout, true},
		{"bad certificate", &url.Error{Op: "Get", URL: "u", Err: &tls.CertificateVerificationError{Err: errors.New("x509: unknown authority")}}, false},
		{"bad certificate inside a network error", &url.Error{Op: "Get", URL: "u", Err: &net.OpError{Op: "remote error",
			Err: &tls.CertificateVerificationError{Err: errors.New("x509: unknown authority")}}}, false},
		{"malformed URL", &url.Error{Op: "parse", URL: "u", Err: errors.New("invalid character")}, false},
		{"redirect loop", &url.Error{Op: "Get", URL: "u", Err: errors.New("stopped after 10 redirects")}, false},
	}
	for _, tt := range tests {
		if got := transient(tt.err); got != tt.want {
			t.Errorf("transient(%s) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestRetryDelayCaps(t *testing.T) {
	c := newClient(nil, nodeRepo, Options{})
	c.clock = &fakeClock{now: t0}
	const late = 20 // far past where doubling reaches the cap

	w, retry := c.retryDelay(&api.HTTPError{StatusCode: http.StatusTooManyRequests, Headers: http.Header{}}, late)
	if !retry || w.Duration != 15*time.Minute {
		t.Errorf("secondary limit at attempt %d = %v, %v; want 15m, true", late, w.Duration, retry)
	}
	w, retry = c.retryDelay(&api.HTTPError{StatusCode: http.StatusBadGateway, Headers: http.Header{}}, late)
	if !retry || w.Duration != 30*time.Second || w.Reason != "GitHub API returned HTTP 502" {
		t.Errorf("server error at attempt %d = %+v, %v; want 30s, true", late, w, retry)
	}
	if !w.Until.Equal(t0.Add(30 * time.Second)) {
		t.Errorf("Until = %s, want %s", w.Until, t0.Add(30*time.Second))
	}
}

func TestWaitsWhenQuotaReachesReserve(t *testing.T) {
	clock := &fakeClock{now: t0}
	reset := t0.Add(30 * time.Minute)
	srv := script(t, clock,
		step{status: http.StatusOK, headers: rateHeaders(51, reset)},
		step{status: http.StatusOK, headers: rateHeaders(50, reset)},
		step{status: http.StatusOK, headers: rateHeaders(4999, reset.Add(time.Hour))},
		step{status: http.StatusOK, headers: rateHeaders(4998, reset.Add(time.Hour))},
	)
	var waits []Wait
	c := newTestClient(t, srv, Options{Reserve: 50, OnWait: func(w Wait) { waits = append(waits, w) }}, clock)

	for range 4 {
		if _, err := c.ListJobs(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}

	// Only the request after the quota reached the reserve waits.
	if want := []time.Duration{30*time.Minute + time.Second}; !slices.Equal(clock.sleeps(), want) {
		t.Errorf("slept %v, want %v", clock.sleeps(), want)
	}
	if len(waits) != 1 || waits[0].Reason != "GitHub API rate limit: 50 requests left" ||
		!waits[0].Until.Equal(reset.Add(time.Second)) {
		t.Errorf("waits = %+v, want one about 50 requests left, until the reset", waits)
	}
	remaining, gotReset, known := c.Quota()
	if !known || remaining != 4998 || !gotReset.Equal(reset.Add(time.Hour)) {
		t.Errorf("Quota() = %d, %s, %v; want 4998, %s, true", remaining, gotReset, known, reset.Add(time.Hour))
	}
}

func TestReserveWaitIsCapped(t *testing.T) {
	clock := &fakeClock{now: t0}
	srv := script(t, clock,
		step{status: http.StatusOK, headers: with(rateHeaders(10, t0), "X-RateLimit-Reset", "99999999999")},
		ok,
	)
	c := newTestClient(t, srv, Options{}, clock)
	for range 2 {
		if _, err := c.ListJobs(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if want := []time.Duration{time.Hour + time.Second}; !slices.Equal(clock.sleeps(), want) {
		t.Errorf("slept %v, want %v", clock.sleeps(), want)
	}
}

func TestQuotaUsesGitHubClock(t *testing.T) {
	// The local clock is 10 minutes behind GitHub's: a reset 5 minutes
	// from now on GitHub's clock is 5 minutes from now locally too.
	clock := &fakeClock{now: t0.Add(-10 * time.Minute)}
	reset := t0.Add(5 * time.Minute)
	srv := script(t, clock,
		step{status: http.StatusOK, headers: with(rateHeaders(10, reset), "Date", t0.Format(http.TimeFormat))},
		ok,
	)
	c := newTestClient(t, srv, Options{}, clock)

	for range 2 {
		if _, err := c.ListJobs(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if want := []time.Duration{5*time.Minute + time.Second}; !slices.Equal(clock.sleeps(), want) {
		t.Errorf("slept %v, want %v", clock.sleeps(), want)
	}
}

func TestExhaustedQuotaIgnoresAnEarlierResetTime(t *testing.T) {
	// The first response reports a reset 20 minutes away. The 403 that
	// follows has no reset time of its own, so the client must not trust
	// the earlier one and backs off instead.
	clock := &fakeClock{now: t0}
	srv := script(t, clock,
		step{status: http.StatusOK, headers: rateHeaders(4000, t0.Add(20*time.Minute))},
		step{status: http.StatusForbidden, headers: map[string]string{"X-RateLimit-Remaining": "0"}, body: exceeded},
		ok,
	)
	c := newTestClient(t, srv, Options{}, clock)

	for range 2 {
		if _, err := c.ListJobs(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if want := []time.Duration{time.Minute}; !slices.Equal(clock.sleeps(), want) {
		t.Errorf("slept %v, want %v", clock.sleeps(), want)
	}
}

func TestNoRateLimitHeadersNeverWait(t *testing.T) {
	// GitHub Enterprise Server with rate limiting turned off sends no
	// rate-limit headers.
	clock := &fakeClock{now: t0}
	c := newTestClient(t, script(t, clock, ok, ok, ok), Options{}, clock)
	for range 3 {
		if _, err := c.ListJobs(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if len(clock.sleeps()) != 0 {
		t.Errorf("slept %v, want no waits", clock.sleeps())
	}
	if _, _, known := c.Quota(); known {
		t.Error("Quota() reports a known quota without rate-limit headers")
	}
}

func TestRetryWaitStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	clock := &fakeClock{now: t0}
	srv := script(t, clock, step{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "60"}})
	c := newTestClient(t, srv, Options{OnWait: func(Wait) { cancel() }}, clock)

	_, err := c.ListJobs(ctx, 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if c.Requests() != 1 {
		t.Errorf("made %d requests, want 1", c.Requests())
	}
}

func TestQuotaWaitStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	clock := &fakeClock{now: t0}
	srv := script(t, clock, step{status: http.StatusOK, headers: rateHeaders(1, t0.Add(10*time.Minute))})
	c := newTestClient(t, srv, Options{OnWait: func(Wait) { cancel() }}, clock)

	if _, err := c.ListJobs(ctx, 1); err != nil {
		t.Fatal(err)
	}
	_, err := c.ListJobs(ctx, 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if c.Requests() != 1 {
		t.Errorf("made %d requests, want 1: no request after the cancelled wait", c.Requests())
	}
}

func TestRealClockSleep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := (realClock{}).Sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("Sleep with a cancelled context = %v, want context.Canceled", err)
	}
	if time.Since(start) > time.Second {
		t.Error("Sleep did not return promptly after cancellation")
	}
	if err := (realClock{}).Sleep(context.Background(), time.Millisecond); err != nil {
		t.Errorf("Sleep(1ms) = %v, want nil", err)
	}
}

func TestOptionDefaults(t *testing.T) {
	tests := []struct {
		opts                     Options
		wantReserve, wantRetries int
	}{
		{Options{}, 50, 5},
		{Options{Reserve: 10, MaxRetries: 2}, 10, 2},
		{Options{Reserve: -1, MaxRetries: -1}, 0, 0},
	}
	for _, tt := range tests {
		c := newClient(nil, nodeRepo, tt.opts)
		if c.reserve != tt.wantReserve || c.maxRetries != tt.wantRetries {
			t.Errorf("newClient(%+v): reserve %d, retries %d; want %d, %d",
				tt.opts, c.reserve, c.maxRetries, tt.wantReserve, tt.wantRetries)
		}
	}
}

func TestNextLink(t *testing.T) {
	tests := map[string]string{
		``: ``,
		`<https://api.github.com/x?page=2>; rel="next", <https://api.github.com/x?page=5>; rel="last"`:  `https://api.github.com/x?page=2`,
		`<https://api.github.com/x?page=1>; rel="prev", <https://api.github.com/x?page=3>; rel="next"`:  `https://api.github.com/x?page=3`,
		`<https://api.github.com/x?page=1>; rel="first", <https://api.github.com/x?page=4>; rel="prev"`: ``,
	}
	for header, want := range tests {
		if got := nextLink(header); got != want {
			t.Errorf("nextLink(%q) = %q, want %q", header, got, want)
		}
	}
}

func TestBackoff(t *testing.T) {
	for attempt, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second} {
		if got := backoff(time.Second, 5*time.Second, attempt); got != want {
			t.Errorf("backoff(attempt %d) = %v, want %v", attempt, got, want)
		}
	}
}

func TestQuotaWithoutDateHeader(t *testing.T) {
	tests := []struct {
		name  string
		reset string
		want  time.Duration
	}{
		// Without a Date header the reset time is taken as is.
		{"reset ten minutes away", strconv.FormatInt(t0.Add(10*time.Minute).Unix(), 10), 10*time.Minute + time.Second},
		{"reset far in the future", "99999999999", time.Hour + time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := &fakeClock{now: t0}
			srv := script(t, clock,
				step{status: http.StatusOK, headers: map[string]string{
					"X-RateLimit-Remaining": "10", "X-RateLimit-Reset": tt.reset, "Date": "",
				}},
				ok,
			)
			c := newTestClient(t, srv, Options{}, clock)
			for range 2 {
				if _, err := c.ListJobs(context.Background(), 1); err != nil {
					t.Fatal(err)
				}
			}
			if want := []time.Duration{tt.want}; !slices.Equal(clock.sleeps(), want) {
				t.Errorf("slept %v, want %v", clock.sleeps(), want)
			}
		})
	}
}

func TestExpiredContextIsNotRetried(t *testing.T) {
	// A request that fails because the caller's deadline passed looks like a
	// timeout; it must not be retried or reported as a wait.
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	clock := &fakeClock{now: t0}
	var waits []Wait
	c := newTestClient(t, script(t, clock), Options{OnWait: func(w Wait) { waits = append(waits, w) }}, clock)

	_, err := c.ListJobs(ctx, 1)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if len(waits) != 0 {
		t.Errorf("waits = %+v, want none", waits)
	}
}
