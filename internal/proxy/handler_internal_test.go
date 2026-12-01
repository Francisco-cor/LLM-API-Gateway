package proxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/budget"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/pricing"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/resilience"
)

// stalledStreamProvider accepts the request and then never produces an event,
// modelling an upstream that sends headers and hangs.
type stalledStreamProvider struct {
	name   string
	models []string
}

func (p *stalledStreamProvider) Name() string                      { return p.name }
func (p *stalledStreamProvider) Models() []string                  { return p.models }
func (p *stalledStreamProvider) HealthCheck(context.Context) error { return nil }

func (p *stalledStreamProvider) Send(context.Context, provider.ChatRequest) (provider.ChatResponse, error) {
	return provider.ChatResponse{}, nil
}

func (p *stalledStreamProvider) SendStream(context.Context, provider.ChatRequest) (<-chan provider.StreamChunk, <-chan error) {
	return make(chan provider.StreamChunk), make(chan error)
}

// staticStreamProvider answers with one terminal chunk carrying usage.
type staticStreamProvider struct {
	name   string
	models []string
}

func (p *staticStreamProvider) Name() string                      { return p.name }
func (p *staticStreamProvider) Models() []string                  { return p.models }
func (p *staticStreamProvider) HealthCheck(context.Context) error { return nil }

func (p *staticStreamProvider) Send(context.Context, provider.ChatRequest) (provider.ChatResponse, error) {
	return provider.ChatResponse{ID: "static", Model: p.name}, nil
}

func (p *staticStreamProvider) SendStream(context.Context, provider.ChatRequest) (<-chan provider.StreamChunk, <-chan error) {
	ch := make(chan provider.StreamChunk, 1)
	finish := "stop"
	model := ""
	if len(p.models) > 0 {
		model = p.models[0]
	}
	ch <- provider.StreamChunk{
		ID:      "chatcmpl-static",
		Object:  "chat.completion.chunk",
		Model:   model,
		Choices: []provider.StreamChoice{{Index: 0, Delta: provider.ChatMessage{Role: "assistant"}, FinishReason: &finish}},
		Usage:   &provider.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2},
	}
	close(ch)
	errCh := make(chan error)
	close(errCh)
	return ch, errCh
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

const streamTestBody = `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`

// A headers-then-stall provider must be charged to the breaker as a provider
// failure, and the gateway must try the fallback instead of surfacing a 504.
func TestOpenStream_FirstChunkTimeoutOpensBreakerAndFallsBack(t *testing.T) {
	stalled := &stalledStreamProvider{name: "openai", models: []string{"gpt-4o"}}
	healthy := &staticStreamProvider{name: "anthropic", models: []string{"claude-sonnet-4-6"}}
	registry := NewRegistryWithAliases(
		[]provider.Provider{stalled, healthy},
		map[string][]string{"gpt-4o": {"claude-sonnet-4-6"}},
	)
	handler := NewHandler(registry, []string{"openai", "anthropic"}, quietLogger())
	handler.SetStreamTimeouts(10*time.Millisecond, time.Second)

	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(streamTestBody)))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("request %d got %d, want 200 from the fallback: %s", i+1, w.Code, w.Body.String())
		}
		if got := w.Header().Get("X-Gateway-Provider"); got != "anthropic" {
			t.Fatalf("request %d provider = %q, want anthropic", i+1, got)
		}
		if !strings.Contains(w.Body.String(), "data: [DONE]") {
			t.Fatalf("request %d stream did not complete: %s", i+1, w.Body.String())
		}
	}
	if got := handler.breakerFor("openai").StateReadOnly(); got != resilience.StateOpen {
		t.Fatalf("breaker for the stalled provider = %s, want open", got)
	}
}

// With no fallback to absorb it, an all-candidates first-chunk timeout keeps the
// documented gateway-timeout contract instead of becoming a provider 502.
func TestOpenStream_AllFirstChunkTimeoutsReturnGatewayTimeout(t *testing.T) {
	stalled := &stalledStreamProvider{name: "openai", models: []string{"gpt-4o"}}
	handler := NewHandler(NewRegistry([]provider.Provider{stalled}), []string{"openai"}, quietLogger())
	handler.SetStreamTimeouts(10*time.Millisecond, time.Second)

	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(streamTestBody)))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusGatewayTimeout {
			t.Fatalf("request %d got %d, want 504: %s", i+1, w.Code, w.Body.String())
		}
	}
	if got := handler.breakerFor("openai").StateReadOnly(); got != resilience.StateOpen {
		t.Fatalf("breaker for the stalled provider = %s, want open", got)
	}
}

// SetCacheMaxTTL follows the documented contract: the constructor installs the
// 24h default, and a later zero (or negative) value removes the cap instead of
// restoring that default.
func TestSetCacheMaxTTLZeroDisablesCap(t *testing.T) {
	handler := NewHandler(NewRegistry(nil), nil, quietLogger())
	if _, _, max := handler.getCache(); max != defaultCacheMaxTTL {
		t.Fatalf("constructor max TTL = %v, want %v", max, defaultCacheMaxTTL)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("X-Cache-TTL", "100h")

	handler.SetCacheMaxTTL(0)
	_, configured, max := handler.getCache()
	if max != 0 {
		t.Fatalf("SetCacheMaxTTL(0) stored %v, want 0 (no cap)", max)
	}
	if got := handler.resolveCacheTTL(req, configured, max); got != 100*time.Hour {
		t.Fatalf("X-Cache-TTL 100h with no cap = %v, want 100h", got)
	}

	handler.SetCacheMaxTTL(time.Hour)
	_, configured, max = handler.getCache()
	if got := handler.resolveCacheTTL(req, configured, max); got != time.Hour {
		t.Fatalf("X-Cache-TTL 100h capped at 1h = %v, want 1h", got)
	}

	handler.SetCacheMaxTTL(-time.Second)
	_, configured, max = handler.getCache()
	if got := handler.resolveCacheTTL(req, configured, max); got != 100*time.Hour {
		t.Fatalf("negative max TTL should disable the cap, got %v", got)
	}
}

// Embeddings share the cache TTL contract: the constructor installs the 24h
// default and a later zero disables the cap instead of restoring it.
func TestEmbeddingsSetCacheMaxTTLZeroDisablesCap(t *testing.T) {
	handler := NewEmbeddingsHandler(NewRegistry(nil), nil, quietLogger())
	if _, _, max := handler.getCache(); max != defaultCacheMaxTTL {
		t.Fatalf("constructor max TTL = %v, want %v", max, defaultCacheMaxTTL)
	}
	handler.SetCacheMaxTTL(0)
	_, _, max := handler.getCache()
	if max != 0 {
		t.Fatalf("SetCacheMaxTTL(0) stored %v, want 0 (no cap)", max)
	}
}

// Anthropic reports cache reads and cache writes inside prompt tokens but at
// different rates. A malformed or missing split silently bills writes as plain
// input, so pin the catalog arithmetic for both settlement paths.
func TestChatCostUSDChargesCacheWrites(t *testing.T) {
	catalog, err := pricing.NewCatalog([]pricing.Rule{{
		Provider:                      "anthropic",
		Model:                         "claude-sonnet-4-6",
		InputPerMillionTokensUSD:      3,
		OutputPerMillionTokensUSD:     15,
		CacheReadPerMillionTokensUSD:  0.3,
		CacheWritePerMillionTokensUSD: 3.75,
	}}, 0, pricing.DefaultCurrency, "test", pricing.UnknownUseFallback)
	if err != nil {
		t.Fatalf("build catalog: %v", err)
	}
	manager := budget.NewWithPricing(1_000_000, 100, 0, nil, catalog)
	handler := NewHandlerWithBudget(
		NewRegistry([]provider.Provider{&staticStreamProvider{name: "anthropic", models: []string{"claude-sonnet-4-6"}}}),
		[]string{"anthropic"},
		quietLogger(),
		manager,
	)
	usage := provider.Usage{
		PromptTokens:     160, // 10 uncached + 50 cache read + 100 cache write
		CompletionTokens: 10,
		TotalTokens:      170,
		PromptTokensDetails: &provider.PromptTokensDetails{
			CachedTokens:        50,
			CacheCreationTokens: 100,
		},
	}
	const wantUSD = (10*3.0 + 50*0.3 + 100*3.75 + 10*15.0) / 1_000_000

	usd, known := handler.chatCostUSD("anthropic", "claude-sonnet-4-6", usage)
	if !known {
		t.Fatal("cache-write pricing reported as unknown")
	}
	if diff := usd - wantUSD; diff > 1e-12 || diff < -1e-12 {
		t.Errorf("non-stream cost = %v, want %v", usd, wantUSD)
	}

	tokens, streamUSD := handler.finishStreamBudget("tenant", nil, true, usage, "claude-sonnet-4-6", 1, 0, "anthropic")
	if tokens != 170 {
		t.Errorf("stream tokens = %d, want 170", tokens)
	}
	if diff := streamUSD - wantUSD; diff > 1e-12 || diff < -1e-12 {
		t.Errorf("stream cost = %v, want %v", streamUSD, wantUSD)
	}
}
