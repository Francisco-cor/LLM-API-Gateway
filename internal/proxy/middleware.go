package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/metrics"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/ratelimit"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/tenant"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// statusRecorder captures the status code written by the wrapped handler so
// it can be logged after the response is sent.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.wroteHeader {
		return
	}
	r.status = status
	r.wroteHeader = true
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	return r.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach optional capabilities on the
// underlying writer, while the explicit methods below keep compatibility with
// handlers that use type assertions (notably SSE streaming).
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) Flush() {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := r.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return h.Hijack()
}

func (r *statusRecorder) Push(target string, opts *http.PushOptions) error {
	p, ok := r.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return p.Push(target, opts)
}

func (r *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	if rf, ok := r.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	return io.Copy(r.ResponseWriter, src)
}

// requestIDPattern bounds client-supplied request ids to a short, log-safe
// ASCII alphabet. Values outside it are replaced so a client cannot inject
// control characters or unbounded strings into responses, logs or
// usage_events.request_id.
var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{8,128}$`)

func validRequestID(id string) bool {
	return requestIDPattern.MatchString(id)
}

// RequestID ensures every request carries a valid X-Request-ID header,
// generating one when the caller omitted it or supplied an invalid value, and
// reflects the accepted id in the response.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !validRequestID(id) {
			id = generateRequestID()
			r.Header.Set("X-Request-ID", id)
		}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r)
	})
}

// Logging logs each request's method, path, status, latency, and request ID.
// It also extracts tenant/provider/trace_id for contextual observability (Fase 5).
func Logging(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r)

		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"latency_ms", time.Since(start).Milliseconds(),
			"request_id", r.Header.Get("X-Request-ID"),
		}
		if tenantID := r.Header.Get(tenant.Header); tenantID != "" {
			attrs = append(attrs, "tenant", tenantID)
		}
		if prov := rec.Header().Get("X-Gateway-Provider"); prov != "" {
			attrs = append(attrs, "provider", prov)
		} else if prov := w.Header().Get("X-Gateway-Provider"); prov != "" {
			attrs = append(attrs, "provider", prov)
		}
		if traceID := TraceIDFromContextOrHeader(r.Context(), rec.Header()); traceID != "" {
			attrs = append(attrs, "trace_id", traceID)
		}
		log.Info("request", attrs...)
	})
}

// TraceIDFromContextOrHeader returns the trace id for log correlation. It
// prefers the span attached to ctx, then falls back to the traceparent that
// Tracing injects into the response. That fallback matters when Logging wraps
// Tracing: the inner middleware attaches the span to a request copy, so the
// outer request context never sees it, but the response header does.
func TraceIDFromContextOrHeader(ctx context.Context, header http.Header) string {
	if span := trace.SpanFromContext(ctx); span.SpanContext().IsValid() {
		return span.SpanContext().TraceID().String()
	}
	return TraceIDFromHeader(header)
}

// TraceIDFromHeader extracts a trace id from a traceparent header.
func TraceIDFromHeader(header http.Header) string {
	if header == nil {
		return ""
	}
	ctx := otel.GetTextMapPropagator().Extract(context.Background(), propagation.HeaderCarrier(header))
	if spanCtx := trace.SpanContextFromContext(ctx); spanCtx.IsValid() {
		return spanCtx.TraceID().String()
	}
	return ""
}

// SecurityHeaders adds baseline security headers.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// CORS returns middleware that handles CORS headers. If allowedOrigins is empty, CORS is disabled.
func CORS(allowedOrigins []string) func(http.Handler) http.Handler {
	allowed := make(map[string]bool, len(allowedOrigins))
	for _, o := range allowedOrigins {
		allowed[o] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(allowedOrigins) == 0 {
				next.ServeHTTP(w, r)
				return
			}
			origin := r.Header.Get("Origin")
			originAllowed := allowed[origin] || (allowed["*"] && origin != "")
			if originAllowed {
				w.Header().Add("Vary", "Origin")
				if origin == "" && allowed["*"] {
					w.Header().Set("Access-Control-Allow-Origin", "*")
				} else {
					w.Header().Set("Access-Control-Allow-Origin", origin)
				}
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Request-ID, X-Tenant-ID, X-Cache-Skip, X-Cache-TTL, X-Admin-API-Key")
				w.Header().Set("Access-Control-Max-Age", "600")
			}
			if r.Method == http.MethodOptions {
				// A preflight is only successful for an allowed origin. With no
				// Origin header this is not a preflight, so pass it through.
				if origin == "" {
					next.ServeHTTP(w, r)
					return
				}
				if !originAllowed {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// Metrics records Prometheus metrics per request (Fase 5).
func Metrics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		duration := time.Since(start).Seconds()
		provider := rec.Header().Get("X-Gateway-Provider")
		if provider == "" {
			provider = w.Header().Get("X-Gateway-Provider")
		}
		if provider == "" {
			provider = "unknown"
		}
		path := metricPath(r.URL.Path)
		metrics.RequestsTotal.WithLabelValues(r.Method, path, strconv.Itoa(rec.status), provider).Inc()
		metrics.RequestDuration.WithLabelValues(r.Method, path, provider).Observe(duration)
		if rec.status >= 500 {
			metrics.ProviderErrors.WithLabelValues(provider, strconv.Itoa(rec.status)).Inc()
		}
	})
}

// Tracing creates an OTEL span per HTTP request and propagates traceparent (Fase 5).
func Tracing(serviceName string) func(http.Handler) http.Handler {
	tracer := otel.Tracer(serviceName)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
			route := metricPath(r.URL.Path)
			ctx, span := tracer.Start(ctx, r.Method+" "+route,
				trace.WithAttributes(
					attribute.String("http.method", r.Method),
					attribute.String("http.route", route),
				),
				trace.WithSpanKind(trace.SpanKindServer),
			)
			defer span.End()

			// Inject traceparent into response for debugging
			otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(w.Header()))

			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r.WithContext(ctx))

			span.SetAttributes(
				attribute.Int("http.status_code", rec.status),
				attribute.String("gateway.provider", rec.Header().Get("X-Gateway-Provider")),
			)
			if rec.status >= 500 {
				span.SetStatus(codes.Error, fmt.Sprintf("HTTP %d", rec.status))
			}
		})
	}
}

// RateLimit enforces a per-client token bucket. Authenticated requests are
// keyed by the tenant from the auth context; unauthenticated requests are keyed
// by peer address, never by client-supplied credentials.
func RateLimit(limiter ratelimit.Backend, next http.Handler) http.Handler {
	return RateLimitWithOverrides(limiter, nil, next)
}

// RateLimitWithOverrides applies the model-specific RPM/burst override before
// the downstream handler consumes the request body. The body is restored so
// request decoding remains the handler's responsibility.
func RateLimitWithOverrides(limiter ratelimit.Backend, overrides *ratelimit.OverrideStore, next http.Handler) http.Handler {
	return RateLimitWithEnabled(limiter, overrides, nil, next)
}

// RateLimitWithEnabled keeps the middleware in the chain while allowing the
// control plane to enable or disable it without rebuilding the HTTP server.
// A nil flag preserves the historical always-enabled behavior.
func RateLimitWithEnabled(limiter ratelimit.Backend, overrides *ratelimit.OverrideStore, enabled *atomic.Bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if enabled != nil && !enabled.Load() {
			next.ServeHTTP(w, r)
			return
		}
		// Health, readiness and metrics must remain probeable when traffic is
		// exhausted. User-facing API routes are the only rate-limited surface.
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		key := clientRateLimitKey(r)
		rpm, burst := limiter.GetLimits()
		scope := ""
		if overrides != nil && r.Method == http.MethodPost && (r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/embeddings") {
			// Read the body with the same limit as the data plane. The previous
			// LimitReader silently truncated larger bodies before the handler
			// could answer 413, turning a size error into a JSON parse error.
			body, err := io.ReadAll(io.LimitReader(r.Body, maxBodySize+1))
			if err == nil && len(body) > maxBodySize {
				writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large (max 8MiB)")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if err == nil {
				var meta struct {
					Model string `json:"model"`
				}
				if json.Unmarshal(body, &meta) == nil && meta.Model != "" {
					var matched bool
					rpm, burst, matched = overrides.ResolveScoped(tenant.FromContext(r.Context()), meta.Model)
					if matched {
						// Each override gets its own bucket. Otherwise a call to a
						// model with a high RPM limit would refill the shared bucket
						// and silently raise the limit of every other model.
						scope = ":model:" + meta.Model
					} else {
						rpm, burst = limiter.GetLimits()
					}
				}
			}
		}
		key += scope

		allowed, remaining, wait := limiter.AllowWithLimitsInfo(key, 1, rpm, burst)
		if rpm > 0 && burst > 0 {
			w.Header().Set("X-RateLimit-Limit", strconv.Itoa(rpm))
			w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(ceilSeconds(wait), 10))
		}
		if !allowed {
			seconds := ceilSeconds(wait)
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate limit exceeded, retry later")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// ceilSeconds converts a wait hint to whole seconds rounded up, matching the
// documented Retry-After contract.
func ceilSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	seconds := int64((d + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

// metricPath bounds the path label. Unknown paths are grouped together so a
// client cannot create an unbounded number of Prometheus time series by
// varying URL paths.
func metricPath(path string) string {
	switch path {
	case "/v1/chat/completions", "/v1/embeddings", "/v1/models",
		"/health", "/health/providers", "/livez", "/readyz", "/metrics":
		return path
	default:
		return "/other"
	}
}

// clientRateLimitKey hashes the bucket identity before it enters a long-lived
// bucket map or Redis key, so raw credentials never persist in process memory
// or external storage.
//
// The authenticated tenant is the only per-client identity. Without auth the
// gateway is in open mode, where both X-Tenant-ID and Authorization are
// attacker-controlled; keying on either would let a client mint unlimited
// buckets. Those requests are therefore keyed by peer address instead.
func clientRateLimitKey(r *http.Request) string {
	identity := tenant.FromContext(r.Context())
	if identity == "" {
		identity = remoteHost(r.RemoteAddr)
	}
	sum := sha256.Sum256([]byte(identity))
	return "client:" + hex.EncodeToString(sum[:])
}

// remoteHost strips the ephemeral port so reconnecting clients keep the same
// rate-limit bucket.
func remoteHost(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

func generateRequestID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	return "req-" + hex.EncodeToString(b)
}
