package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	compatChatResponse  = `{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	compatEmbedResponse = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"text-embedding-3-small","usage":{"prompt_tokens":2,"total_tokens":2}}`
)

type compatRequest struct {
	method     string
	path       string
	requestURI string
	query      string
	header     http.Header
	body       []byte
}

func captureCompatRequest(t *testing.T, respond func(http.ResponseWriter, *http.Request)) (*httptest.Server, <-chan compatRequest) {
	t.Helper()
	requests := make(chan compatRequest, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- compatRequest{
			method:     r.Method,
			path:       r.URL.Path,
			requestURI: r.RequestURI,
			query:      r.URL.RawQuery,
			header:     r.Header.Clone(),
			body:       body,
		}
		respond(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, requests
}

func TestOpenAICompatibleChatWire(t *testing.T) {
	cases := []struct {
		name       string
		configure  func(*OpenAICompatibleOptions)
		wantHeader string
		wantValue  string
		wantNoAuth bool
	}{
		{
			name:       "bearer defaults",
			configure:  func(*OpenAICompatibleOptions) {},
			wantHeader: "Authorization",
			wantValue:  "Bearer secret",
		},
		{
			name: "bearer scheme is trimmed",
			configure: func(o *OpenAICompatibleOptions) {
				o.AuthScheme = "  Token  "
			},
			wantHeader: "Authorization",
			wantValue:  "Token secret",
		},
		{
			name: "header auth sends the raw key",
			configure: func(o *OpenAICompatibleOptions) {
				o.AuthType = "header"
				o.AuthHeader = "api-key"
			},
			wantHeader: "api-key",
			wantValue:  "secret",
		},
		{
			name: "none auth sends no credential",
			configure: func(o *OpenAICompatibleOptions) {
				o.AuthType = "none"
			},
			wantNoAuth: true,
		},
		{
			name: "auth wins over a colliding extra header",
			configure: func(o *OpenAICompatibleOptions) {
				o.Headers["Authorization"] = "stale"
			},
			wantHeader: "Authorization",
			wantValue:  "Bearer secret",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, requests := captureCompatRequest(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(compatChatResponse))
			})
			opts := OpenAICompatibleOptions{
				Name:       "groq",
				APIKey:     "secret",
				BaseURL:    srv.URL + "/v1",
				Timeout:    time.Second,
				ChatPath:   "/chat/completions",
				Headers:    map[string]string{"X-Org": "platform"},
				Query:      map[string]string{"api-version": "2024-10-21"},
				ModelsPath: "/models",
			}
			tc.configure(&opts)
			p := NewOpenAICompatible(opts)
			if p.Name() != "groq" {
				t.Fatalf("Name() = %q, want groq", p.Name())
			}
			resp, err := p.Send(context.Background(), ChatRequest{
				Model:    "gpt-4o",
				Messages: []ChatMessage{{Role: "user", Content: "hi"}},
			})
			if err != nil {
				t.Fatalf("Send failed: %v", err)
			}
			if resp.ID != "chatcmpl-1" {
				t.Errorf("response id = %q", resp.ID)
			}

			captured := <-requests
			if captured.method != http.MethodPost || captured.path != "/v1/chat/completions" {
				t.Errorf("request = %s %s, want POST /v1/chat/completions", captured.method, captured.path)
			}
			if got := captured.header.Get("X-Org"); got != "platform" {
				t.Errorf("X-Org = %q, want platform", got)
			}
			if got := captured.header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q", got)
			}
			if tc.wantNoAuth {
				if got := captured.header.Get("Authorization"); got != "" {
					t.Errorf("Authorization = %q, want none", got)
				}
			} else if got := captured.header.Get(tc.wantHeader); got != tc.wantValue {
				t.Errorf("%s = %q, want %q", tc.wantHeader, got, tc.wantValue)
			}
			values, err := url.ParseQuery(captured.query)
			if err != nil {
				t.Fatalf("query %q: %v", captured.query, err)
			}
			if values.Get("api-version") != "2024-10-21" {
				t.Errorf("query = %q, want api-version", captured.query)
			}
			var body map[string]any
			if err := json.Unmarshal(captured.body, &body); err != nil {
				t.Fatalf("request body: %v", err)
			}
			if body["model"] != "gpt-4o" {
				t.Errorf("request model = %v", body["model"])
			}
		})
	}
}

func TestOpenAICompatiblePathTemplateAndBasePath(t *testing.T) {
	srv, requests := captureCompatRequest(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(compatChatResponse))
	})
	p := NewOpenAICompatible(OpenAICompatibleOptions{
		Name:     "self-hosted",
		APIKey:   "secret",
		BaseURL:  srv.URL + "/v1?tenant=acme",
		Timeout:  time.Second,
		ChatPath: "/chat/completions/{model}",
		Query:    map[string]string{"api-version": "2024-10-21"},
	})

	if _, err := p.Send(context.Background(), ChatRequest{
		Model:    "org/model 1",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	captured := <-requests
	if captured.path != "/v1/chat/completions/org/model 1" {
		t.Errorf("decoded path = %q", captured.path)
	}
	wantURI := "/v1/chat/completions/org%2Fmodel%201?api-version=2024-10-21&tenant=acme"
	if captured.requestURI != wantURI {
		t.Errorf("request URI = %q, want %q", captured.requestURI, wantURI)
	}
}

func TestOpenAICompatibleConfiguredPaths(t *testing.T) {
	srv, requests := captureCompatRequest(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/chat/"):
			_, _ = w.Write([]byte(compatChatResponse))
		case strings.HasPrefix(r.URL.Path, "/v1/embeddings/"):
			_, _ = w.Write([]byte(compatEmbedResponse))
		case r.URL.Path == "/v1/catalog":
			_, _ = w.Write([]byte(`{"data":[{"id":"model-a"},{"id":"model-b"}]}`))
		case r.URL.Path == "/v1/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	})
	p := NewOpenAICompatible(OpenAICompatibleOptions{
		Name:           "configured",
		APIKey:         "secret",
		BaseURL:        srv.URL + "/v1",
		Timeout:        time.Second,
		AuthType:       "header",
		AuthHeader:     "x-api-key",
		Headers:        map[string]string{"X-Org": "platform"},
		Query:          map[string]string{"api-version": "2024-10-21"},
		ChatPath:       "/chat/{model}",
		EmbeddingsPath: "/embeddings/{model}",
		ModelsPath:     "/catalog",
		HealthPath:     "/health",
	})

	if _, err := p.Send(context.Background(), ChatRequest{
		Model:    "gpt-4o",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	chat := <-requests
	if chat.path != "/v1/chat/gpt-4o" || chat.method != http.MethodPost {
		t.Errorf("chat request = %s %s", chat.method, chat.path)
	}
	if got := chat.header.Get("x-api-key"); got != "secret" {
		t.Errorf("chat x-api-key = %q", got)
	}

	if _, err := p.Embed(context.Background(), EmbeddingRequest{
		Model: "text-embedding-3-small",
		Input: "hi",
	}); err != nil {
		t.Fatalf("Embed failed: %v", err)
	}
	embed := <-requests
	if embed.path != "/v1/embeddings/text-embedding-3-small" || embed.method != http.MethodPost {
		t.Errorf("embeddings request = %s %s", embed.method, embed.path)
	}
	if got := embed.header.Get("x-api-key"); got != "secret" {
		t.Errorf("embeddings x-api-key = %q", got)
	}

	models, err := p.DiscoverModels(context.Background())
	if err != nil {
		t.Fatalf("DiscoverModels failed: %v", err)
	}
	if len(models) != 2 || models[0] != "model-a" || models[1] != "model-b" {
		t.Errorf("models = %v", models)
	}
	discovery := <-requests
	if discovery.method != http.MethodGet || discovery.path != "/v1/catalog" {
		t.Errorf("discovery request = %s %s", discovery.method, discovery.path)
	}
	if got := discovery.header.Get("x-api-key"); got != "secret" {
		t.Errorf("discovery x-api-key = %q", got)
	}
	if got := discovery.header.Get("X-Org"); got != "platform" {
		t.Errorf("discovery X-Org = %q", got)
	}

	if err := p.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}
	health := <-requests
	if health.method != http.MethodGet || health.path != "/v1/health" {
		t.Errorf("health request = %s %s", health.method, health.path)
	}
	if got := health.header.Get("x-api-key"); got != "secret" {
		t.Errorf("health x-api-key = %q", got)
	}
	values, err := url.ParseQuery(health.query)
	if err != nil {
		t.Fatalf("health query %q: %v", health.query, err)
	}
	if values.Get("api-version") != "2024-10-21" {
		t.Errorf("health query = %q", health.query)
	}
}

func TestOpenAICompatibleAzureWire(t *testing.T) {
	srv, requests := captureCompatRequest(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/chat/completions"):
			_, _ = w.Write([]byte(compatChatResponse))
		case strings.Contains(r.URL.Path, "/embeddings"):
			_, _ = w.Write([]byte(compatEmbedResponse))
		default:
			http.NotFound(w, r)
		}
	})
	p := NewOpenAICompatible(OpenAICompatibleOptions{
		Name:           "azure-prod",
		APIKey:         "azure-secret",
		BaseURL:        srv.URL,
		Timeout:        time.Second,
		AuthType:       "header",
		AuthHeader:     "api-key",
		Query:          map[string]string{"api-version": "2024-10-21"},
		ChatPath:       "/openai/deployments/{model}/chat/completions",
		EmbeddingsPath: "/openai/deployments/{model}/embeddings",
	})

	if _, err := p.Send(context.Background(), ChatRequest{
		Model:    "gpt-4o",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	chat := <-requests
	if chat.path != "/openai/deployments/gpt-4o/chat/completions" {
		t.Errorf("chat path = %q", chat.path)
	}
	if chat.query != "api-version=2024-10-21" {
		t.Errorf("chat query = %q", chat.query)
	}
	if got := chat.header.Get("api-key"); got != "azure-secret" {
		t.Errorf("api-key = %q", got)
	}
	if got := chat.header.Get("Authorization"); got != "" {
		t.Errorf("unexpected Authorization = %q", got)
	}

	if _, err := p.Embed(context.Background(), EmbeddingRequest{
		Model: "text-embedding-3-small",
		Input: "hi",
	}); err != nil {
		t.Fatalf("Embed failed: %v", err)
	}
	embed := <-requests
	if embed.path != "/openai/deployments/text-embedding-3-small/embeddings" {
		t.Errorf("embeddings path = %q", embed.path)
	}

	if _, err := p.DiscoverModels(context.Background()); err == nil {
		t.Fatal("expected discovery to be disabled without a models path")
	}
	if err := p.HealthCheck(context.Background()); err != nil {
		t.Fatalf("health must be disabled without a health path: %v", err)
	}
	select {
	case extra := <-requests:
		t.Fatalf("unexpected request after disabled endpoints: %s %s", extra.method, extra.path)
	default:
	}
}

func TestOpenAICompatibleDisabledPaths(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	p := NewOpenAICompatible(OpenAICompatibleOptions{
		Name:     "no-endpoints",
		APIKey:   "secret",
		BaseURL:  srv.URL,
		Timeout:  time.Second,
		ChatPath: "",
	})
	if _, err := p.DiscoverModels(context.Background()); err == nil || !strings.Contains(err.Error(), "models path") {
		t.Fatalf("DiscoverModels error = %v, want a missing models path error", err)
	}
	if err := p.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck with an empty health path = %v, want nil", err)
	}
	if _, err := p.Send(context.Background(), ChatRequest{
		Model:    "gpt-4o",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}); err == nil {
		t.Fatal("expected Send to fail without a chat path")
	}
	if _, err := p.Embed(context.Background(), EmbeddingRequest{Model: "e", Input: "hi"}); err == nil {
		t.Fatal("expected Embed to fail without an embeddings path")
	}
	if hits.Load() != 0 {
		t.Fatalf("disabled endpoints made %d upstream requests", hits.Load())
	}
}

func TestOpenAICompatibleRejectsInvalidHeaders(t *testing.T) {
	cases := []struct {
		name      string
		configure func(*OpenAICompatibleOptions)
	}{
		{
			name: "CRLF in auth header name",
			configure: func(o *OpenAICompatibleOptions) {
				o.AuthHeader = "Authorization\r\nX-Injected"
			},
		},
		{
			name: "space in header auth name",
			configure: func(o *OpenAICompatibleOptions) {
				o.AuthType = "header"
				o.AuthHeader = "Bad Header"
			},
		},
		{
			name: "invalid extra header name",
			configure: func(o *OpenAICompatibleOptions) {
				o.Headers = map[string]string{"X-Test\r\nInjected": "value"}
			},
		},
		{
			name: "CRLF in extra header value",
			configure: func(o *OpenAICompatibleOptions) {
				o.Headers = map[string]string{"X-Test": "value\r\nInjected: yes"}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			opts := OpenAICompatibleOptions{
				Name:       "invalid",
				APIKey:     "secret",
				BaseURL:    srv.URL,
				Timeout:    time.Second,
				ChatPath:   "/chat/completions",
				ModelsPath: "/models",
				HealthPath: "/models",
			}
			tc.configure(&opts)
			p := NewOpenAICompatible(opts)
			if _, err := p.Send(context.Background(), ChatRequest{
				Model:    "gpt-4o",
				Messages: []ChatMessage{{Role: "user", Content: "hi"}},
			}); err == nil {
				t.Fatal("Send must fail closed on invalid headers")
			}
			if err := p.HealthCheck(context.Background()); err == nil {
				t.Fatal("HealthCheck must fail closed on invalid headers")
			}
			if _, err := p.DiscoverModels(context.Background()); err == nil {
				t.Fatal("DiscoverModels must fail closed on invalid headers")
			}
			if hits.Load() != 0 {
				t.Fatalf("invalid headers reached the upstream %d times", hits.Load())
			}
		})
	}
}

func TestOpenAICompatibleSupportsEncodingFormat(t *testing.T) {
	p := NewOpenAICompatible(OpenAICompatibleOptions{
		Name:    "embeddings",
		BaseURL: "https://example.invalid",
		Timeout: time.Second,
	})
	for _, format := range []string{"", "float", "base64", "something-else"} {
		if !p.SupportsEncodingFormat(format) {
			t.Errorf("SupportsEncodingFormat(%q) = false, want true", format)
		}
	}
}

func TestOpenAICompatibleStreamUsesConfiguredWire(t *testing.T) {
	srv, requests := captureCompatRequest(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	})
	p := NewOpenAICompatible(OpenAICompatibleOptions{
		Name:       "streamer",
		APIKey:     "secret",
		BaseURL:    srv.URL + "/v1",
		Timeout:    time.Second,
		AuthType:   "header",
		AuthHeader: "x-api-key",
		Headers:    map[string]string{"X-Org": "platform"},
		Query:      map[string]string{"api-version": "2024-10-21"},
		ChatPath:   "/stream/{model}",
	})
	chunks, errs := p.SendStream(context.Background(), ChatRequest{
		Model:    "gpt-test",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	got, err := collectStream(t, chunks, errs)
	if err != nil {
		t.Fatalf("SendStream failed: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("chunks = %d, want 1", len(got))
	}

	captured := <-requests
	if captured.method != http.MethodPost || captured.path != "/v1/stream/gpt-test" {
		t.Errorf("stream request = %s %s", captured.method, captured.path)
	}
	if got := captured.header.Get("x-api-key"); got != "secret" {
		t.Errorf("x-api-key = %q", got)
	}
	if got := captured.header.Get("Accept"); got != "text/event-stream" {
		t.Errorf("Accept = %q", got)
	}
	if got := captured.header.Get("X-Org"); got != "platform" {
		t.Errorf("X-Org = %q", got)
	}
	values, err := url.ParseQuery(captured.query)
	if err != nil {
		t.Fatalf("query %q: %v", captured.query, err)
	}
	if values.Get("api-version") != "2024-10-21" {
		t.Errorf("query = %q", captured.query)
	}
	var body map[string]any
	if err := json.Unmarshal(captured.body, &body); err != nil {
		t.Fatalf("request body: %v", err)
	}
	if body["stream"] != true || body["model"] != "gpt-test" {
		t.Errorf("request body = %s", captured.body)
	}
}

func TestOpenAICompatibleBoundsDiscoveryBody(t *testing.T) {
	srv, requests := captureCompatRequest(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.Repeat("x", maxProviderResponseSize+1)))
	})
	p := NewOpenAICompatible(OpenAICompatibleOptions{
		Name:       "oversized",
		BaseURL:    srv.URL,
		Timeout:    time.Second,
		ModelsPath: "/models",
	})
	if _, err := p.DiscoverModels(context.Background()); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("DiscoverModels error = %v, want an oversized body error", err)
	}
	<-requests
}

func TestNewOpenAILegacyWire(t *testing.T) {
	srv, requests := captureCompatRequest(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"}]}`))
		case "/chat/completions":
			_, _ = w.Write([]byte(compatChatResponse))
		case "/embeddings":
			_, _ = w.Write([]byte(compatEmbedResponse))
		default:
			http.NotFound(w, r)
		}
	})
	p := NewOpenAI("secret", srv.URL, time.Second, []string{"gpt-4o"})
	if p.Name() != "openai" {
		t.Fatalf("Name() = %q, want openai", p.Name())
	}

	if _, err := p.Send(context.Background(), ChatRequest{
		Model:    "gpt-4o",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	chat := <-requests
	if chat.path != "/chat/completions" || chat.header.Get("Authorization") != "Bearer secret" {
		t.Errorf("chat request = %s auth=%q", chat.path, chat.header.Get("Authorization"))
	}

	if _, err := p.Embed(context.Background(), EmbeddingRequest{Model: "text-embedding-3-small", Input: "hi"}); err != nil {
		t.Fatalf("Embed failed: %v", err)
	}
	embed := <-requests
	if embed.path != "/embeddings" || embed.header.Get("Authorization") != "Bearer secret" {
		t.Errorf("embeddings request = %s auth=%q", embed.path, embed.header.Get("Authorization"))
	}

	if _, err := p.DiscoverModels(context.Background()); err != nil {
		t.Fatalf("DiscoverModels failed: %v", err)
	}
	discovery := <-requests
	if discovery.path != "/models" || discovery.header.Get("Authorization") != "Bearer secret" {
		t.Errorf("discovery request = %s auth=%q", discovery.path, discovery.header.Get("Authorization"))
	}

	if err := p.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}
	health := <-requests
	if health.path != "/models" || health.header.Get("Authorization") != "Bearer secret" {
		t.Errorf("health request = %s auth=%q", health.path, health.header.Get("Authorization"))
	}
}

func TestOpenAICompatibleToleratesMessageExtensions(t *testing.T) {
	const body = `{"id":"chatcmpl-ext","object":"chat.completion","created":1700000000,"model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"ok","reasoning_content":"checked the docs","annotations":[{"type":"url_citation","url":"https://example.test/doc"}],"provider_specific_fields":{"cached":true}},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	srv, _ := captureCompatRequest(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
	p := NewOpenAICompatible(OpenAICompatibleOptions{
		Name:     "compatible",
		APIKey:   "secret",
		BaseURL:  srv.URL,
		Timeout:  time.Second,
		ChatPath: "/chat/completions",
	})

	resp, err := p.Send(context.Background(), ChatRequest{
		Model:    "gpt-test",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Send rejected a response with extra message fields: %v", err)
	}
	message := resp.Choices[0].Message
	if message.Content != "ok" || message.ReasoningContent != "checked the docs" {
		t.Errorf("message = %+v", message)
	}
	if len(message.Annotations) != 1 {
		t.Fatalf("annotations = %v, want one entry", message.Annotations)
	}
}

func TestOpenAICompatibleStreamPreservesReasoningContent(t *testing.T) {
	srv, _ := captureProviderRequest(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"step one\",\"annotations\":[{\"type\":\"url_citation\"}]}}]}\n\ndata: [DONE]\n\n")
	})
	p := NewOpenAI("secret", srv.URL, time.Second, nil)
	chunks, errs := p.SendStream(context.Background(), ChatRequest{
		Model:    "gpt-test",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	got, err := collectStream(t, chunks, errs)
	if err != nil {
		t.Fatalf("stream aborted on a reasoning delta: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("chunks = %d, want 1", len(got))
	}
	delta := got[0].Choices[0].Delta
	if delta.ReasoningContent != "step one" {
		t.Errorf("reasoning_content = %q, want step one", delta.ReasoningContent)
	}
	if len(delta.Annotations) != 1 {
		t.Errorf("annotations = %v, want one entry", delta.Annotations)
	}
}
