package proxy

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
)

// RequireMetricsToken wraps the Prometheus handler with an optional bearer
// token check. An empty token preserves the historical public endpoint, so
// existing deployments keep working after an upgrade.
//
// The token is a scrape credential, not a tenant key: it is compared by
// SHA-256 in constant time, never logged, and the 401 response deliberately
// says nothing about whether a token was configured.
func RequireMetricsToken(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	expected := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided := sha256.Sum256([]byte(metricsBearerToken(r.Header.Get("Authorization"))))
		if subtle.ConstantTimeCompare(provided[:], expected[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "metrics authentication required"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// metricsBearerToken extracts the credentials from an RFC 9110 Authorization
// header. Any other scheme (or an empty value) yields no token.
func metricsBearerToken(header string) string {
	const prefix = "bearer "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}
