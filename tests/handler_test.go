package tests

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/budget"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/cache"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/capability"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/ledger"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/pricing"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/proxy"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/ratelimit"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/resilience"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/tenant"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestHandler_BudgetReservationBlocksConcurrentQuotaOverrun(t *testing.T) {
	providerResp := provider.ChatResponse{
		ID:    "budgeted",
		Model: "gpt-4o",
		Usage: provider.Usage{PromptTokens: 1, TotalTokens: 1},
	}
	registry := proxy.NewRegistry([]provider.Provider{
		&mockProvider{name: "openai", models: []string{"gpt-4o"}, resp: providerResp},
	})
	manager := budget.New(2, 0, nil)
	handler := proxy.NewHandlerWithBudget(registry, []string{"openai"}, discardLogger(), manager)

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		req = req.WithContext(tenant.WithContext(req.Context(), "tenant-a"))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("request %d got %d, want 200: %s", i+1, w.Code, w.Body.String())
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	req = req.WithContext(tenant.WithContext(req.Context(), "tenant-a"))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("third request got %d, want 429: %s", w.Code, w.Body.String())
	}
}

// A large prompt must pass token-aware limiting when the token bucket is sized
// in tokens, not in request burst units.
func TestHandler_TokenAwareAllowsLargePrompt(t *testing.T) {
	registry := proxy.NewRegistry([]provider.Provider{
		&mockProvider{name: "openai", models: []string{"gpt-4o"}, resp: provider.ChatResponse{ID: "x", Model: "gpt-4o"}},
	})
	limiter := ratelimit.New(60, 10)
	defer limiter.Close()
	handler := proxy.NewHandlerWithRateLimit(registry, []string{"openai"}, discardLogger(), limiter, nil, nil, true)
	handler.SetTokenLimits(60000, 10000)

	prompt := strings.Repeat("a", 2000) // ~500 tokens, far above request burst 10
	body, _ := json.Marshal(map[string]any{
		"model":    "gpt-4o",
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	})
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("request %d got %d, want 200: %s", i+1, w.Code, w.Body.String())
		}
	}
}

func TestHandler_ChatCompletions(t *testing.T) {
	successResp := provider.ChatResponse{
		ID:    "test-id",
		Model: "gpt-4o",
		Choices: []provider.Choice{{
			Index:        0,
			Message:      provider.ChatMessage{Role: "assistant", Content: "Hello!"},
			FinishReason: "stop",
		}},
	}

	cases := []struct {
		name       string
		method     string
		body       map[string]any
		wantStatus int
	}{
		{
			name:   "valid request succeeds",
			method: http.MethodPost,
			body: map[string]any{
				"model":    "gpt-4o",
				"messages": []map[string]string{{"role": "user", "content": "hi"}},
			},
			wantStatus: http.StatusOK,
		},
		{
			name:   "missing model returns 400",
			method: http.MethodPost,
			body: map[string]any{
				"messages": []map[string]string{{"role": "user", "content": "hi"}},
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:   "empty messages returns 400",
			method: http.MethodPost,
			body: map[string]any{
				"model":    "gpt-4o",
				"messages": []map[string]string{},
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:   "unknown model returns 404",
			method: http.MethodPost,
			body: map[string]any{
				"model":    "llama-3-70b",
				"messages": []map[string]string{{"role": "user", "content": "hi"}},
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name:   "stream true is now handled (not rejected as 400)",
			method: http.MethodPost,
			body: map[string]any{
				"model":    "gpt-4o",
				"messages": []map[string]string{{"role": "user", "content": "hi"}},
				"stream":   true,
			},
			wantStatus: http.StatusOK,
		},
	}

	registry := proxy.NewRegistry([]provider.Provider{
		&mockProvider{name: "openai", models: []string{"gpt-4o"}, resp: successResp},
	})
	handler := proxy.NewHandler(registry, []string{"openai"}, discardLogger())

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bodyBytes, _ := json.Marshal(tc.body)
			req := httptest.NewRequest(tc.method, "/v1/chat/completions", bytes.NewReader(bodyBytes))
			w := httptest.NewRecorder()

			handler.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Errorf("got status %d, want %d (body: %s)", w.Code, tc.wantStatus, w.Body.String())
			}
		})
	}
}

func TestHandler_FallbackOnRetryableError(t *testing.T) {
	primary := &mockProvider{
		name:   "openai",
		models: []string{"gpt-4o"},
		err: &provider.ProviderError{
			ProviderName: "openai",
			StatusCode:   http.StatusTooManyRequests,
			Message:      "rate limited",
			Retryable:    true,
		},
	}
	fallback := &mockProvider{
		name:   "anthropic",
		models: []string{"claude-sonnet-4-6"},
		resp: provider.ChatResponse{
			ID:    "fallback-id",
			Model: "gpt-4o",
			Choices: []provider.Choice{{
				Message:      provider.ChatMessage{Role: "assistant", Content: "from fallback"},
				FinishReason: "stop",
			}},
		},
	}

	registry := proxy.NewRegistry([]provider.Provider{primary, fallback})
	handler := proxy.NewHandler(registry, []string{"openai", "anthropic"}, discardLogger())

	body, _ := json.Marshal(map[string]any{
		"model":    "gpt-4o",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200 (body: %s)", w.Code, w.Body.String())
	}

	var resp provider.ChatResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ID != "fallback-id" {
		t.Errorf("got response from %q, want fallback response", resp.ID)
	}
	// with retry (3 attempts) primary is retried before fallback
	if primary.callCount != 3 {
		t.Errorf("primary called %d times, want 3 (retry: 3 attempts)", primary.callCount)
	}
	if fallback.callCount != 1 {
		t.Errorf("fallback called %d times, want 1", fallback.callCount)
	}
}

// A fallback that cannot represent an OpenAI sampling hint is a fallback
// problem. The primary's 503 must survive instead of being reported as a 400
// unsupported_parameter, which tells the client its request is invalid.
func TestHandler_FallbackTranslateErrorDoesNotMaskPrimaryOutage(t *testing.T) {
	primary := &mockProvider{
		name:   "openai",
		models: []string{"gpt-4o"},
		err: &provider.ProviderError{
			ProviderName: "openai",
			StatusCode:   http.StatusServiceUnavailable,
			Message:      "upstream overloaded",
			Retryable:    true,
		},
	}
	// The Anthropic adapter rejects these hints in ToAnthropicStrict before
	// any network call, so the URL never matters.
	fallback := provider.NewAnthropic("test-key", "http://127.0.0.1:1", time.Second, []string{"claude-sonnet-4-6"})
	registry := proxy.NewRegistryWithAliases(
		[]provider.Provider{primary, fallback},
		map[string][]string{"gpt-4o": {"claude-sonnet-4-6"}},
	)
	handler := proxy.NewHandlerWithResilience(registry, []string{"openai", "anthropic"}, discardLogger(),
		resilience.RetryConfig{MaxAttempts: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
		resilience.DefaultCircuitConfig(),
		struct {
			Enabled bool
			Delay   time.Duration
			Timeout time.Duration
		}{})

	cases := map[string]string{
		"seed":             `"seed":7`,
		"presence_penalty": `"presence_penalty":0.5`,
		"logprobs":         `"logprobs":true`,
		"n":                `"n":2`,
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],` + extra + `}`
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503 (primary outage), body: %s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"code":"provider_unavailable"`) {
				t.Fatalf("error code missing provider_unavailable: %s", w.Body.String())
			}
		})
	}
}

func TestHandler_NonRetryableErrorSkipsFallback(t *testing.T) {
	primary := &mockProvider{
		name:   "openai",
		models: []string{"gpt-4o"},
		err: &provider.ProviderError{
			ProviderName: "openai",
			StatusCode:   http.StatusBadRequest,
			Message:      "invalid request",
			Retryable:    false,
		},
	}
	fallback := &mockProvider{name: "anthropic", models: []string{"claude-sonnet-4-6"}}

	registry := proxy.NewRegistry([]provider.Provider{primary, fallback})
	handler := proxy.NewHandler(registry, []string{"openai", "anthropic"}, discardLogger())

	body, _ := json.Marshal(map[string]any{
		"model":    "gpt-4o",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	// A provider 400 is the caller's fault, not a gateway failure: it must
	// surface as 400 instead of being flattened into 502.
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got status %d, want 400", w.Code)
	}
	if fallback.callCount != 0 {
		t.Errorf("fallback called %d times, want 0 for non-retryable error", fallback.callCount)
	}
}

// streamChunk builds one SSE chunk for tests that need a custom stream.
func streamChunk(id string, finish *string, usage *provider.Usage) provider.StreamChunk {
	return provider.StreamChunk{
		ID:      id,
		Object:  "chat.completion.chunk",
		Model:   "gpt-4o",
		Choices: []provider.StreamChoice{{Index: 0, Delta: provider.ChatMessage{Role: "assistant", Content: "partial"}, FinishReason: finish}},
		Usage:   usage,
	}
}

// A stream that closes without finish_reason or usage is a truncation. The
// gateway must say so and must not send [DONE], which would look successful.
func TestHandler_StreamTruncatedEmitsErrorWithoutDONE(t *testing.T) {
	ch := make(chan provider.StreamChunk, 1)
	ch <- streamChunk("chatcmpl-trunc", nil, nil)
	close(ch)
	errCh := make(chan error)
	close(errCh)

	p := &mockProvider{name: "openai", models: []string{"gpt-4o"}, streamCh: ch, streamErr: errCh}
	handler := proxy.NewHandler(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger())

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("headers were already sent, got %d: %s", w.Code, w.Body.String())
	}
	got := w.Body.String()
	if strings.Contains(got, "data: [DONE]") {
		t.Fatalf("truncated stream must not send [DONE]: %s", got)
	}
	if !strings.Contains(got, "event: error") || !strings.Contains(got, "stream_truncated") {
		t.Fatalf("truncated stream missing error event: %s", got)
	}
}

// A provider error after the first chunk must close the stream with an error
// event and no [DONE].
func TestHandler_StreamMidStreamErrorNoDONE(t *testing.T) {
	ch := make(chan provider.StreamChunk, 1)
	ch <- streamChunk("chatcmpl-mid", nil, nil)
	close(ch)
	errCh := make(chan error)
	go func() {
		// Deliver the error after the first chunk has been handed over, so the
		// failure is genuinely mid-stream.
		time.Sleep(50 * time.Millisecond)
		errCh <- &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusInternalServerError, Message: "upstream exploded", Retryable: true}
		close(errCh)
	}()

	p := &mockProvider{name: "openai", models: []string{"gpt-4o"}, streamCh: ch, streamErr: errCh}
	handler := proxy.NewHandler(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger())

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	got := w.Body.String()
	if strings.Contains(got, "data: [DONE]") {
		t.Fatalf("mid-stream error must not send [DONE]: %s", got)
	}
	if !strings.Contains(got, "event: error") || !strings.Contains(got, "upstream exploded") {
		t.Fatalf("mid-stream error event missing: %s", got)
	}
}

// The reservation must be settled with provider-reported usage, not with the
// prompt-based estimate reserved before the call.
func TestHandler_StreamBudgetCommitsRealUsage(t *testing.T) {
	finish := "stop"
	usage := provider.Usage{PromptTokens: 12, CompletionTokens: 8, TotalTokens: 20}
	ch := make(chan provider.StreamChunk, 1)
	ch <- streamChunk("chatcmpl-usage", &finish, &usage)
	close(ch)
	errCh := make(chan error)
	close(errCh)

	p := &mockProvider{name: "openai", models: []string{"gpt-4o"}, streamCh: ch, streamErr: errCh}
	manager := budget.New(25, 0, nil)
	handler := proxy.NewHandlerWithBudget(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger(), manager)

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	req = req.WithContext(tenant.WithContext(req.Context(), "tenant-stream"))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "data: [DONE]") {
		t.Fatalf("terminal stream missing [DONE]: %s", w.Body.String())
	}

	// 20 tokens were reported, so 10 more cannot fit in a 25-token budget. An
	// estimate of a 2-character prompt would have left plenty of room.
	if _, err := manager.Reserve("tenant-stream", 10, 0); err == nil {
		t.Fatal("budget did not record the stream's real usage: 10 extra tokens were accepted")
	}
	if _, err := manager.Reserve("tenant-stream", 5, 0); err != nil {
		t.Fatalf("budget overcharged: 5 tokens within the limit were rejected: %v", err)
	}
}

// The fallback answers with a different model than the caller requested. Cost
// and ledger settlement must use the effective model: pricing the requested
// alias against the fallback provider is unknown and silently bills the flat
// fallback rate.
func TestHandler_CostsEffectiveFallbackModel(t *testing.T) {
	primary := &mockProvider{
		name:   "openai",
		models: []string{"gpt-4o"},
		err:    &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusInternalServerError, Message: "down", Retryable: true},
	}
	fallback := &mockProvider{
		name:   "anthropic",
		models: []string{"claude-sonnet-4-6"},
		resp: provider.ChatResponse{
			ID:    "fallback-priced",
			Model: "claude-sonnet-4-6",
			Usage: provider.Usage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
		},
	}
	catalog, err := pricing.NewCatalog([]pricing.Rule{{
		Provider:                  "anthropic",
		Model:                     "claude-sonnet-4-6",
		InputPerMillionTokensUSD:  3,
		OutputPerMillionTokensUSD: 15,
	}}, 0, pricing.DefaultCurrency, "", pricing.UnknownUseFallback)
	if err != nil {
		t.Fatalf("build catalog: %v", err)
	}
	manager := budget.NewWithPricing(1_000_000, 100, 0, nil, catalog)
	registry := proxy.NewRegistryWithAliases(
		[]provider.Provider{primary, fallback},
		map[string][]string{"gpt-4o": {"claude-sonnet-4-6"}},
	)
	handler := proxy.NewHandlerWithBudget(registry, []string{"openai", "anthropic"}, discardLogger(), manager)
	sink := &recordingSink{}
	writer := ledger.NewWriter(sink, discardLogger(), ledger.Options{
		QueueSize:     8,
		BatchSize:     1,
		FlushInterval: 5 * time.Millisecond,
		WriteTimeout:  time.Second,
		MaxAttempts:   1,
	})
	handler.SetLedger(writer)

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Gateway-Provider"); got != "anthropic" {
		t.Fatalf("provider header = %q, want anthropic", got)
	}
	if err := writer.Close(context.Background()); err != nil {
		t.Fatalf("close ledger writer: %v", err)
	}

	events := sink.snapshot()
	if len(events) != 1 {
		t.Fatalf("ledger events = %d, want 1", len(events))
	}
	event := events[0]
	if event.Provider != "anthropic" || event.Model != "claude-sonnet-4-6" {
		t.Fatalf("ledger provider/model = %q/%q, want anthropic/claude-sonnet-4-6", event.Provider, event.Model)
	}
	// 1000 input * 3/1M + 500 output * 15/1M. The requested gpt-4o alias has no
	// price in this catalog, and the flat fallback rate is zero, so a mismatch
	// here means the handler billed the requested model instead.
	const wantUSD = 1000*3.0/1_000_000 + 500*15.0/1_000_000
	if diff := event.CostUSD - wantUSD; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("ledger cost = %v, want %v", event.CostUSD, wantUSD)
	}
}

// A provider 4xx says nothing about provider health; it must not open the
// circuit and starve the provider for later, valid requests.
func TestHandler_ClientErrorsDoNotOpenCircuit(t *testing.T) {
	p := &mockProvider{
		name:   "openai",
		models: []string{"gpt-4o"},
		err:    &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusBadRequest, Message: "bad request", Retryable: false},
	}
	handler := proxy.NewHandler(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger())

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	for i := 0; i < 8; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("request %d got %d, want 400", i+1, w.Code)
		}
	}

	p.err = nil
	p.resp = provider.ChatResponse{ID: "recovered", Model: "gpt-4o"}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("provider was skipped after client errors: got %d body %s", w.Code, w.Body.String())
	}
}

// ttlRecordingCache records the TTLs the handler asks for.
type ttlRecordingCache struct {
	*cache.Memory
	mu   sync.Mutex
	ttls []time.Duration
}

func (c *ttlRecordingCache) Set(key string, value []byte, ttl time.Duration) {
	c.mu.Lock()
	c.ttls = append(c.ttls, ttl)
	c.mu.Unlock()
	c.Memory.Set(key, value, ttl)
}

func (c *ttlRecordingCache) lastTTL() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.ttls) == 0 {
		return 0
	}
	return c.ttls[len(c.ttls)-1]
}

// X-Cache-TTL is client input; the configured maximum must cap it.
func TestHandler_CacheTTLHeaderIsClamped(t *testing.T) {
	c := &ttlRecordingCache{Memory: cache.NewMemory(10)}
	p := &mockProvider{name: "openai", models: []string{"gpt-4o"}, resp: provider.ChatResponse{ID: "cached", Model: "gpt-4o"}}
	handler := proxy.NewHandlerWithCache(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger(),
		resilience.DefaultRetryConfig(), resilience.DefaultCircuitConfig(),
		struct {
			Enabled bool
			Delay   time.Duration
			Timeout time.Duration
		}{}, nil, nil, nil, false, c, time.Minute)
	handler.SetCacheMaxTTL(2 * time.Minute)

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"ttl"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("X-Cache-TTL", "720h")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	if got := c.lastTTL(); got != 2*time.Minute {
		t.Fatalf("stored TTL = %v, want clamp to 2m", got)
	}
}

// Concurrent identical misses must run the provider once.
func TestHandler_SingleflightCoalescesMisses(t *testing.T) {
	c := cache.NewMemory(10)
	p := &mockProvider{
		name:      "openai",
		models:    []string{"gpt-4o"},
		sendDelay: 100 * time.Millisecond,
		resp:      provider.ChatResponse{ID: "once", Model: "gpt-4o"},
	}
	handler := proxy.NewHandlerWithCache(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger(),
		resilience.DefaultRetryConfig(), resilience.DefaultCircuitConfig(),
		struct {
			Enabled bool
			Delay   time.Duration
			Timeout time.Duration
		}{}, nil, nil, nil, false, c, time.Minute)

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"same"}]}`)
	var wg sync.WaitGroup
	responses := make([]*httptest.ResponseRecorder, 2)
	for i := range responses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			responses[i] = w
		}(i)
	}
	wg.Wait()

	if p.callCount != 1 {
		t.Fatalf("provider called %d times, want 1 (single-flight)", p.callCount)
	}
	for i, w := range responses {
		if w.Code != http.StatusOK {
			t.Fatalf("response %d got %d: %s", i, w.Code, w.Body.String())
		}
	}
	hits, coalesced := 0, 0
	for _, w := range responses {
		switch w.Header().Get("X-Cache") {
		case "HIT":
			hits++
		case "COALESCED":
			coalesced++
		}
	}
	if hits != 0 || coalesced != 1 {
		t.Fatalf("want 0 HIT and 1 COALESCED for a shared miss, got hits=%d coalesced=%d", hits, coalesced)
	}
}

// Hedged candidate selection must not retry the same providers in the fallback
// loop after the race.
func TestHandler_HedgeDoesNotRetryAttemptedProviders(t *testing.T) {
	primary := &countingProvider{
		name:   "openai",
		models: []string{"gpt-4o"},
		err:    &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusInternalServerError, Message: "down", Retryable: true},
	}
	// The hedge loser is slow and fails; the winner answers immediately.
	loser := &countingProvider{
		name:   "anthropic",
		models: []string{"claude-sonnet-4-6"},
		delay:  150 * time.Millisecond,
		err:    &provider.ProviderError{ProviderName: "anthropic", StatusCode: http.StatusInternalServerError, Message: "down", Retryable: true},
	}
	winner := &countingProvider{name: "gemini", models: []string{"gemini-pro"}, resp: provider.ChatResponse{ID: "winner", Model: "gemini-pro"}}

	handler := proxy.NewHandlerWithResilience(proxy.NewRegistry([]provider.Provider{primary, loser, winner}),
		[]string{"openai", "anthropic", "gemini"}, discardLogger(),
		resilience.RetryConfig{MaxAttempts: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
		resilience.DefaultCircuitConfig(),
		struct {
			Enabled bool
			Delay   time.Duration
			Timeout time.Duration
		}{Enabled: true, Delay: 5 * time.Millisecond})

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Gateway-Provider") != "gemini" {
		t.Fatalf("provider header %q, want gemini", w.Header().Get("X-Gateway-Provider"))
	}
	if primary.calls.Load() != 1 || loser.calls.Load() != 1 || winner.calls.Load() != 1 {
		t.Fatalf("providers called more than once (primary=%d loser=%d winner=%d): hedge loser was retried by fallback",
			primary.calls.Load(), loser.calls.Load(), winner.calls.Load())
	}
}

// The hedged race has its own request-scale budget. Deriving it from the retry
// backoff (the old max_delay*2+5s) abandoned completions that were still
// running normally and turned them into a 504.
func TestHandler_HedgeTimeoutBudget(t *testing.T) {
	const providerDelay = 6 * time.Second
	primary := &countingProvider{
		name:   "openai",
		models: []string{"gpt-4o"},
		err:    &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusInternalServerError, Message: "down", Retryable: true},
	}
	slow := func(name, model string) *countingProvider {
		return &countingProvider{
			name:   name,
			models: []string{model},
			delay:  providerDelay,
			resp:   provider.ChatResponse{ID: name + "-slow", Model: model},
		}
	}
	anthropic := slow("anthropic", "claude-sonnet-4-6")
	gemini := slow("gemini", "gemini-pro")
	registry := proxy.NewRegistryWithAliases(
		[]provider.Provider{primary, anthropic, gemini},
		map[string][]string{"gpt-4o": {"claude-sonnet-4-6", "gemini-pro"}},
	)
	newHandler := func(timeout time.Duration) *proxy.Handler {
		return proxy.NewHandlerWithResilience(registry, []string{"openai", "anthropic", "gemini"}, discardLogger(),
			resilience.RetryConfig{MaxAttempts: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
			resilience.DefaultCircuitConfig(),
			struct {
				Enabled bool
				Delay   time.Duration
				Timeout time.Duration
			}{Enabled: true, Delay: time.Millisecond, Timeout: timeout})
	}
	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)

	t.Run("budget below provider latency", func(t *testing.T) {
		handler := newHandler(time.Second)
		start := time.Now()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)))
		if w.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504: %s", w.Code, w.Body.String())
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("hedge timeout took %v, want about 1s", elapsed)
		}
	})

	t.Run("budget above provider latency", func(t *testing.T) {
		handler := newHandler(20 * time.Second)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
		}
		if got := w.Header().Get("X-Gateway-Provider"); got != "anthropic" && got != "gemini" {
			t.Fatalf("provider = %q, want a hedged fallback", got)
		}
	})
}

// getCountingCache exposes how many exact-cache lookups a request made. The
// second lookup marks entry into the single-flight path; waiters that join a
// running flight never run one of their own.
type getCountingCache struct {
	*cache.Memory
	gets atomic.Int32
}

func (c *getCountingCache) Get(key string) ([]byte, bool) {
	c.gets.Add(1)
	return c.Memory.Get(key)
}

// blockingSendProvider holds Send until released and honours its context, so a
// canceled leader propagates cancellation if the shared flight uses the
// leader's context.
type blockingSendProvider struct {
	name    string
	models  []string
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (p *blockingSendProvider) Name() string                      { return p.name }
func (p *blockingSendProvider) Models() []string                  { return p.models }
func (p *blockingSendProvider) HealthCheck(context.Context) error { return nil }

func (p *blockingSendProvider) Send(ctx context.Context, _ provider.ChatRequest) (provider.ChatResponse, error) {
	p.calls.Add(1)
	select {
	case p.started <- struct{}{}:
	default:
	}
	select {
	case <-p.release:
		return provider.ChatResponse{ID: "shared-flight", Model: "gpt-4o"}, nil
	case <-ctx.Done():
		return provider.ChatResponse{}, ctx.Err()
	}
}

func (p *blockingSendProvider) SendStream(context.Context, provider.ChatRequest) (<-chan provider.StreamChunk, <-chan error) {
	ch := make(chan provider.StreamChunk)
	errCh := make(chan error)
	close(ch)
	close(errCh)
	return ch, errCh
}

// A leader that disconnects must not cancel the provider call every coalesced
// follower is waiting on. The flight runs under a context detached from the
// leader and bounded by its own budget.
func TestHandler_SingleflightSurvivesLeaderCancel(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	c := &getCountingCache{Memory: cache.NewMemory(10)}
	p := &blockingSendProvider{
		name:    "openai",
		models:  []string{"gpt-4o"},
		started: make(chan struct{}, 1),
		release: release,
	}
	handler := proxy.NewHandlerWithCache(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger(),
		resilience.DefaultRetryConfig(), resilience.DefaultCircuitConfig(),
		struct {
			Enabled bool
			Delay   time.Duration
			Timeout time.Duration
		}{}, nil, nil, nil, false, c, time.Minute)

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"same"}]}`)
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderW := httptest.NewRecorder()
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		handler.ServeHTTP(leaderW, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)).WithContext(leaderCtx))
	}()

	select {
	case <-p.started:
	case <-time.After(2 * time.Second):
		t.Fatal("provider call never started")
	}

	followerW := httptest.NewRecorder()
	followerDone := make(chan struct{})
	go func() {
		defer close(followerDone)
		handler.ServeHTTP(followerW, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)))
	}()

	// Leader: outer lookup + in-flight lookup. The follower's outer lookup is
	// the third, after which it blocks joining the shared flight.
	deadline := time.Now().Add(2 * time.Second)
	for c.gets.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := c.gets.Load(); got < 3 {
		t.Fatalf("follower never reached the flight (%d cache lookups)", got)
	}
	// The follower joins the group right after its outer lookup. Give it time
	// to block inside the flight; cancelling before that would let it become a
	// new leader instead of a waiter, and the test would pass either way.
	time.Sleep(50 * time.Millisecond)

	cancelLeader()
	// Let the cancellation reach the shared call before releasing the provider;
	// the old code returned context.Canceled here and failed every waiter.
	time.Sleep(20 * time.Millisecond)
	unblock()
	<-followerDone
	<-leaderDone

	if followerW.Code != http.StatusOK {
		t.Fatalf("follower got %d, want 200: %s", followerW.Code, followerW.Body.String())
	}
	if p.calls.Load() != 1 {
		t.Fatalf("provider called %d times, want 1 (single-flight)", p.calls.Load())
	}
}

// chunkThenErrorProvider emits one non-terminal chunk and then a retryable
// upstream error, the post-header failure mode that used to bypass the breaker.
type chunkThenErrorProvider struct {
	name   string
	models []string
	calls  atomic.Int32
}

func (p *chunkThenErrorProvider) Name() string                      { return p.name }
func (p *chunkThenErrorProvider) Models() []string                  { return p.models }
func (p *chunkThenErrorProvider) HealthCheck(context.Context) error { return nil }

func (p *chunkThenErrorProvider) Send(context.Context, provider.ChatRequest) (provider.ChatResponse, error) {
	return provider.ChatResponse{}, &provider.ProviderError{ProviderName: p.name, StatusCode: http.StatusInternalServerError, Message: "send failed", Retryable: true}
}

func (p *chunkThenErrorProvider) SendStream(context.Context, provider.ChatRequest) (<-chan provider.StreamChunk, <-chan error) {
	n := p.calls.Add(1)
	ch := make(chan provider.StreamChunk, 1)
	errCh := make(chan error, 1)
	if n > 5 {
		close(ch)
		close(errCh)
		return ch, errCh
	}
	ch <- streamChunk("chatcmpl-post-header", nil, nil)
	close(ch)
	go func() {
		time.Sleep(5 * time.Millisecond)
		errCh <- &provider.ProviderError{ProviderName: p.name, StatusCode: http.StatusInternalServerError, Message: "upstream died after first chunk", Retryable: true}
		close(errCh)
	}()
	return ch, errCh
}

// Five streams that produce one chunk and then fail must open the circuit and
// make the sixth request skip the provider. Before the fix success was
// recorded on the first chunk and no later failure reached the breaker.
func TestHandler_StreamPostChunkFailuresOpenCircuit(t *testing.T) {
	p := &chunkThenErrorProvider{name: "openai", models: []string{"gpt-4o"}}
	handler := proxy.NewHandlerWithResilience(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger(),
		resilience.RetryConfig{MaxAttempts: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
		resilience.CircuitConfig{FailureThreshold: 5, OpenTimeout: time.Minute, HalfOpenMax: 1},
		struct {
			Enabled bool
			Delay   time.Duration
			Timeout time.Duration
		}{})

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("stream %d got %d, want committed 200: %s", i+1, w.Code, w.Body.String())
		}
		got := w.Body.String()
		if !strings.Contains(got, "event: error") || strings.Contains(got, "data: [DONE]") {
			t.Fatalf("stream %d did not end as a provider failure: %s", i+1, got)
		}
	}
	if got := p.calls.Load(); got != 5 {
		t.Fatalf("provider called %d times, want 5", got)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("sixth request got %d, want 502 because the circuit is open: %s", w.Code, w.Body.String())
	}
	if got := p.calls.Load(); got != 5 {
		t.Fatalf("open circuit still called the provider (%d calls)", got)
	}
}

// A half-open probe consumed by the fallback loop must be released when the
// fallback cannot serve the request. Leaking it wedges the breaker in
// half-open and hides the provider's recovery.
func TestHandler_CapabilityFallbackReleasesHalfOpenProbe(t *testing.T) {
	primary := &mockProvider{
		name:   "openai",
		models: []string{"gpt-4o"},
		err:    &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusInternalServerError, Message: "down", Retryable: true},
	}
	fallback := &mockProvider{
		name:   "anthropic",
		models: []string{"claude-sonnet-4-6"},
		err:    &provider.ProviderError{ProviderName: "anthropic", StatusCode: http.StatusInternalServerError, Message: "down", Retryable: true},
	}
	noTools := false
	tables := map[string]capability.Table{
		"openai":    capability.NewTable("openai", "", nil),
		"anthropic": capability.NewTable("anthropic", "", map[string]capability.Overrides{"claude-sonnet-4-6": {Tools: &noTools}}),
	}
	registry := proxy.NewRegistryWithCapabilities([]provider.Provider{primary, fallback}, nil, nil, tables)
	handler := proxy.NewHandlerWithResilience(registry, []string{"openai", "anthropic"}, discardLogger(),
		resilience.RetryConfig{MaxAttempts: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
		resilience.CircuitConfig{FailureThreshold: 5, OpenTimeout: 30 * time.Millisecond, HalfOpenMax: 1},
		struct {
			Enabled bool
			Delay   time.Duration
			Timeout time.Duration
		}{})

	plain := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(plain))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusBadGateway {
			t.Fatalf("warmup %d got %d, want 502: %s", i+1, w.Code, w.Body.String())
		}
	}
	if fallback.callCount != 5 {
		t.Fatalf("fallback called %d times during warmup, want 5", fallback.callCount)
	}

	// Both breakers are open; wait for them to become half-open.
	time.Sleep(60 * time.Millisecond)

	tools := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"fn","parameters":{"type":"object"}}}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(tools))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("capability-mismatch request got %d, want 502: %s", w.Code, w.Body.String())
	}
	if fallback.callCount != 5 {
		t.Fatalf("incapable fallback was dispatched (%d calls)", fallback.callCount)
	}

	// The probe must have been released: the next plain request can use the
	// fallback's half-open permission and close the circuit on success.
	fallback.err = nil
	fallback.resp = provider.ChatResponse{ID: "fallback-recovered", Model: "claude-sonnet-4-6"}
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(plain))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("recovered fallback got %d, want 200: %s", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Gateway-Provider") != "anthropic" {
		t.Fatalf("provider header %q, want anthropic", w.Header().Get("X-Gateway-Provider"))
	}
	if fallback.callCount != 6 {
		t.Fatalf("fallback called %d times, want 6", fallback.callCount)
	}
}

// sseChunk is a valid non-terminal upstream chunk. Streams that stall after it
// are the "headers, then silence" failure mode.
const sseChunk = `{"id":"chatcmpl-idle","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}`

// newSSEGateway wires a real OpenAI-compatible provider against an httptest
// upstream and serves the proxy handler from a second httptest server.
func newSSEGateway(t *testing.T, upstreamURL string, firstChunk, idle time.Duration) *httptest.Server {
	t.Helper()
	p := provider.NewOpenAI("test-key", upstreamURL, 0, []string{"gpt-4o"})
	handler := proxy.NewHandler(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger())
	handler.SetStreamTimeouts(firstChunk, idle)
	gw := httptest.NewServer(handler)
	t.Cleanup(gw.Close)
	return gw
}

// A provider that sends headers and then stalls before the first chunk must be
// bounded, and the failure happens before SSE headers so it is a JSON 504, not
// an empty 200.
func TestStream_FirstChunkTimeoutReturnsGatewayTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	gw := newSSEGateway(t, upstream.URL, 60*time.Millisecond, time.Second)
	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("first-chunk timeout took %v", elapsed)
	}
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "text/event-stream") {
		t.Fatalf("committed SSE Content-Type on a pre-stream failure: %q", ct)
	}
	if strings.Contains(string(body), "data:") {
		t.Fatalf("empty stream body leaked: %s", body)
	}
}

// Once headers are committed, a stalled upstream must end with event: error
// and never [DONE].
func TestStream_InterChunkTimeoutEmitsErrorWithoutDONE(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		fmt.Fprintf(w, "data: %s\n\n", sseChunk)
		flusher.Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	gw := newSSEGateway(t, upstream.URL, time.Second, 80*time.Millisecond)
	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	got := string(body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want committed 200: %s", resp.StatusCode, got)
	}
	if !strings.Contains(got, "event: error") || !strings.Contains(got, "stream_timeout") {
		t.Fatalf("idle stream missing error event: %s", got)
	}
	if strings.Contains(got, "data: [DONE]") {
		t.Fatalf("idle stream must not send [DONE]: %s", got)
	}
	if got := resp.Header.Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("X-Accel-Buffering = %q, want no", got)
	}
	if got := resp.Header.Get("Connection"); strings.EqualFold(got, "keep-alive") {
		t.Fatalf("SSE must not force Connection: keep-alive")
	}
}

// deadlineFailingWriter advertises SetWriteDeadline but fails it, modelling an
// HTTP wrapper that cannot expose it.
type deadlineFailingWriter struct {
	*httptest.ResponseRecorder
}

func (w *deadlineFailingWriter) SetWriteDeadline(time.Time) error {
	return errors.New("deadline unsupported by wrapper")
}

// A failed SetWriteDeadline before SSE headers must produce a real JSON error,
// not the implicit empty 200 net/http emits when a handler returns silently.
func TestStream_DeadlineFailureReturnsJSONError(t *testing.T) {
	p := &mockProvider{name: "openai", models: []string{"gpt-4o"}}
	handler := proxy.NewHandler(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger())
	w := &deadlineFailingWriter{ResponseRecorder: httptest.NewRecorder()}
	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)))

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE headers committed before the deadline failure: %q", w.Header().Get("Content-Type"))
	}
	if !strings.Contains(w.Body.String(), "server_error") {
		t.Fatalf("expected JSON error body, got %q", w.Body.String())
	}
}

// A client disconnect must cancel the upstream provider request instead of
// leaking the handler goroutine or the upstream connection.
func TestStream_ClientDisconnectCancelsUpstream(t *testing.T) {
	upstreamDone := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		fmt.Fprintf(w, "data: %s\n\n", sseChunk)
		flusher.Flush()
		<-r.Context().Done()
		close(upstreamDone)
	}))
	defer upstream.Close()

	gw := newSSEGateway(t, upstream.URL, 2*time.Second, 5*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gw.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	reader := bufio.NewReader(resp.Body)
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatalf("read first SSE line: %v", err)
	}
	cancel()
	_ = resp.Body.Close()

	select {
	case <-upstreamDone:
	case <-time.After(2 * time.Second):
		t.Fatal("client disconnect did not cancel the upstream request")
	}
}

// recordingEmbedProvider is both Provider and Embedder; it records which model
// the handler forwarded upstream.
type recordingEmbedProvider struct {
	name           string
	models         []string
	embedResp      provider.EmbeddingResponse
	embedErr       error
	supportsBase64 bool

	calls atomic.Int32
	mu    sync.Mutex
	model string
}

func (p *recordingEmbedProvider) Name() string                      { return p.name }
func (p *recordingEmbedProvider) Models() []string                  { return p.models }
func (p *recordingEmbedProvider) HealthCheck(context.Context) error { return nil }

func (p *recordingEmbedProvider) Send(context.Context, provider.ChatRequest) (provider.ChatResponse, error) {
	return provider.ChatResponse{}, errors.New("chat not supported")
}

func (p *recordingEmbedProvider) SendStream(context.Context, provider.ChatRequest) (<-chan provider.StreamChunk, <-chan error) {
	ch := make(chan provider.StreamChunk)
	errCh := make(chan error)
	close(ch)
	close(errCh)
	return ch, errCh
}

func (p *recordingEmbedProvider) SupportsEncodingFormat(string) bool { return p.supportsBase64 }

func (p *recordingEmbedProvider) Embed(_ context.Context, req provider.EmbeddingRequest) (provider.EmbeddingResponse, error) {
	p.calls.Add(1)
	p.mu.Lock()
	p.model = req.Model
	p.mu.Unlock()
	if p.embedErr != nil {
		return provider.EmbeddingResponse{}, p.embedErr
	}
	// Echo the model actually received so callers can distinguish a remapped
	// embedding model from the primary's model name.
	resp := p.embedResp
	resp.Model = req.Model
	return resp, nil
}

func (p *recordingEmbedProvider) lastModel() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model
}

func embeddingTables() map[string]capability.Table {
	return map[string]capability.Table{
		"openai": capability.NewTable("openai", "", nil),
		"gemini": capability.NewTable("gemini", "", nil),
	}
}

// A retryable primary failure must fall back to a model the fallback provider
// actually owns and can embed with, never to the primary's model name.
func TestEmbeddings_FallbackSelectsEmbeddingModel(t *testing.T) {
	primary := &recordingEmbedProvider{
		name:     "openai",
		models:   []string{"text-embedding-3-small"},
		embedErr: &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusServiceUnavailable, Message: "overloaded", Retryable: true},
	}
	fallback := &recordingEmbedProvider{
		name:   "gemini",
		models: []string{"gemini-2.0-flash", "text-embedding-004"},
		embedResp: provider.EmbeddingResponse{
			Object: "list",
			Data:   []provider.EmbeddingData{{Object: "embedding", Index: 0, Embedding: []float32{0.1}}},
			Usage:  provider.EmbeddingUsage{PromptTokens: 1, TotalTokens: 1},
		},
	}
	registry := proxy.NewRegistryWithCapabilities([]provider.Provider{primary, fallback}, nil, nil, embeddingTables())
	handler := proxy.NewEmbeddingsHandler(registry, []string{"openai", "gemini"}, discardLogger())

	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hello"}`))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := fallback.lastModel(); got != "text-embedding-004" {
		t.Fatalf("fallback received model %q, want its embedding model text-embedding-004", got)
	}
	if got := w.Header().Get("X-Gateway-Provider"); got != "gemini" {
		t.Fatalf("provider header %q, want gemini", got)
	}
}

// base64 is a wire promise. A float-only fallback must be skipped rather than
// silently returning float arrays to a caller that asked for base64.
func TestEmbeddings_Base64SkipsFloatOnlyFallback(t *testing.T) {
	primary := &recordingEmbedProvider{
		name:           "openai",
		models:         []string{"text-embedding-3-small"},
		supportsBase64: true,
		embedErr:       &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusServiceUnavailable, Message: "overloaded", Retryable: true},
	}
	fallback := &recordingEmbedProvider{
		name:   "gemini",
		models: []string{"text-embedding-004"},
	}
	registry := proxy.NewRegistryWithCapabilities([]provider.Provider{primary, fallback}, nil, nil, embeddingTables())
	handler := proxy.NewEmbeddingsHandler(registry, []string{"openai", "gemini"}, discardLogger())

	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hello","encoding_format":"base64"}`))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if got := fallback.calls.Load(); got != 0 {
		t.Fatalf("float-only fallback received %d base64 requests, want 0", got)
	}
	if w.Code == http.StatusNotFound || w.Code == http.StatusOK {
		t.Fatalf("status = %d; want the primary's 503, not a 404 or silent success: %s", w.Code, w.Body.String())
	}
}

// A fallback's 404 for its own model must not mask the primary's retryable
// outage: the caller's model is valid, so the gateway must not answer 404.
func TestEmbeddings_PrimaryRetryableErrorSurvivesFallback404(t *testing.T) {
	primary := &recordingEmbedProvider{
		name:     "openai",
		models:   []string{"text-embedding-3-small"},
		embedErr: &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusInternalServerError, Message: "boom", Retryable: true},
	}
	fallback := &recordingEmbedProvider{
		name:     "gemini",
		models:   []string{"text-embedding-004"},
		embedErr: &provider.ProviderError{ProviderName: "gemini", StatusCode: http.StatusNotFound, Message: "model not found", Retryable: false},
	}
	registry := proxy.NewRegistryWithCapabilities([]provider.Provider{primary, fallback}, nil, nil, embeddingTables())
	handler := proxy.NewEmbeddingsHandler(registry, []string{"openai", "gemini"}, discardLogger())

	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hello"}`))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 from the primary's retryable error: %s", w.Code, w.Body.String())
	}
	if got := fallback.calls.Load(); got != 1 {
		t.Fatalf("fallback called %d times, want 1 (it must be tried before deciding)", got)
	}
	if got := fallback.lastModel(); got != "text-embedding-004" {
		t.Fatalf("fallback received model %q", got)
	}
}

// conditionalUsageProvider reports usage only when the upstream request asks
// for it, matching OpenAI's stream_options.include_usage contract.
type conditionalUsageProvider struct {
	name       string
	models     []string
	calls      atomic.Int32
	includeReq atomic.Bool
}

func (p *conditionalUsageProvider) Name() string                      { return p.name }
func (p *conditionalUsageProvider) Models() []string                  { return p.models }
func (p *conditionalUsageProvider) HealthCheck(context.Context) error { return nil }

func (p *conditionalUsageProvider) Send(context.Context, provider.ChatRequest) (provider.ChatResponse, error) {
	return provider.ChatResponse{}, errors.New("chat not supported")
}

func (p *conditionalUsageProvider) SendStream(_ context.Context, req provider.ChatRequest) (<-chan provider.StreamChunk, <-chan error) {
	p.calls.Add(1)
	include := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	p.includeReq.Store(include)
	finish := "stop"
	chunk := provider.StreamChunk{
		ID:      "chatcmpl-billing",
		Object:  "chat.completion.chunk",
		Model:   "gpt-4o",
		Choices: []provider.StreamChoice{{Index: 0, FinishReason: &finish}},
	}
	if include {
		chunk.Usage = &provider.Usage{PromptTokens: 5, CompletionTokens: 20, TotalTokens: 25}
	}
	ch := make(chan provider.StreamChunk, 1)
	ch <- chunk
	close(ch)
	errCh := make(chan error)
	close(errCh)
	return ch, errCh
}

// A budgeted stream must settle with provider-reported completion tokens. The
// provider here reports usage only when include_usage is requested, so a
// max_tokens-based commit is visible in the remaining budget.
func TestHandler_StreamBudgetRequestsProviderUsage(t *testing.T) {
	p := &conditionalUsageProvider{name: "openai", models: []string{"gpt-4o"}}
	manager := budget.New(4200, 0, nil)
	handler := proxy.NewHandlerWithBudget(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger(), manager)

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true,"max_tokens":4096}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	req = req.WithContext(tenant.WithContext(req.Context(), "tenant-usage"))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if !p.includeReq.Load() {
		t.Fatal("upstream stream did not request include_usage while budget is enabled")
	}
	if got := w.Body.String(); !strings.Contains(got, "\"total_tokens\":25") {
		t.Fatalf("provider usage chunk missing from stream: %s", got)
	}
	// 4200 - 4097 estimate leaves 103 tokens; a real 25-token commit leaves
	// plenty. Only the estimate-based commit makes this 500-token reservation
	// fail.
	if _, err := manager.Reserve("tenant-usage", 500, 0); err != nil {
		t.Fatalf("stream was billed on max_tokens instead of provider usage: %v", err)
	}
}
