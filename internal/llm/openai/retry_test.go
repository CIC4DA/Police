package openai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

// roundTripFunc lets a function stand in for the network, as http.HandlerFunc
// does for a server's handler.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// status returns a step that replies with code and body.
func status(code int, body string) roundTripFunc {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: code,
			Status:     fmt.Sprintf("%d %s", code, http.StatusText(code)),
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	}
}

var (
	success = status(http.StatusOK, okReply)
	busy    = status(http.StatusServiceUnavailable, `{"error":{"message":"busy"}}`)

	// connReset fails before any reply, as a dropped connection does.
	connReset roundTripFunc = func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection reset by peer")
	}

	// cutOff starts a reply and then fails partway through the body.
	cutOff roundTripFunc = func(*http.Request) (*http.Response, error) {
		body := io.MultiReader(strings.NewReader(okReply[:40]), iotest.ErrReader(io.ErrUnexpectedEOF))
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(body)}, nil
	}

	// hang never replies; it gives up only when the request's context ends.
	hang roundTripFunc = func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
)

// fakeClient returns a Client whose attempts go to steps in turn, the last
// step repeating, and a pointer to the number of attempts made.
func fakeClient(t *testing.T, cfg Config, steps ...roundTripFunc) (*Client, *int) {
	t.Helper()
	calls := 0
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if body, _ := io.ReadAll(r.Body); len(body) == 0 {
			t.Errorf("attempt %d sent an empty body", calls)
		}
		return steps[min(calls, len(steps))-1](r)
	})

	cfg.BaseURL = "http://model.test/v1"
	cfg.Model = "test-model"
	cfg.HTTPClient = &http.Client{Transport: transport}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c, &calls
}

// The tests below run in a synctest bubble, where time is fake: it moves on
// only when every goroutine in the bubble is waiting, so waits take no real time.

func TestCompleteRetries(t *testing.T) {
	tests := []struct {
		name      string
		steps     []roundTripFunc
		wantCalls int
		wantWait  time.Duration // total time spent waiting between attempts
		wantErr   string        // part of the error; "" for success
	}{
		{name: "503 then success", steps: []roundTripFunc{busy, success}, wantCalls: 2, wantWait: time.Second},
		{
			name:      "429 then success",
			steps:     []roundTripFunc{status(http.StatusTooManyRequests, ""), success},
			wantCalls: 2,
			wantWait:  time.Second,
		},
		{name: "broken connection then success", steps: []roundTripFunc{connReset, success}, wantCalls: 2, wantWait: time.Second},
		{name: "reply cut off then success", steps: []roundTripFunc{cutOff, success}, wantCalls: 2, wantWait: time.Second},
		{name: "two failures then success", steps: []roundTripFunc{busy, connReset, success}, wantCalls: 3, wantWait: 3 * time.Second},
		{
			name:      "gives up after three attempts",
			steps:     []roundTripFunc{busy},
			wantCalls: 3,
			wantWait:  3 * time.Second,
			wantErr:   "openai: server replied 503 Service Unavailable: busy",
		},
		{
			name:      "other 4xx not retried",
			steps:     []roundTripFunc{status(http.StatusBadRequest, `{"error":{"message":"bad"}}`)},
			wantCalls: 1,
			wantErr:   "400 Bad Request: bad",
		},
		{
			name:      "bad JSON not retried",
			steps:     []roundTripFunc{status(http.StatusOK, "<html>")},
			wantCalls: 1,
			wantErr:   "decode response",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, calls := fakeClient(t, Config{}, tt.steps...)
				start := time.Now()
				got, err := c.Complete(t.Context(), userSays("hi"))

				if waited := time.Since(start); waited != tt.wantWait {
					t.Errorf("waited %v, want %v", waited, tt.wantWait)
				}
				if *calls != tt.wantCalls {
					t.Errorf("%d attempts, want %d", *calls, tt.wantCalls)
				}
				if tt.wantErr == "" {
					if err != nil {
						t.Fatalf("Complete: %v", err)
					}
					if got.Text != "looks fine" {
						t.Errorf("Text = %q, want %q", got.Text, "looks fine")
					}
				} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("err = %v, want one containing %q", err, tt.wantErr)
				}
			})
		})
	}
}

func TestCompleteTimeout(t *testing.T) {
	tests := []struct {
		name     string
		timeout  time.Duration // Config.Timeout
		deadline time.Duration // the caller's; 0 for none
		want     time.Duration // how long Complete takes
		wantNote bool          // whether the error names the attempt timeout
	}{
		{name: "default timeout", want: DefaultTimeout, wantNote: true},
		{name: "configured timeout", timeout: 90 * time.Second, want: 90 * time.Second, wantNote: true},
		{name: "caller's deadline first", deadline: 30 * time.Second, want: 30 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, calls := fakeClient(t, Config{Timeout: tt.timeout}, hang)
				ctx := t.Context()
				if tt.deadline > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tt.deadline)
					defer cancel()
				}
				start := time.Now()
				_, err := c.Complete(ctx, userSays("hi"))

				if took := time.Since(start); took != tt.want {
					t.Errorf("took %v, want %v", took, tt.want)
				}
				if *calls != 1 {
					t.Errorf("%d attempts, want 1: a timeout is not retried", *calls)
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("err = %v, want context.DeadlineExceeded inside", err)
				}
				if got := strings.Contains(fmt.Sprint(err), "attempt timeout"); got != tt.wantNote {
					t.Errorf("err = %v; names the attempt timeout: %t, want %t", err, got, tt.wantNote)
				}
			})
		})
	}
}

func TestCompleteCanceledWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, calls := fakeClient(t, Config{}, busy)
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := c.Complete(ctx, userSays("hi"))

		// The deadline ends the 1 s wait halfway, before a second attempt.
		if took := time.Since(start); took != 500*time.Millisecond {
			t.Errorf("took %v, want 500ms", took)
		}
		if *calls != 1 {
			t.Errorf("%d attempts, want 1", *calls)
		}
		// Both errors are wrapped: why it stopped, and the failure before.
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want context.DeadlineExceeded inside", err)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("err = %v, want the 503 *APIError inside", err)
		}
	})
}
