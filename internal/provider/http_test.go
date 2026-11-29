package provider

import (
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestProviderErrorMessageIsUsefulAndBounded(t *testing.T) {
	if got := providerErrorMessage([]byte(`{"error":{"message":"quota exceeded"}}`)); got != "quota exceeded" {
		t.Fatalf("got %q, want extracted message", got)
	}
	got := providerErrorMessage([]byte(strings.Repeat("x", maxProviderErrorMessage+100)))
	if len(got) != maxProviderErrorMessage+len("…") {
		t.Fatalf("bounded message length = %d, want %d", len(got), maxProviderErrorMessage+len("…"))
	}
}

func TestParseRetryAfter(t *testing.T) {
	future := time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
	past := time.Now().Add(-30 * time.Second).UTC().Format(http.TimeFormat)

	tests := []struct {
		name  string
		value string
		want  func(time.Duration) bool
	}{
		{"empty", "", func(d time.Duration) bool { return d == 0 }},
		{"integer seconds", "120", func(d time.Duration) bool { return d == 120*time.Second }},
		{"fractional seconds", "1.5", func(d time.Duration) bool { return d == 1500*time.Millisecond }},
		{"zero", "0", func(d time.Duration) bool { return d == 0 }},
		{"negative is clamped", "-3", func(d time.Duration) bool { return d == 0 }},
		{"trailing garbage is rejected", "5abc", func(d time.Duration) bool { return d == 0 }},
		{"duration suffix is not seconds", "1h", func(d time.Duration) bool { return d == 0 }},
		{"NaN is rejected", "NaN", func(d time.Duration) bool { return d == 0 }},
		{"HTTP-date in the future", future, func(d time.Duration) bool { return d > 20*time.Second && d <= 31*time.Second }},
		{"HTTP-date in the past", past, func(d time.Duration) bool { return d == 0 }},
		{"overflow saturates", "99999999999999999999", func(d time.Duration) bool { return d == time.Duration(math.MaxInt64) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseRetryAfter(tc.value); !tc.want(got) {
				t.Fatalf("parseRetryAfter(%q) = %v", tc.value, got)
			}
		})
	}
}
