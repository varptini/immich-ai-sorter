// Package httpx provides an HTTP helper with bounded exponential-backoff retries.
package httpx

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Backoff is the initial retry delay; it doubles per attempt (variable for tests).
var Backoff = time.Second

const (
	maxAttempts = 5
	maxDelay    = 30 * time.Second
)

// DoOnce sends the request built by build exactly once, without retries.
// Callers that implement their own fallback (e.g. a provider chain) can use it.
func DoOnce(ctx context.Context, c *http.Client, build func() (*http.Request, error)) (*http.Response, error) {
	req, err := build()
	if err != nil {
		return nil, err
	}
	return c.Do(req.WithContext(ctx))
}

// Do sends the request built by build, retrying on network errors, 429 and 5xx.
// Retry-After (seconds or HTTP-date) is honored. The caller must close the returned body.
func Do(ctx context.Context, c *http.Client, build func() (*http.Request, error)) (*http.Response, error) {
	delay := Backoff
	for attempt := 1; ; attempt++ {
		req, err := build()
		if err != nil {
			return nil, err
		}
		resp, err := c.Do(req.WithContext(ctx))
		if err != nil {
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			if ctx.Err() != nil {
				return nil, err
			}
			if attempt == maxAttempts {
				return nil, fmt.Errorf("after %d attempts: %w", attempt, err)
			}
		} else {
			retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
			if !retryable {
				return resp, nil
			}
			if ctx.Err() != nil {
				resp.Body.Close()
				return nil, ctx.Err()
			}
			if attempt == maxAttempts {
				return resp, nil // caller reports the final status
			}
		}

		wait := delay
		if err == nil {
			if d, ok := retryAfter(resp.Header.Get("Retry-After")); ok {
				wait = d
			}
			io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
		}

		timer := time.NewTimer(min(wait, maxDelay))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		delay *= 2
	}
}

func retryAfter(h string) (time.Duration, bool) {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0, false
	}
	if s, err := strconv.Atoi(h); err == nil {
		if s >= 0 {
			return time.Duration(s) * time.Second, true
		}
		return 0, false
	}
	if t, err := http.ParseTime(h); err == nil {
		return max(time.Until(t), 0), true
	}
	return 0, false
}
