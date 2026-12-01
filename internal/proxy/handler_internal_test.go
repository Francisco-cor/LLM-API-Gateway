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
