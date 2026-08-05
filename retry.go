package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"
)

// RetryConfig tunes how doWithRetry paces retries for one provider. The zero
// value gives a sane default (3 attempts, 500ms..10s backoff, 429-only).
// Each provider picks its own Min so bursts are throttled at the cadence the
// provider asks for, without hardcoding any single retry period.
type RetryConfig struct {
	// Attempts is the total number of HTTP attempts including the first.
	// Zero means 3.
	Attempts int
	// Min is the floor for the wait between attempts when the response gives
	// no explicit retry hint. Zero means 500ms.
	Min time.Duration
	// Max caps the wait between attempts (Retry-After header, body hint, and
	// the backoff alike). Zero means 10s.
	Max time.Duration
	// Retry5xx additionally retries 5xx responses, not just 429. Opt-in: a
	// 5xx is usually a real failure, not a rate limit.
	Retry5xx bool
}

// doWithRetry executes the request built by req (called fresh on every attempt
// so request bodies are replayed) and returns the final response with its body
// open. HTTP 429 (and, when configured, 5xx) are retried up to cfg.Attempts
// times. The wait between attempts is, in order of authority:
//
//  1. a documented retry hint in the response body (see retryAfterFromBody),
//  2. the standard Retry-After header (RFC 9110) — seconds or HTTP-date,
//  3. a fixed cfg.Min backoff.
//
// Network errors and non-retryable statuses are returned immediately.
func doWithRetry(ctx context.Context, client *http.Client, cfg RetryConfig, req func() (*http.Request, error)) (*http.Response, error) {
	attempts := cfg.Attempts
	if attempts <= 0 {
		attempts = 3
	}
	minWait, maxWait := cfg.Min, cfg.Max
	if minWait <= 0 {
		minWait = 500 * time.Millisecond
	}
	if maxWait <= 0 {
		maxWait = 10 * time.Second
	}

	var resp *http.Response
	var err error
	for i := 0; i < attempts; i++ {
		var r *http.Request
		r, err = req()
		if err != nil {
			return nil, err
		}
		resp, err = client.Do(r)
		if err != nil {
			return nil, err
		}
		retryable := resp.StatusCode == http.StatusTooManyRequests ||
			(cfg.Retry5xx && resp.StatusCode >= 500)
		if !retryable {
			return resp, nil
		}
		if i == attempts-1 {
			return resp, nil // last attempt: surface the final status
		}
		wait := retryWait(resp, cfg, minWait, maxWait)
		io.Copy(io.Discard, resp.Body) // drain for connection reuse
		resp.Body.Close()
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return resp, err
}

// retryWait resolves the pause before the next attempt. A documented body hint
// comes first (providers that send the wait in the response body rather than a
// header), then the Retry-After header, then Min. Every result is clamped to
// [minWait, maxWait].
func retryWait(resp *http.Response, cfg RetryConfig, minWait, maxWait time.Duration) time.Duration {
	if w, ok := retryAfterFromBody(resp.Body); ok && w > 0 {
		return clampDuration(w, minWait, maxWait)
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs >= 0 {
			return clampDuration(time.Duration(secs)*time.Second, minWait, maxWait)
		}
		if t, err := http.ParseTime(ra); err == nil {
			if d := time.Until(t); d > 0 {
				return clampDuration(d, minWait, maxWait)
			}
		}
	}
	return minWait
}

// retryAfterFromBody looks for a documented retry hint in a rate-limited
// response body. There is no standard for body hints, so it probes the common
// JSON keys providers use ("retry_after", "retryAfter"), both as a top-level
// number and inside a wrapped error object, e.g.
//
//	{"retry_after": 60}
//	{"error": {"retry_after": 60}}
//
// The body is consumed; ok is false when no usable hint is found.
func retryAfterFromBody(body io.ReadCloser) (time.Duration, bool) {
	if body == nil {
		return 0, false
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return 0, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return 0, false
	}
	if secs, ok := retrySeconds(raw); ok {
		return time.Duration(secs) * time.Second, true
	}
	// Wrapped forms: {"error": {"retry_after": N}} or {"error": {...}} with the
	// hint one level up at {"error": {"code": ...}} — probe nested objects.
	if errRaw, ok := raw["error"]; ok {
		var nested map[string]json.RawMessage
		if json.Unmarshal(errRaw, &nested) == nil {
			if secs, ok := retrySeconds(nested); ok {
				return time.Duration(secs) * time.Second, true
			}
		}
	}
	return 0, false
}

// retrySeconds extracts a whole number of seconds from known keys, accepting a
// number or a numeric string.
func retrySeconds(m map[string]json.RawMessage) (int, bool) {
	for _, key := range []string{"retry_after", "retryAfter", "retry_after_seconds", "retryAfterSeconds"} {
		v, ok := m[key]
		if !ok {
			continue
		}
		var n json.Number
		if err := json.Unmarshal(v, &n); err == nil {
			if i, err := strconv.Atoi(n.String()); err == nil && i > 0 {
				return i, true
			}
		}
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			if i, err := strconv.Atoi(s); err == nil && i > 0 {
				return i, true
			}
		}
	}
	return 0, false
}

func clampDuration(d, lo, hi time.Duration) time.Duration {
	if d < lo {
		return lo
	}
	if d > hi {
		return hi
	}
	return d
}
