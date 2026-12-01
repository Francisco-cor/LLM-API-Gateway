package tests

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/auth"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/budget"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/config"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/idempotency"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/ledger"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/proxy"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/ratelimit"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/resilience"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/tenant"
)

type recordingSink struct {
	mu     sync.Mutex
	events []ledger.Event
}

func (s *recordingSink) WriteEvents(_ context.Context, events []ledger.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, events...)
	return nil
}

func (s *recordingSink) Ping(context.Context) error { return nil }
func (s *recordingSink) Close()                     {}

func (s *recordingSink) snapshot() []ledger.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ledger.Event(nil), s.events...)
}

// With auth disabled no request is authenticated, so a spoofed X-Tenant-ID
// must not select another tenant's budget or ledger namespace: everything is
// accounted to the anonymous shared bucket.
func TestIdentity_AuthDisabledIgnoresSpoofedTenantHeader(t *testing.T) {
	t.Run("budget and ledger", func(t *testing.T) {
		registry := proxy.NewRegistry([]provider.Provider{
			&mockProvider{name: "openai", models: []string{"gpt-4o"}, resp: provider.ChatResponse{
				ID:    "spoof",
				Model: "gpt-4o",
				Usage: provider.Usage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
			}},
		})
		manager := budget.New(1000, 0, nil)
		handler := proxy.NewHandlerWithBudget(registry, []string{"openai"}, discardLogger(), manager)
		sink := &recordingSink{}
		writer := ledger.NewWriter(sink, discardLogger(), ledger.Options{
			QueueSize:     8,
			BatchSize:     1,
			FlushInterval: 5 * time.Millisecond,
			WriteTimeout:  time.Second,
			MaxAttempts:   1,
		})
		handler.SetLedger(writer)
		t.Cleanup(func() { _ = writer.Close(context.Background()) })

		body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("X-Tenant-ID", "victim")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
		}

		if err := writer.Close(context.Background()); err != nil {
			t.Fatalf("close ledger writer: %v", err)
		}
		events := sink.snapshot()
		if len(events) != 1 {
			t.Fatalf("ledger events = %d, want 1", len(events))
		}
		if events[0].Tenant != tenant.Anonymous {
			t.Errorf("ledger tenant = %q, want %q", events[0].Tenant, tenant.Anonymous)
		}

		anonymousTokens, _, err := manager.UsageSnapshot(tenant.Anonymous)
		if err != nil {
			t.Fatalf("anonymous usage snapshot: %v", err)
		}
		if anonymousTokens != 7 {
			t.Errorf("anonymous tokens = %d, want 7", anonymousTokens)
		}
		victimTokens, _, err := manager.UsageSnapshot("victim")
		if err != nil {
			t.Fatalf("victim usage snapshot: %v", err)
		}
		if victimTokens != 0 {
			t.Errorf("victim tokens = %d, want 0", victimTokens)
		}
	})

	t.Run("embeddings budget", func(t *testing.T) {
		registry := proxy.NewRegistry([]provider.Provider{
			&mockProvider{
				name:   "openai",
				models: []string{"text-embedding-3-small"},
				embedResp: provider.EmbeddingResponse{
					Object: "list",
					Model:  "text-embedding-3-small",
					Data:   []provider.EmbeddingData{{Object: "embedding", Index: 0, Embedding: []float32{0.1}}},
					Usage:  provider.EmbeddingUsage{PromptTokens: 4, TotalTokens: 4},
				},
			},
		})
		manager := budget.New(1000, 0, nil)
		handler := proxy.NewEmbeddingsHandlerWithResilienceAndBudget(
			registry, []string{"openai"}, discardLogger(),
			nil, nil, false,
			resilience.DefaultRetryConfig(), resilience.DefaultCircuitConfig(), manager,
		)

		body := []byte(`{"model":"text-embedding-3-small","input":"hello"}`)
		req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(body))
		req.Header.Set("X-Tenant-ID", "victim")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
		}

		anonymousTokens, _, err := manager.UsageSnapshot(tenant.Anonymous)
		if err != nil {
			t.Fatalf("anonymous usage snapshot: %v", err)
		}
		if anonymousTokens != 4 {
			t.Errorf("anonymous tokens = %d, want 4", anonymousTokens)
		}
		victimTokens, _, err := manager.UsageSnapshot("victim")
		if err != nil {
			t.Fatalf("victim usage snapshot: %v", err)
		}
		if victimTokens != 0 {
			t.Errorf("victim tokens = %d, want 0", victimTokens)
		}
	})

	t.Run("idempotency namespace", func(t *testing.T) {
		registry := proxy.NewRegistry([]provider.Provider{
			&mockProvider{name: "openai", models: []string{"gpt-4o"}, resp: provider.ChatResponse{ID: "idem", Model: "gpt-4o"}},
		})
		handler := proxy.NewHandler(registry, []string{"openai"}, discardLogger())
		var calls atomic.Int64
		wrapped := idempotency.Middleware(idempotency.New(idempotency.Defaults(), nil), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			handler.ServeHTTP(w, r)
		}))
		body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
		send := func(spoofed bool, ctxTenant string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Idempotency-Key", "shared-key")
			if spoofed {
				req.Header.Set("X-Tenant-ID", "victim")
			}
			if ctxTenant != "" {
				req = req.WithContext(tenant.WithContext(req.Context(), ctxTenant))
			}
			w := httptest.NewRecorder()
			wrapped.ServeHTTP(w, req)
			return w
		}

		if first := send(true, ""); first.Code != http.StatusOK {
			t.Fatalf("first status = %d, want 200: %s", first.Code, first.Body.String())
		}
		// A request authenticated as victim must not replay the anonymous entry
		// created by the spoofed first request.
		second := send(false, "victim")
		if second.Code != http.StatusOK {
			t.Fatalf("second status = %d, want 200: %s", second.Code, second.Body.String())
		}
		if got := second.Header().Get("Idempotent-Replayed"); got != "" {
			t.Errorf("spoofed header shared the idempotency namespace (replay header %q)", got)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("handler calls = %d, want 2", got)
		}

		third := send(false, "victim")
		if got := calls.Load(); got != 2 {
			t.Fatalf("replay handler calls = %d, want 2", got)
		}
		if got := third.Header().Get("Idempotent-Replayed"); got != "true" {
			t.Errorf("victim replay header = %q, want true", got)
		}
	})
}

// In open mode Authorization is as attacker-controlled as X-Tenant-ID. A
// client rotating bearer strings from one peer must not get a bucket per key.
func TestIdentity_RateLimitKeysUnauthenticatedByPeer(t *testing.T) {
	limiter := ratelimit.New(60, 1)
	defer limiter.Close()

	var admitted atomic.Int64
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		admitted.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	handler := proxy.RateLimitWithEnabled(limiter, nil, nil, next)

	for i := 0; i < 100; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.RemoteAddr = "203.0.113.7:45678"
		req.Header.Set("Authorization", fmt.Sprintf("Bearer random-client-%d", i))
		req.Header.Set("X-Tenant-ID", fmt.Sprintf("victim-%d", i))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
	}
	if got := admitted.Load(); got != 1 {
		t.Fatalf("admitted requests = %d, want 1", got)
	}
}

// With auth enabled the authenticated key is authoritative even when the
// client tries to choose a tenant with the wire header.
func TestIdentity_AuthEnabledIgnoresSpoofedTenantHeader(t *testing.T) {
	store := auth.New([]config.APIKeyConfig{{
		Key:    "chat-key",
		Tenant: "tenant-a",
		Scopes: []string{"chat:write"},
	}})
	var contextTenant, compatTenant, headerTenant string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contextTenant = tenant.FromContext(r.Context())
		compatTenant = auth.TenantFromContext(r.Context())
		headerTenant = r.Header.Get(tenant.Header)
		w.WriteHeader(http.StatusNoContent)
	})
	enabled := &atomic.Bool{}
	enabled.Store(true)
	handler := auth.MiddlewareWithEnabled(enabled, store, inner)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer chat-key")
	req.Header.Set("X-Tenant-ID", "victim")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", w.Code, w.Body.String())
	}
	if contextTenant != "tenant-a" {
		t.Errorf("context tenant = %q, want tenant-a", contextTenant)
	}
	if compatTenant != "tenant-a" {
		t.Errorf("compat tenant = %q, want tenant-a", compatTenant)
	}
	if headerTenant != "tenant-a" {
		t.Errorf("header tenant = %q, want tenant-a", headerTenant)
	}
}

// H16: an invalid X-Request-ID is replaced before the handler, the response
// and the access log, so it cannot poison correlation or inject text into logs.
func TestIdentity_InvalidRequestIDReplacedBeforeResponseAndLog(t *testing.T) {
	pattern := regexp.MustCompile(`^[A-Za-z0-9._:-]{8,128}$`)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	handler := proxy.RequestID(proxy.Logging(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Request-ID"); !pattern.MatchString(got) {
			t.Errorf("handler saw invalid request id %q", got)
		}
		w.WriteHeader(http.StatusNoContent)
	})))

	send := func(id string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("X-Request-ID", id)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	invalid := "bad id\r\nX-Injected: yes"
	w := send(invalid)
	got := w.Header().Get("X-Request-ID")
	if got == invalid || !pattern.MatchString(got) {
		t.Fatalf("invalid request id %q was echoed as %q", invalid, got)
	}
	if strings.Contains(logs.String(), "X-Injected") {
		t.Fatalf("invalid request id reached the log: %s", logs.String())
	}
	if !strings.Contains(logs.String(), got) {
		t.Fatalf("log does not contain the generated request id %q: %s", got, logs.String())
	}

	logs.Reset()
	valid := "req-0123456789abcdef"
	w = send(valid)
	if got := w.Header().Get("X-Request-ID"); got != valid {
		t.Fatalf("valid request id = %q, want %q", got, valid)
	}
	if !strings.Contains(logs.String(), valid) {
		t.Fatalf("log does not contain the valid request id %q: %s", valid, logs.String())
	}
}
