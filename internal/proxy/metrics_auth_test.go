package proxy

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const testMetricsToken = "test-metrics-token-0123456789abcdef"

func TestRequireMetricsTokenPassthroughWhenUnset(t *testing.T) {
	var calls atomic.Int32
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	RequireMetricsToken("", next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("status = %d calls = %d, want 200 and one handler call", rec.Code, calls.Load())
	}
}

func TestRequireMetricsTokenRejectsMissingOrWrongToken(t *testing.T) {
	cases := []struct {
		name   string
		header string
		want   int
	}{
		{"no header", "", http.StatusUnauthorized},
		{"empty bearer", "Bearer ", http.StatusUnauthorized},
		{"wrong token", "Bearer wrong-token-0123456789", http.StatusUnauthorized},
		{"bare token", testMetricsToken, http.StatusUnauthorized},
		{"wrong scheme", "Basic " + testMetricsToken, http.StatusUnauthorized},
		{"correct token", "Bearer " + testMetricsToken, http.StatusOK},
		{"case-insensitive scheme", "bearer " + testMetricsToken, http.StatusOK},
		{"surrounding spaces", "Bearer  " + testMetricsToken + " ", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			RequireMetricsToken(testMetricsToken, next).ServeHTTP(rec, req)

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusOK {
				if calls.Load() != 1 {
					t.Fatal("wrapped handler was not called for a valid token")
				}
				return
			}
			if calls.Load() != 0 {
				t.Fatal("wrapped handler ran despite a missing or invalid token")
			}
			if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
				t.Fatalf("Content-Type = %q", got)
			}
			if !strings.Contains(rec.Header().Get("WWW-Authenticate"), "Bearer") {
				t.Fatalf("WWW-Authenticate = %q", rec.Header().Get("WWW-Authenticate"))
			}
			var body struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("401 body is not JSON: %v", err)
			}
			if body.Error != "metrics authentication required" {
				t.Fatalf("error = %q", body.Error)
			}
			if tc.header != "" && strings.Contains(rec.Body.String(), tc.header) {
				t.Fatal("401 body echoed credential material")
			}
			if strings.Contains(rec.Body.String(), testMetricsToken) {
				t.Fatal("401 body echoed the configured token")
			}
		})
	}
}

// TestRequireMetricsTokenDoesNotLogToken pins the secret-handling contract: a
// scrape token must never reach the structured logs, not even when it is wrong.
func TestRequireMetricsTokenDoesNotLogToken(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const wrongToken = "wrong-token-0123456789abcdef"
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		slog.Info("metrics scraped")
		w.WriteHeader(http.StatusOK)
	})
	handler := RequireMetricsToken(testMetricsToken, next)
	for _, header := range []string{"Bearer " + wrongToken, "Bearer " + testMetricsToken} {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.Header.Set("Authorization", header)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}

	logged := logs.String()
	if strings.Contains(logged, testMetricsToken) || strings.Contains(logged, wrongToken) {
		t.Fatalf("logs leaked a scrape token: %q", logged)
	}
}
