package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDoWithRetrySucceedsImmediately(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	calls := 0
	client := &http.Client{}
	resp, err := doWithRetry(context.Background(), client, RetryConfig{}, func() (*http.Request, error) {
		calls++
		return http.NewRequest(http.MethodGet, srv.URL, nil)
	})
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if calls != 1 {
		t.Fatalf("expected 1 attempt, got %d", calls)
	}
}

func TestDoWithRetryRetries429(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	resp, err := doWithRetry(context.Background(), &http.Client{}, RetryConfig{Min: time.Nanosecond}, func() (*http.Request, error) {
		return http.NewRequest(http.MethodGet, srv.URL, nil)
	})
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	resp.Body.Close()
	if calls != 3 {
		t.Fatalf("expected 3 attempts, got %d", calls)
	}
}

func TestDoWithRetryExhaustsAttempts(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	resp, err := doWithRetry(context.Background(), &http.Client{}, RetryConfig{Min: time.Nanosecond, Attempts: 3}, func() (*http.Request, error) {
		return http.NewRequest(http.MethodGet, srv.URL, nil)
	})
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	resp.Body.Close()
	if calls != 3 {
		t.Fatalf("expected 3 attempts, got %d", calls)
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected final 429, got %d", resp.StatusCode)
	}
}

func TestDoWithRetryNonRetryableStatus(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	resp, err := doWithRetry(context.Background(), &http.Client{}, RetryConfig{}, func() (*http.Request, error) {
		return http.NewRequest(http.MethodGet, srv.URL, nil)
	})
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	resp.Body.Close()
	if calls != 1 {
		t.Fatalf("expected 1 attempt for 404, got %d", calls)
	}
}

func TestDoWithRetry5xxOptIn(t *testing.T) {
	for _, retry5xx := range []bool{false, true} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if retry5xx && calls == 1 {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("ok"))
		}))
		resp, err := doWithRetry(context.Background(), &http.Client{}, RetryConfig{Min: time.Nanosecond, Retry5xx: retry5xx}, func() (*http.Request, error) {
			return http.NewRequest(http.MethodGet, srv.URL, nil)
		})
		if err != nil {
			t.Fatalf("retry5xx=%v: do: %v", retry5xx, err)
		}
		resp.Body.Close()
		srv.Close()
		want := 1
		if retry5xx {
			want = 2
		}
		if calls != want {
			t.Fatalf("retry5xx=%v: expected %d attempts, got %d", retry5xx, want, calls)
		}
	}
}

func TestRetryWaitPrecedence(t *testing.T) {
	min, max := time.Second, 10*time.Second

	// Header only: numeric Retry-After wins.
	hdr := &http.Response{Header: http.Header{"Retry-After": []string{"5"}}}
	if got := retryWait(hdr, RetryConfig{}, min, max); got != 5*time.Second {
		t.Fatalf("header seconds: got %v", got)
	}

	// Header clamped to Max.
	hdrBig := &http.Response{Header: http.Header{"Retry-After": []string{"300"}}}
	if got := retryWait(hdrBig, RetryConfig{}, min, max); got != max {
		t.Fatalf("header clamp: got %v", got)
	}

	// Documented body hint is authoritative over the header.
	body := io.NopCloser(strings.NewReader(`{"retry_after":7}`))
	both := &http.Response{
		Header: http.Header{"Retry-After": []string{"5"}},
		Body:   body,
	}
	if got := retryWait(both, RetryConfig{}, min, max); got != 7*time.Second {
		t.Fatalf("body precedence: got %v", got)
	}

	// Nested "error" object shape is also probed.
	nested := &http.Response{
		Header: http.Header{"Retry-After": []string{"5"}},
		Body:   io.NopCloser(strings.NewReader(`{"error":{"retry_after":9}}`)),
	}
	if got := retryWait(nested, RetryConfig{}, min, max); got != 9*time.Second {
		t.Fatalf("nested body precedence: got %v", got)
	}

	// Unrecognized body falls back to the header.
	unknown := &http.Response{
		Header: http.Header{"Retry-After": []string{"5"}},
		Body:   io.NopCloser(strings.NewReader(`{"message":"please wait"}`)),
	}
	if got := retryWait(unknown, RetryConfig{}, min, max); got != 5*time.Second {
		t.Fatalf("unparsed body fallback: got %v", got)
	}

	// No hints: Min.
	none := &http.Response{Header: http.Header{}}
	if got := retryWait(none, RetryConfig{}, min, max); got != min {
		t.Fatalf("fallback: got %v", got)
	}
}
