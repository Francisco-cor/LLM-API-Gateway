package tests

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/auth"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/config"
)

func TestAuth_EnforcesEndpointScopes(t *testing.T) {
	store := auth.New([]config.APIKeyConfig{{
		Key:    "chat-key",
		Tenant: "tenant-a",
		Scopes: []string{"chat:write"},
	}})
	wrapped := auth.Middleware(store, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer chat-key")
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("models without models:read got %d, want 403", w.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer chat-key")
	w = httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("chat with chat:write got %d, want 204", w.Code)
	}
	if got := req.Header.Get("X-Tenant-ID"); got != "tenant-a" {
		t.Errorf("tenant header %q, want tenant-a", got)
	}
}

func TestAuth_ExpiredKeyRejected(t *testing.T) {
	expired := time.Now().Add(-time.Minute)
	store := auth.New([]config.APIKeyConfig{{Key: "expired", ExpiresAt: &expired}})
	if _, ok := store.Authenticate("expired"); ok {
		t.Fatal("expired key authenticated")
	}
	if auth.TenantFromContext(context.Background()) != "" {
		t.Fatal("empty context unexpectedly has tenant")
	}
}

func TestAuth_RouteNotInPolicyIsDenied(t *testing.T) {
	store := auth.New([]config.APIKeyConfig{{
		Key:    "all-scopes-key",
		Tenant: "tenant-a",
		Scopes: []string{"chat:write", "models:read", "embeddings:write", "*"},
	}})
	wrapped := auth.Middleware(store, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	// An authenticated key with "*" still cannot reach a route that auth does
	// not know about: default deny is about the route, not the key.
	req := httptest.NewRequest(http.MethodPost, "/v1/files", nil)
	req.Header.Set("Authorization", "Bearer all-scopes-key")
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("unmapped /v1 route got %d, want 403", w.Code)
	}
}

func TestAuth_KeyWithoutScopesIsDenied(t *testing.T) {
	store := auth.New([]config.APIKeyConfig{{Key: "scopeless", Tenant: "tenant-a"}})
	wrapped := auth.Middleware(store, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer scopeless")
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("key without scopes got %d, want 403", w.Code)
	}
}

func TestAuth_EnabledFlagHotReload(t *testing.T) {
	enabled := &atomic.Bool{}
	store := auth.New([]config.APIKeyConfig{{
		Key:    "reload-key",
		Tenant: "tenant-a",
		Scopes: []string{"chat:write"},
	}})
	wrapped := auth.MiddlewareWithEnabled(enabled, store, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	// Disabled: no header required.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("auth disabled got %d, want 204", w.Code)
	}

	// Enabling via the atomic flag takes effect on the next request.
	enabled.Store(true)
	w = httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("auth enabled without key got %d, want 401", w.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer reload-key")
	w = httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("auth enabled with valid key got %d, want 204", w.Code)
	}
}

func TestAuth_KeyReloadTakesEffectImmediately(t *testing.T) {
	enabled := &atomic.Bool{}
	enabled.Store(true)
	store := auth.New([]config.APIKeyConfig{{Key: "old-key", Tenant: "a", Scopes: []string{"chat:write"}}})
	wrapped := auth.MiddlewareWithEnabled(enabled, store, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	do := func(key string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		wrapped.ServeHTTP(w, req)
		return w.Code
	}
	if got := do("old-key"); got != http.StatusNoContent {
		t.Fatalf("old key before reload got %d", got)
	}

	store.ReloadWithPepper([]config.APIKeyConfig{{Key: "new-key", Tenant: "a", Scopes: []string{"chat:write"}}}, "pepper")
	if got := do("old-key"); got != http.StatusUnauthorized {
		t.Fatalf("rotated-out key got %d, want 401", got)
	}
	if got := do("new-key"); got != http.StatusNoContent {
		t.Fatalf("rotated-in key got %d, want 204", got)
	}
}

func TestAuth_FailedAttemptsAreRateLimitedPerIP(t *testing.T) {
	store := auth.New([]config.APIKeyConfig{{Key: "valid-key", Tenant: "a", Scopes: []string{"chat:write"}}})
	wrapped := auth.MiddlewareWithOptions(store, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), auth.Options{FailureLimit: 2, FailureWindow: time.Minute})

	do := func(remoteAddr, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.RemoteAddr = remoteAddr
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		wrapped.ServeHTTP(w, req)
		return w
	}

	// Two failures fill the bucket for this IP; the attempt that crosses the
	// threshold is the first one answered with 429.
	if got := do("203.0.113.9:1111", "bad"); got.Code != http.StatusUnauthorized {
		t.Fatalf("first failure got %d, want 401", got.Code)
	}
	blocked := do("203.0.113.9:1112", "bad")
	if blocked.Code != http.StatusTooManyRequests {
		t.Fatalf("threshold failure got %d, want 429", blocked.Code)
	}
	if blocked.Header().Get("Retry-After") == "" {
		t.Fatal("429 response is missing Retry-After")
	}
	// A valid key is never throttled by other clients' failures, even when the
	// IP bucket is exhausted: it proves the credential and clears the bucket.
	valid := do("203.0.113.9:1113", "valid-key")
	if valid.Code != http.StatusNoContent {
		t.Fatalf("valid key on a blocked IP got %d, want 204", valid.Code)
	}
	if valid.Header().Get("Retry-After") != "" {
		t.Fatal("accepted valid key must not carry Retry-After")
	}
	// Other clients are unaffected.
	if got := do("198.51.100.7:2222", "valid-key"); got.Code != http.StatusNoContent {
		t.Fatalf("different IP got %d, want 204", got.Code)
	}
	// A successful authentication resets the counter for its IP.
	if got := do("203.0.113.9:1114", "bad"); got.Code != http.StatusUnauthorized {
		t.Fatalf("new failure after reset got %d, want 401", got.Code)
	}
	if got := do("198.51.100.7:2223", "bad"); got.Code != http.StatusUnauthorized {
		t.Fatalf("new failure got %d, want 401", got.Code)
	}
	if got := do("198.51.100.7:2224", "valid-key"); got.Code != http.StatusNoContent {
		t.Fatalf("successful auth after reset got %d, want 204", got.Code)
	}
}

// TestAuth_TrustedProxyKeepsClientBucketsSeparate reproduces the ingress
// topology from the audit: many clients share one socket peer, so the throttle
// must key on the forwarded client, not the proxy address.
func TestAuth_TrustedProxyKeepsClientBucketsSeparate(t *testing.T) {
	store := auth.New([]config.APIKeyConfig{{Key: "valid-key", Tenant: "a", Scopes: []string{"chat:write"}}})
	trusted := &config.TrustedProxySet{}
	if err := trusted.Set([]string{"10.0.0.10/32"}); err != nil {
		t.Fatalf("parse trusted proxies: %v", err)
	}
	wrapped := auth.MiddlewareWithOptions(store, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), auth.Options{FailureLimit: 2, FailureWindow: time.Minute, TrustedProxies: trusted})

	do := func(remoteAddr, xff, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.RemoteAddr = remoteAddr
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		wrapped.ServeHTTP(w, req)
		return w
	}

	// Client A spends its bucket through the trusted proxy.
	if got := do("10.0.0.10:5555", "203.0.113.10", ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("client A first failure got %d, want 401", got.Code)
	}
	if got := do("10.0.0.10:5556", "203.0.113.10", "bad"); got.Code != http.StatusTooManyRequests {
		t.Fatalf("client A threshold failure got %d, want 429", got.Code)
	}
	// A valid key from client A is accepted even though A's bucket is blocked.
	if got := do("10.0.0.10:5557", "203.0.113.10", "valid-key"); got.Code != http.StatusNoContent {
		t.Fatalf("valid key from blocked client A got %d, want 204", got.Code)
	}
	// Client B shares the proxy but not the bucket, so it must still work.
	if got := do("10.0.0.10:5558", "203.0.113.11", "valid-key"); got.Code != http.StatusNoContent {
		t.Fatalf("client B got %d, want 204 (proxy-wide lockout)", got.Code)
	}
	// A pre-existing client-supplied hop must not hide the real client either:
	// the right-most untrusted hop is the one the proxy appended.
	if got := do("10.0.0.10:5559", "198.51.100.99, 203.0.113.12", "valid-key"); got.Code != http.StatusNoContent {
		t.Fatalf("client C through a preserved spoofed prefix got %d, want 204", got.Code)
	}
}

// TestAuth_ValidKeyNotThrottledByAnotherClientBehindProxy is the regression
// test for the ingress topology: 20 failures from client A (one XFF) must not
// block client B's valid key (another XFF) behind the same proxy peer, and a
// valid key from A itself must not be throttled either.
func TestAuth_ValidKeyNotThrottledByAnotherClientBehindProxy(t *testing.T) {
	store := auth.New([]config.APIKeyConfig{{Key: "valid-key", Tenant: "a", Scopes: []string{"chat:write"}}})
	trusted := &config.TrustedProxySet{}
	if err := trusted.Set([]string{"10.0.0.0/8"}); err != nil {
		t.Fatalf("parse trusted proxies: %v", err)
	}
	wrapped := auth.MiddlewareWithOptions(store, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), auth.Options{FailureLimit: 20, FailureWindow: time.Minute, TrustedProxies: trusted})

	do := func(xff, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.RemoteAddr = "10.0.0.5:4000"
		req.Header.Set("X-Forwarded-For", xff)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		wrapped.ServeHTTP(w, req)
		return w
	}

	for i := 0; i < 20; i++ {
		want := http.StatusUnauthorized
		if i == 19 {
			want = http.StatusTooManyRequests
		}
		if got := do("198.51.100.10", "bad"); got.Code != want {
			t.Fatalf("client A attempt %d got %d, want %d", i, got.Code, want)
		}
	}
	// The anti-brute-force purpose survives: A still gets 429 on bad keys.
	if got := do("198.51.100.10", "still-bad"); got.Code != http.StatusTooManyRequests {
		t.Fatalf("blocked client A got %d, want 429", got.Code)
	}
	// B's valid key is unaffected by A's exhausted bucket.
	if got := do("198.51.100.11", "valid-key"); got.Code != http.StatusNoContent {
		t.Fatalf("client B valid key got %d, want 204", got.Code)
	}
	// A valid credential always wins over the throttle, even for client A.
	if got := do("198.51.100.10", "valid-key"); got.Code != http.StatusNoContent {
		t.Fatalf("client A valid key got %d, want 204", got.Code)
	}
	// The valid key reset A's bucket: the next bad key is a plain 401.
	if got := do("198.51.100.10", "bad-again"); got.Code != http.StatusUnauthorized {
		t.Fatalf("failure after a valid key got %d, want 401", got.Code)
	}
}

// TestAuth_UntrustedPeerForwardedForIgnored guards against bucket evasion by
// clients that connect directly and set X-Forwarded-For themselves.
func TestAuth_UntrustedPeerForwardedForIgnored(t *testing.T) {
	store := auth.New([]config.APIKeyConfig{{Key: "valid-key", Tenant: "a", Scopes: []string{"chat:write"}}})
	trusted := &config.TrustedProxySet{}
	if err := trusted.Set([]string{"10.0.0.10/32"}); err != nil {
		t.Fatalf("parse trusted proxies: %v", err)
	}
	wrapped := auth.MiddlewareWithOptions(store, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), auth.Options{FailureLimit: 2, FailureWindow: time.Minute, TrustedProxies: trusted})

	do := func(xff, key string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.RemoteAddr = "198.51.100.7:1234"
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		wrapped.ServeHTTP(w, req)
		return w.Code
	}

	if got := do("203.0.113.1", "bad"); got != http.StatusUnauthorized {
		t.Fatalf("first failure got %d, want 401", got)
	}
	if got := do("203.0.113.2", "bad"); got != http.StatusTooManyRequests {
		t.Fatalf("threshold failure got %d, want 429", got)
	}
	// Rotating the spoofed header must not create a fresh bucket for the same
	// socket peer: every further bad key is throttled.
	if got := do("203.0.113.3", "bad"); got != http.StatusTooManyRequests {
		t.Fatalf("spoofed XFF bypassed the limiter: got %d, want 429", got)
	}
}

// TestAuth_ForwardedForIgnoredWithoutTrustedProxies covers the default
// deployment: trusted_proxies is empty, so X-Forwarded-For is never believed
// and cannot be used to evade or poison the per-IP throttle.
func TestAuth_ForwardedForIgnoredWithoutTrustedProxies(t *testing.T) {
	store := auth.New([]config.APIKeyConfig{{Key: "valid-key", Tenant: "a", Scopes: []string{"chat:write"}}})
	wrapped := auth.MiddlewareWithOptions(store, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), auth.Options{FailureLimit: 2, FailureWindow: time.Minute})

	do := func(xff, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.RemoteAddr = "198.51.100.7:1234"
		req.Header.Set("X-Forwarded-For", xff)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		wrapped.ServeHTTP(w, req)
		return w
	}

	if got := do("203.0.113.1", "bad"); got.Code != http.StatusUnauthorized {
		t.Fatalf("first failure got %d, want 401", got.Code)
	}
	if got := do("203.0.113.2", "bad"); got.Code != http.StatusTooManyRequests {
		t.Fatalf("threshold failure got %d, want 429", got.Code)
	}
	// A new spoofed client IP must not open a fresh bucket.
	if got := do("203.0.113.3", "bad"); got.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed XFF bypassed the limiter: got %d, want 429", got.Code)
	}
	// The valid key still passes; spoofing is irrelevant to a real credential.
	if got := do("203.0.113.4", "valid-key"); got.Code != http.StatusNoContent {
		t.Fatalf("valid key with spoofed XFF got %d, want 204", got.Code)
	}
}

// TestAuth_PepperRotationIsAtomic alternates the pepper while readers
// authenticate. Pepper and key table are published as one snapshot, so a
// valid key must never be rejected mid-rotation.
func TestAuth_PepperRotationIsAtomic(t *testing.T) {
	keys := []config.APIKeyConfig{{Key: "rotating-valid-key", Tenant: "a", Scopes: []string{"chat:write"}}}
	store := auth.NewWithPepper(keys, "pepper-a")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			pepper := "pepper-a"
			if i%2 == 1 {
				pepper = "pepper-b"
			}
			store.ReloadWithPepper(keys, pepper)
			select {
			case <-stop:
				return
			default:
			}
		}
	}()

	for i := 0; i < 20000; i++ {
		if _, ok := store.Authenticate("rotating-valid-key"); !ok {
			close(stop)
			wg.Wait()
			t.Fatalf("valid key rejected during pepper rotation at iteration %d", i)
		}
	}
	close(stop)
	wg.Wait()
}
