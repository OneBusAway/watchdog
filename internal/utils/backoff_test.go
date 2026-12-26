package utils

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDoWithBackoff(t *testing.T) {
	tests := []struct {
		name          string
		maxRetries    int
		ctxTimeout    time.Duration
		handler       func(req *http.Request) (*http.Response, error)
		expectErr     string
		expectCalls   int
		expectSuccess bool
	}{
		{
			name:       "success on first try",
			maxRetries: 3,
			handler: func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
			},
			expectErr:     "",
			expectCalls:   1,
			expectSuccess: true,
		},
		{
			name:       "success after a few retries",
			maxRetries: 3,
			handler: func() func(req *http.Request) (*http.Response, error) {
				calls := 0
				return func(req *http.Request) (*http.Response, error) {
					calls++
					if calls < 3 {
						return nil, errors.New("transient")
					}
					return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
				}
			}(),
			expectErr:     "",
			expectCalls:   3,
			expectSuccess: true,
		},
		{
			name:       "exhausts retries",
			maxRetries: 2,
			handler: func(req *http.Request) (*http.Response, error) {
				return nil, errors.New("permanent")
			},
			expectErr:     "max retries exceeded",
			expectCalls:   3,
			expectSuccess: false,
		},
		{
			name:       "context cancelled returns promptly",
			maxRetries: 5,
			ctxTimeout: 50 * time.Millisecond,
			handler: func(req *http.Request) (*http.Response, error) {
				return nil, errors.New("keep failing")
			},
			expectErr:     "context deadline exceeded",
			expectSuccess: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.ctxTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.ctxTimeout)
				defer cancel()
			}

			var calls int
			client := &http.Client{
				Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					return tt.handler(req)
				}),
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.invalid/", nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}

			resp, err := DoWithBackoff(ctx, client, req, tt.maxRetries)
			if tt.expectErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.expectErr)
				}
				if !strings.Contains(err.Error(), tt.expectErr) {
					t.Fatalf("expected error containing %q, got %q", tt.expectErr, err.Error())
				}
				if resp != nil {
					resp.Body.Close()
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			} else if resp == nil {
				t.Fatalf("expected non-nil response on success")
			} else if resp.StatusCode != 200 {
				t.Fatalf("expected 200, got %d", resp.StatusCode)
			}
			if tt.expectSuccess {
				if resp == nil || resp.StatusCode != 200 {
					t.Fatalf("expected successful response, got %v", resp)
				}
				resp.Body.Close()
			}
			if tt.expectCalls > 0 && calls != tt.expectCalls {
				t.Fatalf("expected %d calls, got %d", tt.expectCalls, calls)
			}
		})
	}
}

// roundTripperFunc adapts a function to http.RoundTripper so we can count
// invocations without spinning up a real server.
type roundTripperFunc func(req *http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type trackingBody struct {
	closed bool
}

func (b *trackingBody) Read([]byte) (int, error) { return 0, errors.New("unused") }
func (b *trackingBody) Close() error             { b.closed = true; return nil }

func TestDoWithBackoff_ClosesBodyOnError(t *testing.T) {
	body := &trackingBody{}
	client := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusFound, Body: body}, errors.New("redirect failed")
		}),
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.invalid/", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = DoWithBackoff(ctx, client, req, 1)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !body.closed {
		t.Fatal("expected non-nil resp.Body to be closed when client.Do returns an error")
	}
}

func TestNextBackoffDelayWithCap_NoOverflow(t *testing.T) {
	maxBackoff := time.Duration(math.MaxInt64)
	if got := NextBackoffDelayWithCap(maxBackoff, maxBackoff); got != maxBackoff {
		t.Fatalf("NextBackoffDelayWithCap(MaxInt64, MaxInt64) = %v, want %v", got, maxBackoff)
	}
	if got := NextBackoffDelayWithCap(maxBackoff/2+1, maxBackoff); got != maxBackoff {
		t.Fatalf("NextBackoffDelayWithCap(MaxInt64/2+1, MaxInt64) = %v, want %v", got, maxBackoff)
	}
	if got := NextBackoffDelayWithCap(-time.Second, maxBackoff); got != 0 {
		t.Fatalf("NextBackoffDelayWithCap(-1s, MaxInt64) = %v, want 0", got)
	}
	if got := NextBackoffDelayWithCap(time.Second, 0); got != 0 {
		t.Fatalf("NextBackoffDelayWithCap(1s, 0) = %v, want 0", got)
	}
}
