package httpx

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func setBackoff(t *testing.T, d time.Duration) {
	t.Helper()
	orig := Backoff
	Backoff = d
	t.Cleanup(func() { Backoff = orig })
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type spyBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *spyBody) Close() error {
	b.closed.Store(true)
	return nil
}

func TestRetries(t *testing.T) {
	setBackoff(t, time.Millisecond)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) < 3 {
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	resp, err := Do(context.Background(), srv.Client(), func() (*http.Request, error) {
		return http.NewRequest("GET", srv.URL, nil)
	})
	if err != nil || resp.StatusCode != 200 || n.Load() != 3 {
		t.Fatalf("err=%v n=%d", err, n.Load())
	}
	resp.Body.Close()
}

func TestNoRetryOn4xxAndCancel(t *testing.T) {
	setBackoff(t, time.Millisecond)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); w.WriteHeader(400) }))
	defer srv.Close()
	resp, err := Do(context.Background(), srv.Client(), func() (*http.Request, error) { return http.NewRequest("GET", srv.URL, nil) })
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 || n.Load() != 1 {
		t.Fatalf("4xx status=%d retried=%d", resp.StatusCode, n.Load())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Do(ctx, srv.Client(), func() (*http.Request, error) { return http.NewRequest("GET", srv.URL, nil) }); err == nil {
		t.Fatal("expected cancel error")
	}
}

func TestRetryAfter429(t *testing.T) {
	t.Run("numeric", func(t *testing.T) {
		setBackoff(t, 5*time.Second) // proves Retry-After=0 overrides Backoff
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		resp, err := Do(ctx, srv.Client(), func() (*http.Request, error) { return http.NewRequest("GET", srv.URL, nil) })
		if err != nil || resp.StatusCode != 200 || n.Load() != 2 {
			t.Fatalf("err=%v resp=%v n=%d", err, resp, n.Load())
		}
		resp.Body.Close()
	})

	t.Run("http-date past clamps to zero", func(t *testing.T) {
		setBackoff(t, 5*time.Second)
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				w.Header().Set("Retry-After", time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat))
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		resp, err := Do(ctx, srv.Client(), func() (*http.Request, error) { return http.NewRequest("GET", srv.URL, nil) })
		if err != nil || resp.StatusCode != 200 || n.Load() != 2 {
			t.Fatalf("err=%v resp=%v n=%d", err, resp, n.Load())
		}
		resp.Body.Close()
	})

	t.Run("http-date future waits until cancelled", func(t *testing.T) {
		setBackoff(t, time.Millisecond)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", time.Now().Add(time.Minute).UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err := Do(ctx, srv.Client(), func() (*http.Request, error) { return http.NewRequest("GET", srv.URL, nil) })
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
	})
}

func TestExhaustsAttempts(t *testing.T) {
	t.Run("5xx", func(t *testing.T) {
		setBackoff(t, time.Millisecond)
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			w.WriteHeader(502)
		}))
		defer srv.Close()
		resp, err := Do(context.Background(), srv.Client(), func() (*http.Request, error) { return http.NewRequest("GET", srv.URL, nil) })
		if err != nil {
			t.Fatalf("expected final 502 response without err, got %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != 502 || n.Load() != maxAttempts {
			t.Fatalf("status=%d attempts=%d", resp.StatusCode, n.Load())
		}
	})

	t.Run("network error", func(t *testing.T) {
		setBackoff(t, time.Millisecond)
		var n atomic.Int32
		c := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			n.Add(1)
			return nil, errors.New("dial tcp: connection refused")
		})}
		_, err := Do(context.Background(), c, func() (*http.Request, error) { return http.NewRequest("GET", "http://example.invalid", nil) })
		if err == nil || n.Load() != maxAttempts || !strings.Contains(err.Error(), "after 5 attempts") {
			t.Fatalf("err=%v attempts=%d", err, n.Load())
		}
	})
}

func TestBuildErrorAndCancelDuringBackoff(t *testing.T) {
	setBackoff(t, 5*time.Second)
	buildErr := errors.New("bad request")
	_, err := Do(context.Background(), http.DefaultClient, func() (*http.Request, error) {
		return nil, buildErr
	})
	if !errors.Is(err, buildErr) {
		t.Fatalf("expected buildErr, got %v", err)
	}

	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(503)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = Do(ctx, srv.Client(), func() (*http.Request, error) { return http.NewRequest("GET", srv.URL, nil) })
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second || n.Load() != 1 {
		t.Fatalf("err=%v elapsed=%v attempts=%d", err, time.Since(start), n.Load())
	}
}

func TestClosesBodyOnErrorAndCancelledRetryable(t *testing.T) {
	setBackoff(t, time.Millisecond)

	t.Run("non-nil body with error", func(t *testing.T) {
		body := &spyBody{Reader: strings.NewReader("redirecting")}
		ctx, cancel := context.WithCancel(context.Background())
		c := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"/next"}},
					Body:       body,
				}, nil
			}),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				cancel()
				return errors.New("stop redirect")
			},
		}
		resp, err := Do(ctx, c, func() (*http.Request, error) { return http.NewRequest("GET", "http://example.invalid", nil) })
		if err == nil || resp != nil || !body.closed.Load() {
			t.Fatalf("err=%v resp=%v closed=%v", err, resp, body.closed.Load())
		}
	})

	t.Run("cancelled ctx with retryable status", func(t *testing.T) {
		body := &spyBody{Reader: strings.NewReader("busy")}
		ctx, cancel := context.WithCancel(context.Background())
		c := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			cancel()
			return &http.Response{StatusCode: 503, Body: body}, nil
		})}
		resp, err := Do(ctx, c, func() (*http.Request, error) { return http.NewRequest("GET", "http://example.invalid", nil) })
		if !errors.Is(err, context.Canceled) || resp != nil || !body.closed.Load() {
			t.Fatalf("err=%v resp=%v closed=%v", err, resp, body.closed.Load())
		}
	})
}
