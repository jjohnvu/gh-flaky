package ghapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// step is one scripted response.
type step struct {
	status  int
	headers map[string]string
	body    string
}

// script serves steps in order and fails the test if asked for more.
func script(t *testing.T, steps ...step) http.Handler {
	i := 0
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if i >= len(steps) {
			t.Errorf("unexpected request %d to %s", i+1, r.URL)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		s := steps[i]
		i++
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

func quota(remaining int, reset time.Time) map[string]string {
	return map[string]string{
		"X-RateLimit-Remaining": strconv.Itoa(remaining),
		"X-RateLimit-Reset":     strconv.FormatInt(reset.Unix(), 10),
	}
}

var ok = step{status: http.StatusOK}

func TestRetries(t *testing.T) {
	reset := t0.Add(20 * time.Minute)
	tests := []struct {
		name         string
		steps        []step
		wantErr      string
		wantSleeps   []time.Duration
		wantRequests int
	}{
		{
			name: "secondary rate limit with Retry-After",
			steps: []step{
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "7"}, body: `{"message":"slow down"}`},
				ok,
			},
			wantSleeps:   []time.Duration{7 * time.Second},
			wantRequests: 2,
		},
		{
			name: "primary rate limit exhausted waits for the reset",
			steps: []step{
				{status: http.StatusForbidden, headers: quota(0, reset), body: `{"message":"API rate limit exceeded"}`},
				ok,
			},
			wantSleeps:   []time.Duration{20*time.Minute + time.Second},
			wantRequests: 2,
		},
		{
			name: "secondary rate limit without a hint backs off from one minute",
			steps: []step{
				{status: http.StatusForbidden, body: `{"message":"You have exceeded a secondary rate limit."}`},
				{status: http.StatusForbidden, body: `{"message":"You have exceeded a secondary rate limit."}`},
				ok,
			},
			wantSleeps:   []time.Duration{time.Minute, 2 * time.Minute},
			wantRequests: 3,
		},
		{
			name: "server errors back off from one second",
			steps: []step{
				{status: http.StatusBadGateway, body: `{"message":"bad gateway"}`},
				{status: http.StatusServiceUnavailable, body: `{"message":"unavailable"}`},
				ok,
			},
			wantSleeps:   []time.Duration{time.Second, 2 * time.Second},
			wantRequests: 3,
		},
		{
			name: "server errors give up after MaxRetries",
			steps: []step{
				{status: http.StatusInternalServerError, body: `{"message":"boom"}`},
				{status: http.StatusInternalServerError, body: `{"message":"boom"}`},
				{status: http.StatusInternalServerError, body: `{"message":"boom"}`},
			},
			wantErr:      "HTTP 500: boom",
			wantSleeps:   []time.Duration{time.Second, 2 * time.Second},
			wantRequests: 3,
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
			clock := &fakeClock{now: t0}
			var notes []string
			c := newTestClient(t, script(t, tt.steps...), Options{
				Clock:      clock,
				MaxRetries: 2,
				Notify:     func(m string) { notes = append(notes, m) },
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
			if !equalDurations(clock.slept, tt.wantSleeps) {
				t.Errorf("slept %v, want %v", clock.slept, tt.wantSleeps)
			}
			if len(notes) != len(tt.wantSleeps) {
				t.Errorf("notices = %q, want one per retry", notes)
			}
		})
	}
}

func TestWaitsWhenQuotaRunsLow(t *testing.T) {
	clock := &fakeClock{now: t0}
	reset := t0.Add(30 * time.Minute)
	var notes []string
	c := newTestClient(t, script(t,
		step{status: http.StatusOK, headers: quota(51, reset)},
		step{status: http.StatusOK, headers: quota(49, reset)},
		step{status: http.StatusOK, headers: quota(4999, reset.Add(time.Hour))},
		step{status: http.StatusOK, headers: quota(4998, reset.Add(time.Hour))},
	), Options{Clock: clock, Reserve: 50, Notify: func(m string) { notes = append(notes, m) }})

	for range 4 {
		if _, err := c.ListJobs(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}

	// Only the request after the quota fell below the reserve waits.
	if want := []time.Duration{30*time.Minute + time.Second}; !equalDurations(clock.slept, want) {
		t.Errorf("slept %v, want %v", clock.slept, want)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "49 requests left") {
		t.Errorf("notices = %q, want one about 49 requests left", notes)
	}
}

func TestWaitStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := newTestClient(t, script(t,
		step{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "60"}},
	), Options{Clock: &fakeClock{now: t0}, Notify: func(string) { cancel() }})

	_, err := c.ListJobs(ctx, 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if c.Requests() != 1 {
		t.Errorf("made %d requests, want 1", c.Requests())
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

func equalDurations(a, b []time.Duration) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
