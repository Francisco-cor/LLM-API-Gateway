package main

import (
	"net/http"
	"sync/atomic"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/config"
)

// corsAllowedHeaders is the single live CORS allowlist for the data plane.
// Keep it aligned with the headers the handlers actually read (retries,
// idempotency, cache controls, tenant scoping and conditional requests).
const corsAllowedHeaders = "Content-Type, Authorization, X-Request-ID, Idempotency-Key, X-Cache-Skip, X-Cache-TTL, X-Tenant-ID, If-Match"

// corsMaxAge caches a successful preflight for ten minutes, matching the
// previous data-plane behavior while avoiding one OPTIONS round trip per call.
const corsMaxAge = "600"

// dynamicCORS keeps the allowed-origin set in an atomic value so SIGHUP and
// the admin API can change CORS policy without rebuilding the HTTP server.
type dynamicCORS struct {
	allowed atomic.Value // map[string]bool (immutable after Store)
}

func newDynamicCORS(origins []string) *dynamicCORS {
	c := &dynamicCORS{}
	c.Set(origins)
	return c
}

// Set atomically replaces the allowed origins. Entries are normalized so a
// trailing slash or uppercase host still matches what a browser sends.
func (c *dynamicCORS) Set(origins []string) {
	allowed := make(map[string]bool, len(origins))
	for _, o := range origins {
		if normalized, err := config.NormalizeOrigin(o); err == nil {
			allowed[normalized] = true
		} else {
			allowed[o] = true
		}
	}
	c.allowed.Store(allowed)
}

func (c *dynamicCORS) list() map[string]bool {
	v, _ := c.allowed.Load().(map[string]bool)
	return v
}

// Wrap returns the middleware. The wrapper is installed unconditionally so
// enabling CORS later through a reload takes effect immediately.
func (c *dynamicCORS) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Cache correctness comes first: even a rejection varies by Origin.
		w.Header().Add("Vary", "Origin")
		allowed := c.list()
		if len(allowed) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		origin := r.Header.Get("Origin")
		permitted := origin != "" && (allowed["*"] || allowed[origin])
		if permitted {
			if allowed["*"] {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else {
				w.Header().Set("Access-Control-Allow-Origin", origin)
			}
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", corsAllowedHeaders)
			w.Header().Set("Access-Control-Max-Age", corsMaxAge)
		}
		if r.Method == http.MethodOptions {
			if origin != "" && !allowed["*"] && !allowed[origin] {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if origin != "" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			// An OPTIONS request without Origin is not a CORS preflight;
			// let the router decide (405/404) instead of masking it as 204.
		}
		next.ServeHTTP(w, r)
	})
}
