package ghapi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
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
}

// script serves steps in order and fails the test if asked for more. Each
// response carries a Date header from clock, as GitHub's would, unless the
// step sets its own.
func script(t *testing.T, clock *fakeClock, steps ...step) http.Handler {
	i := 0
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if i >= len(steps) {
			t.Errorf("unexpected request %d to %s", i+1, r.URL)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		s := steps[i]
		i++
		if s.hangUp {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		w.Header().Set("Date", clock.Now().Format(http.TimeFormat))
		for k, v := range s.headers {
			w.Header().Set(k, v)
		}
		body := s.body
		if body == "" {
			body = `{"jobs":[]}`
		}
		writeJSON(w, s.status, body)
	})
}

func rateHeaders(remaining int, reset time.Time) map[string]string {
	return map[string]string{
		"X-RateLimit-Remaining": strconv.Itoa(remaining),
		"X-RateLimit-Reset":     strconv.FormatInt(reset.Unix(), 10),
	}
}

func with(h map[string]string, k, v string) map[string]string {
	out := map[string]string{k: v}
	for hk, hv := range h {
		out[hk] = hv
	}
	return out
}

var (
	ok        = step{status: http.StatusOK}
	secondary = `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`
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
			wantSleeps:   []time.Duration{7 * time.Second},
			wantRequests: 2,
		},
		{
			name: "403 with Retry-After",
			steps: []step{
				{status: http.StatusForbidden, headers: map[string]string{"Retry-After": "3"}, body: secondary},
				ok,
			},
			wantSleeps:   []time.Duration{3 * time.Second},
			wantRequests: 2,
		},
		{
			name: "429 without a hint backs off from one minute",
			steps: []step{
				{status: http.StatusTooManyRequests, body: `{"message":"too many"}`},
				{status: http.StatusTooManyRequests, body: `{"message":"too many"}`},
				ok,
			},
			wantSleeps:   []time.Duration{time.Minute, 2 * time.Minute},
			wantRequests: 3,
		},
		{
			name: "403 secondary rate limit without a hint backs off from one minute",
			steps: []step{
				{status: http.StatusForbidden, body: secondary},
				ok,
			},
			wantSleeps:   []time.Duration{time.Minute},
			wantRequests: 2,
		},
		{
			name: "403 abuse detection from older Enterprise Server",
			steps: []step{
				{status: http.StatusForbidden, body: `{"message":"You have triggered an abuse detection mechanism."}`},
				ok,
			},
			wantSleeps:   []time.Duration{time.Minute},
			wantRequests: 2,
		},
		{
			name: "exhausted quota waits for the reset",
			steps: []step{
				{status: http.StatusForbidden, headers: rateHeaders(0, reset), body: `{"message":"API rate limit exceeded"}`},
				ok,
			},
			wantSleeps:   []time.Duration{20*time.Minute + time.Second},
			wantRequests: 2,
		},
		{
			name:       "exhausted quota waits on GitHub's clock when the local one is ahead",
			clockAhead: 25 * time.Minute,
			steps: []step{
				{status: http.StatusForbidden, headers: with(rateHeaders(0, reset), "Date", t0.Format(http.TimeFormat)), body: `{"message":"API rate limit exceeded"}`},
				ok,
			},
			wantSleeps:   []time.Duration{20*time.Minute + time.Second},
			wantRequests: 2,
		},
		{
			name: "exhausted quota without a reset time backs off",
			steps: []step{
				{status: http.StatusForbidden, headers: map[string]string{"X-RateLimit-Remaining": "0"}, body: `{"message":"API rate limit exceeded"}`},
				ok,
			},
			wantSleeps:   []time.Duration{time.Minute},
			wantRequests: 2,
		},
		{
			name: "server errors back off from one second",
			steps: []step{
				{status: http.StatusBadGateway, body: `{"message":"bad gateway"}`},
				{status: http.StatusServiceUnavailable, body: `{"message":"unavailable"}`},
				{status: http.StatusGatewayTimeout, body: `{"message":"timeout"}`},
				ok,
			},
			wantSleeps:   []time.Duration{time.Second, 2 * time.Second, 4 * time.Second},
			wantRequests: 4,
		},
		{
			name: "dropped connection is retried",
			steps: []step{
				{hangUp: true},
				ok,
			},
			wantSleeps:   []time.Duration{time.Second},
			wantRequests: 2,
		},
		{
			name: "truncated body is retried",
			steps: []step{
				{status: http.StatusOK, body: `{"jobs":[{"id":1},`},
				ok,
			},
			wantSleeps:   []time.Duration{time.Second},
			wantRequests: 2,
		},
		{
			name:       "truncated bodies give up after MaxRetries",
			maxRetries: 1,
			steps: []step{
				{status: http.StatusOK, body: `{"jobs":[`},
				{status: http.StatusOK, body: `{"jobs":[`},
			},
			wantErr:      "reading response from",
			wantSleeps:   []time.Duration{time.Second},
			wantRequests: 2,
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
			wantErr:      "HTTP 500: boom",
			wantSleeps:   []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second},
			wantRequests: 6,
		},
		{
			name:       "negative MaxRetries disables retries",
			maxRetries: -1,
			steps: []step{
				{status: http.StatusBadGateway, body: `{"message":"bad gateway"}`},
			},
			wantErr:      "HTTP 502",
			wantRequests: 1,
		},
		{
			name: "permission errors are not retried",
			steps: []step{
				{status: http.StatusForbidden, body: `{"message":"Resource not accessible by integration"}`},
			},
			wantErr:      "HTTP 403: Resource not accessible by integration",
			wantRequests: 1,
		},
		{
			name: "not found is not retried",
			steps: []step{
				{status: http.StatusNotFound, body: `{"message":"Not Found"}`},
			},
			wantErr:      "HTTP 404: Not Found",
			wantRequests: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := &fakeClock{now: t0.Add(tt.clockAhead)}
			var waits []Wait
			c := newTestClient(t, script(t, clock, tt.steps...), Options{
				Clock:      clock,
				MaxRetries: tt.maxRetries,
				OnWait:     func(w Wait) { waits = append(waits, w) },
			})

			_, err := c.ListJobs(context.Background(), 1)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.Requests() != tt.wantRequests {
				t.Errorf("made %d requests, want %d", c.Requests(), tt.wantRequests)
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

func TestRetryDelayCaps(t *testing.T) {
	c := New(nil, nodeRepo, Options{Clock: &fakeClock{now: t0}})
	const late = 20 // far past where doubling reaches the cap

	w, retry := c.retryDelay(&api.HTTPError{StatusCode: http.StatusTooManyRequests, Headers: http.Header{}}, late)
	if !retry || w.Duration != 15*time.Minute {
		t.Errorf("secondary limit at attempt %d = %v, %v; want 15m, true", late, w.Duration, retry)
	}
	w, retry = c.retryDelay(&api.HTTPError{StatusCode: http.StatusBadGateway, Headers: http.Header{}}, late)
	if !retry || w.Duration != 30*time.Second {
		t.Errorf("server error at attempt %d = %v, %v; want 30s, true", late, w.Duration, retry)
	}
}

func TestWaitsWhenQuotaReachesReserve(t *testing.T) {
	clock := &fakeClock{now: t0}
	reset := t0.Add(30 * time.Minute)
	var waits []Wait
	c := newTestClient(t, script(t, clock,
		step{status: http.StatusOK, headers: rateHeaders(51, reset)},
		step{status: http.StatusOK, headers: rateHeaders(50, reset)},
		step{status: http.StatusOK, headers: rateHeaders(4999, reset.Add(time.Hour))},
		step{status: http.StatusOK, headers: rateHeaders(4998, reset.Add(time.Hour))},
	), Options{Clock: clock, Reserve: 50, OnWait: func(w Wait) { waits = append(waits, w) }})

	for range 4 {
		if _, err := c.ListJobs(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}

	// Only the request after the quota reached the reserve waits.
	if want := []time.Duration{30*time.Minute + time.Second}; !slices.Equal(clock.sleeps(), want) {
		t.Errorf("slept %v, want %v", clock.sleeps(), want)
	}
	if len(waits) != 1 || !strings.Contains(waits[0].Reason, "50 requests left") {
		t.Errorf("waits = %+v, want one about 50 requests left", waits)
	}
	remaining, gotReset, known := c.Quota()
	if !known || remaining != 4998 || !gotReset.Equal(reset.Add(time.Hour)) {
		t.Errorf("Quota() = %d, %s, %v; want 4998, %s, true", remaining, gotReset, known, reset.Add(time.Hour))
	}
}

func TestQuotaUsesGitHubClock(t *testing.T) {
	// The local clock is 10 minutes behind GitHub's: a reset 5 minutes
	// from now on GitHub's clock is 5 minutes from now locally too.
	clock := &fakeClock{now: t0.Add(-10 * time.Minute)}
	reset := t0.Add(5 * time.Minute)
	c := newTestClient(t, script(t, clock,
		step{status: http.StatusOK, headers: with(rateHeaders(10, reset), "Date", t0.Format(http.TimeFormat))},
		ok,
	), Options{Clock: clock})

	for range 2 {
		if _, err := c.ListJobs(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if want := []time.Duration{5*time.Minute + time.Second}; !slices.Equal(clock.sleeps(), want) {
		t.Errorf("slept %v, want %v", clock.sleeps(), want)
	}
}

func TestNoRateLimitHeadersNeverWait(t *testing.T) {
	// GitHub Enterprise Server with rate limiting turned off sends no
	// rate-limit headers.
	clock := &fakeClock{now: t0}
	c := newTestClient(t, script(t, clock, ok, ok, ok), Options{Clock: clock})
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

func TestWaitStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	clock := &fakeClock{now: t0}
	c := newTestClient(t, script(t, clock,
		step{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "60"}},
	), Options{Clock: clock, OnWait: func(Wait) { cancel() }})

	_, err := c.ListJobs(ctx, 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if c.Requests() != 1 {
		t.Errorf("made %d requests, want 1", c.Requests())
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
		c := New(nil, nodeRepo, tt.opts)
		if c.reserve != tt.wantReserve || c.maxRetries != tt.wantRetries {
			t.Errorf("New(%+v): reserve %d, retries %d; want %d, %d",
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

func TestExhaustedQuotaIgnoresAnEarlierResetTime(t *testing.T) {
	// The first response reports a reset 20 minutes away. The 403 that
	// follows has no reset time of its own, so the client must not trust
	// the earlier one and backs off instead.
	clock := &fakeClock{now: t0}
	c := newTestClient(t, script(t, clock,
		step{status: http.StatusOK, headers: rateHeaders(4000, t0.Add(20*time.Minute))},
		step{status: http.StatusForbidden, headers: map[string]string{"X-RateLimit-Remaining": "0"}, body: `{"message":"API rate limit exceeded"}`},
		ok,
	), Options{Clock: clock})

	for range 2 {
		if _, err := c.ListJobs(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if want := []time.Duration{time.Minute}; !slices.Equal(clock.sleeps(), want) {
		t.Errorf("slept %v, want %v", clock.sleeps(), want)
	}
}
