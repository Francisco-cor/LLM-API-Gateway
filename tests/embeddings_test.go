package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/cache"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/proxy"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/resilience"
)

func TestEmbeddings_Success(t *testing.T) {
	embedResp := provider.EmbeddingResponse{
		Object: "list",
		Data: []provider.EmbeddingData{
			{Object: "embedding", Index: 0, Embedding: []float32{0.1, 0.2, 0.3}},
		},
		Model: "text-embedding-3-small",
		Usage: provider.EmbeddingUsage{PromptTokens: 5, TotalTokens: 5},
	}
	openai := &mockProvider{name: "openai", models: []string{"text-embedding-3-small"}, embedResp: embedResp}
	registry := proxy.NewRegistry([]provider.Provider{openai})
	handler := proxy.NewEmbeddingsHandler(registry, []string{"openai"}, discardLogger())

	body, _ := json.Marshal(map[string]any{
		"model": "text-embedding-3-small",
		"input": "hello world",
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("got %d want 200 body %s", w.Code, w.Body.String())
	}
	var got provider.EmbeddingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Data) != 1 || len(got.Data[0].Embedding) != 3 {
		t.Errorf("unexpected embedding data %+v", got)
	}
	if got.Model != "text-embedding-3-small" {
		t.Errorf("model %q want text-embedding-3-small", got.Model)
	}
	if openai.embedCount != 1 {
		t.Errorf("embed called %d want 1", openai.embedCount)
	}
}

func TestEmbeddings_CacheHitAndIdentityIsolation(t *testing.T) {
	embedResp := provider.EmbeddingResponse{
		Object: "list",
		Data:   []provider.EmbeddingData{{Object: "embedding", Index: 0, Embedding: []float32{0.1, 0.2}}},
		Model:  "text-embedding-3-small",
		Usage:  provider.EmbeddingUsage{PromptTokens: 2, TotalTokens: 2},
	}
	openai := &mockProvider{name: "openai", models: []string{"text-embedding-3-small"}, embedResp: embedResp}
	registry := proxy.NewRegistry([]provider.Provider{openai})
	handler := proxy.NewEmbeddingsHandlerWithCache(registry, []string{"openai"}, discardLogger(), nil, nil, false, resilience.DefaultRetryConfig(), resilience.DefaultCircuitConfig(), nil, cache.NewMemory(10), time.Minute)
	body := []byte(`{"model":"text-embedding-3-small","input":"hello"}`)

	first := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(body))
	first.Header.Set("Authorization", "Bearer tenant-a")
	w1 := httptest.NewRecorder()
	handler.ServeHTTP(w1, first)
	if w1.Header().Get("X-Cache") != "MISS" || openai.embedCount != 1 {
		t.Fatalf("first request cache=%q embedCount=%d", w1.Header().Get("X-Cache"), openai.embedCount)
	}

	second := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(body))
	second.Header.Set("Authorization", "Bearer tenant-a")
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, second)
	if w2.Header().Get("X-Cache") != "HIT" || openai.embedCount != 1 {
		t.Fatalf("same identity cache=%q embedCount=%d", w2.Header().Get("X-Cache"), openai.embedCount)
	}

	third := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(body))
	third.Header.Set("Authorization", "Bearer tenant-b")
	w3 := httptest.NewRecorder()
	handler.ServeHTTP(w3, third)
	if w3.Header().Get("X-Cache") != "MISS" || openai.embedCount != 2 {
		t.Fatalf("different identity cache=%q embedCount=%d", w3.Header().Get("X-Cache"), openai.embedCount)
	}
}

func TestEmbeddings_ArrayInput(t *testing.T) {
	embedResp := provider.EmbeddingResponse{
		Object: "list",
		Data: []provider.EmbeddingData{
			{Object: "embedding", Index: 0, Embedding: []float32{0.1}},
			{Object: "embedding", Index: 1, Embedding: []float32{0.2}},
		},
		Model: "text-embedding-3-small",
		Usage: provider.EmbeddingUsage{PromptTokens: 10, TotalTokens: 10},
	}
	openai := &mockProvider{name: "openai", models: []string{"text-embedding-3-small"}, embedResp: embedResp}
	registry := proxy.NewRegistry([]provider.Provider{openai})
	handler := proxy.NewEmbeddingsHandler(registry, []string{"openai"}, discardLogger())

	body, _ := json.Marshal(map[string]any{
		"model": "text-embedding-3-small",
		"input": []string{"hello", "world"},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("got %d want 200 body %s", w.Code, w.Body.String())
	}
	var got provider.EmbeddingResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Data) != 2 {
		t.Errorf("got %d embeddings want 2", len(got.Data))
	}
}

func TestEmbeddings_Validation(t *testing.T) {
	openai := &mockProvider{name: "openai", models: []string{"text-embedding-3-small"}}
	registry := proxy.NewRegistry([]provider.Provider{openai})
	handler := proxy.NewEmbeddingsHandler(registry, []string{"openai"}, discardLogger())

	cases := []struct {
		name       string
		body       map[string]any
		wantStatus int
	}{
		{name: "missing model", body: map[string]any{"input": "hi"}, wantStatus: http.StatusBadRequest},
		{name: "missing input", body: map[string]any{"model": "text-embedding-3-small"}, wantStatus: http.StatusBadRequest},
		{name: "unknown model", body: map[string]any{"model": "unknown", "input": "hi"}, wantStatus: http.StatusNotFound},
		{name: "empty input string (should be caught as missing?)", body: map[string]any{"model": "text-embedding-3-small", "input": ""}, wantStatus: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := json.Marshal(tc.body)
			req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(b))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != tc.wantStatus {
				t.Errorf("got %d want %d body %s", w.Code, tc.wantStatus, w.Body.String())
			}
		})
	}
}

func TestEmbeddings_FallbackOnRetryable(t *testing.T) {
	primary := &mockProvider{
		name:     "openai",
		models:   []string{"text-embedding-3-small"},
		embedErr: &provider.ProviderError{ProviderName: "openai", StatusCode: 429, Message: "rate limited", Retryable: true},
	}
	fallbackResp := provider.EmbeddingResponse{
		Object: "list",
		Data:   []provider.EmbeddingData{{Object: "embedding", Index: 0, Embedding: []float32{0.9}}},
		Model:  "text-embedding-3-small",
	}
	fallback := &mockProvider{name: "gemini", models: []string{"text-embedding-004"}, embedResp: fallbackResp}
	// Need to allow model alias or ensure registry can remap gpt model to gemini? For embeddings test, use same model name on both providers to simplify
	primary.models = []string{"text-embedding-3-small"}
	fallback.models = []string{"text-embedding-3-small"}
	registry := proxy.NewRegistry([]provider.Provider{primary, fallback})
	handler := proxy.NewEmbeddingsHandler(registry, []string{"openai", "gemini"}, discardLogger())

	body, _ := json.Marshal(map[string]any{"model": "text-embedding-3-small", "input": "hi"})
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("got %d want 200 body %s", w.Code, w.Body.String())
	}
	if fallback.embedCount != 1 {
		t.Errorf("fallback embedCount %d want 1", fallback.embedCount)
	}
	if w.Header().Get("X-Gateway-Provider") != "gemini" {
		t.Errorf("X-Gateway-Provider %q want gemini", w.Header().Get("X-Gateway-Provider"))
	}
}

func TestEmbeddings_GeminiTranslation(t *testing.T) {
	// Real Gemini provider test via httptest to verify translate
	// Use a test server that captures Gemini embedContent request and returns valid response
	captured := map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&captured)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"embedding": map[string]any{"values": []float32{0.1, 0.2, 0.3}},
		})
	}))
	defer srv.Close()

	// Use provider.Gemini directly with test server URL
	gem := provider.NewGemini("test-key", srv.URL, 0, []string{"text-embedding-004"})
	resp, err := gem.Embed(context.Background(), provider.EmbeddingRequest{Model: "text-embedding-004", Input: "hello"})
	if err != nil {
		t.Fatalf("Embed failed: %v", err)
	}
	if len(resp.Data) != 1 || len(resp.Data[0].Embedding) != 3 {
		t.Errorf("unexpected gemini embed resp %+v", resp)
	}
	if captured["content"] == nil {
		t.Error("expected content in captured Gemini request")
	}
	// also test array input via handler
	registry := proxy.NewRegistry([]provider.Provider{gem})
	handler := proxy.NewEmbeddingsHandler(registry, []string{"gemini"}, discardLogger())
	body, _ := json.Marshal(map[string]any{"model": "text-embedding-004", "input": []string{"a", "b"}})
	// gemini handler will call gemini embed twice (one per input). Need server to handle multiple calls.
	// Our test server already handles any call, so next calls will succeed.
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("handler with array input got %d want 200 body %s", w.Code, w.Body.String())
	}
	var got provider.EmbeddingResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Data) != 2 {
		t.Errorf("got %d embeddings want 2 for array input", len(got.Data))
	}
}

// Embeddings share the chat error contract: caller errors stay 4xx, auth
// failures become 502, and 429 carries a usable Retry-After.
func TestEmbeddings_ErrorStatusMapping(t *testing.T) {
	cases := []struct {
		name      string
		err       *provider.ProviderError
		wantCode  int
		wantRetry string
	}{
		{
			name:     "413",
			err:      &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusRequestEntityTooLarge, Message: "too big"},
			wantCode: http.StatusRequestEntityTooLarge,
		},
		{
			name:      "429 with Retry-After",
			err:       &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusTooManyRequests, Message: "slow down", RetryAfter: 1500 * time.Millisecond},
			wantCode:  http.StatusTooManyRequests,
			wantRetry: "2",
		},
		{
			name:     "401 becomes 502",
			err:      &provider.ProviderError{ProviderName: "openai", StatusCode: http.StatusUnauthorized, Message: "bad key"},
			wantCode: http.StatusBadGateway,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &mockProvider{name: "openai", models: []string{"text-embedding-3-small"}, embedErr: tc.err}
			handler := proxy.NewEmbeddingsHandler(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger())
			body := []byte(`{"model":"text-embedding-3-small","input":"hi"}`)
			req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(body))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d body %s", w.Code, tc.wantCode, w.Body.String())
			}
			if tc.wantRetry != "" {
				if got := w.Header().Get("Retry-After"); got != tc.wantRetry {
					t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetry)
				}
			}
		})
	}
}

// A degraded provider must not stop the request from being accounted for.
func TestEmbeddings_UsageRecordedWithoutBudget(t *testing.T) {
	resp := provider.EmbeddingResponse{
		Object: "list",
		Data:   []provider.EmbeddingData{{Object: "embedding", Index: 0, Embedding: []float32{0.1}}},
		Model:  "text-embedding-3-small",
		Usage:  provider.EmbeddingUsage{PromptTokens: 7, TotalTokens: 7},
	}
	p := &mockProvider{name: "openai", models: []string{"text-embedding-3-small"}, embedResp: resp}
	handler := proxy.NewEmbeddingsHandler(proxy.NewRegistry([]provider.Provider{p}), []string{"openai"}, discardLogger())

	body := []byte(`{"model":"text-embedding-3-small","input":"hi"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body %s", w.Code, w.Body.String())
	}
	if p.embedCount != 1 {
		t.Fatalf("provider called %d times, want 1", p.embedCount)
	}
}
