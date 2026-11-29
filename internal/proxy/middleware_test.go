package proxy

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/ratelimit"
)

func TestMetricPathBoundsUnknownRoutes(t *testing.T) {
	if got := metricPath("/v1/chat/completions"); got != "/v1/chat/completions" {
		t.Fatalf("known route normalized to %q", got)
	}
	if got := metricPath("/tenant/secret/123"); got != "/other" {
		t.Fatalf("unknown route normalized to %q, want /other", got)
	}
}

func TestRateLimitWithEnabledCanToggle(t *testing.T) {
	limiter := ratelimit.New(60, 1)
	defer limiter.Close()
	enabled := &atomic.Bool{}
	nextCalls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nextCalls++
		w.WriteHeader(http.StatusNoContent)
	})
	h := RateLimitWithEnabled(limiter, nil, enabled, next)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent || nextCalls != 1 {
		t.Fatalf("disabled limiter: status=%d nextCalls=%d", w.Code, nextCalls)
	}

	enabled.Store(true)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent || nextCalls != 2 {
		t.Fatalf("enabled limiter first request: status=%d nextCalls=%d", w.Code, nextCalls)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests || nextCalls != 2 {
		t.Fatalf("enabled limiter second request: status=%d nextCalls=%d", w.Code, nextCalls)
	}

	enabled.Store(false)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent || nextCalls != 3 {
		t.Fatalf("re-disabled limiter: status=%d nextCalls=%d", w.Code, nextCalls)
	}
}

func TestRateLimitHeadersOnAllowedAndRejected(t *testing.T) {
	limiter := ratelimit.New(60, 2)
	defer limiter.Close()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	h := RateLimitWithEnabled(limiter, nil, nil, next)

	request := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
		return rec
	}

	first := request()
	if first.Code != http.StatusNoContent {
		t.Fatalf("first status = %d", first.Code)
	}
	if got := first.Header().Get("X-RateLimit-Limit"); got != "60" {
		t.Fatalf("X-RateLimit-Limit = %q, want 60", got)
	}
	if got := first.Header().Get("X-RateLimit-Remaining"); got != "1" {
		t.Fatalf("first X-RateLimit-Remaining = %q, want 1", got)
	}
	if got := first.Header().Get("X-RateLimit-Reset"); got != "0" {
		t.Fatalf("first X-RateLimit-Reset = %q, want 0", got)
	}

	second := request()
	if second.Code != http.StatusNoContent {
		t.Fatalf("second status = %d", second.Code)
	}
	if got := second.Header().Get("X-RateLimit-Remaining"); got != "0" {
		t.Fatalf("second X-RateLimit-Remaining = %q, want 0", got)
	}

	third := request()
	if third.Code != http.StatusTooManyRequests {
		t.Fatalf("third status = %d, want 429", third.Code)
	}
	if got := third.Header().Get("X-RateLimit-Limit"); got != "60" {
		t.Fatalf("rejection X-RateLimit-Limit = %q, want 60", got)
	}
	if got := third.Header().Get("X-RateLimit-Remaining"); got != "0" {
		t.Fatalf("rejection X-RateLimit-Remaining = %q, want 0", got)
	}
	if got := third.Header().Get("X-RateLimit-Reset"); got != "1" {
		t.Fatalf("rejection X-RateLimit-Reset = %q, want 1", got)
	}
	if got := third.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
}
