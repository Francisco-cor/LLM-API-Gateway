package tests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/translate"
)

// TestAnthropicTranslation verifies that an OpenAI-format ChatRequest is
// translated into Anthropic's Messages API shape: system messages move to
// the top-level "system" field and are excluded from "messages".
func TestAnthropicTranslation(t *testing.T) {
	cases := []struct {
		name         string
		messages     []provider.ChatMessage
		wantSystem   string
		wantMsgCount int
		wantFirstMsg string
	}{
		{
			name: "system message is extracted",
			messages: []provider.ChatMessage{
				{Role: "system", Content: "You are a helpful assistant"},
				{Role: "user", Content: "Hello"},
			},
			wantSystem:   "You are a helpful assistant",
			wantMsgCount: 1,
			wantFirstMsg: "user",
		},
		{
			name: "no system message leaves system field empty",
			messages: []provider.ChatMessage{
				{Role: "user", Content: "Hello"},
				{Role: "assistant", Content: "Hi there"},
				{Role: "user", Content: "How are you?"},
			},
			wantSystem:   "",
			wantMsgCount: 3,
			wantFirstMsg: "user",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var captured struct {
				MaxTokens int    `json:"max_tokens"`
				System    string `json:"system"`
				Messages  []struct {
					Role string `json:"role"`
				} `json:"messages"`
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&captured)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":          "msg_test",
					"type":        "message",
					"role":        "assistant",
					"model":       "claude-sonnet-4-6",
					"content":     []map[string]string{{"type": "text", "text": "ok"}},
					"stop_reason": "end_turn",
					"usage":       map[string]int{"input_tokens": 5, "output_tokens": 2},
				})
			}))
			defer srv.Close()

			p := provider.NewAnthropic("test-key", srv.URL, 5*time.Second, []string{"claude-sonnet-4-6"})
			_, err := p.Send(context.Background(), provider.ChatRequest{
				Model:    "claude-sonnet-4-6",
				Messages: tc.messages,
			})
			if err != nil {
				t.Fatalf("Send failed: %v", err)
			}

			if captured.System != tc.wantSystem {
				t.Errorf("system field: got %q, want %q", captured.System, tc.wantSystem)
			}
			if len(captured.Messages) != tc.wantMsgCount {
				t.Errorf("message count: got %d, want %d", len(captured.Messages), tc.wantMsgCount)
			}
			if captured.MaxTokens == 0 {
				t.Error("max_tokens should default to a non-zero value")
			}
			if len(captured.Messages) > 0 && captured.Messages[0].Role != tc.wantFirstMsg {
				t.Errorf("first message role: got %q, want %q", captured.Messages[0].Role, tc.wantFirstMsg)
			}
		})
	}
}

// TestAnthropicResponseTranslation verifies that an Anthropic Messages API
// response is translated back into the OpenAI-compatible ChatResponse shape.
func TestAnthropicResponseTranslation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "msg_123",
			"type":        "message",
			"role":        "assistant",
			"model":       "claude-sonnet-4-6",
			"content":     []map[string]string{{"type": "text", "text": "Hello back"}},
			"stop_reason": "end_turn",
			"usage":       map[string]int{"input_tokens": 10, "output_tokens": 4},
		})
	}))
	defer srv.Close()

	p := provider.NewAnthropic("test-key", srv.URL, 5*time.Second, []string{"claude-sonnet-4-6"})
	resp, err := p.Send(context.Background(), provider.ChatRequest{
		Model:    "claude-sonnet-4-6",
		Messages: []provider.ChatMessage{{Role: "user", Content: "Hi"}},
	})
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	if len(resp.Choices) != 1 {
		t.Fatalf("got %d choices, want 1", len(resp.Choices))
	}
	if resp.Choices[0].Message.Content != "Hello back" {
		t.Errorf("got content %q, want %q", resp.Choices[0].Message.Content, "Hello back")
	}
	if resp.Choices[0].Message.Role != "assistant" {
		t.Errorf("got role %q, want %q", resp.Choices[0].Message.Role, "assistant")
	}
	if resp.Usage.TotalTokens != 14 {
		t.Errorf("got total_tokens %d, want 14", resp.Usage.TotalTokens)
	}
}

// TestGeminiTranslation verifies that an OpenAI-format ChatRequest is
// translated into Gemini's contents/systemInstruction shape, with the
// "assistant" role remapped to "model".
func TestGeminiTranslation(t *testing.T) {
	var captured struct {
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"contents"`
		SystemInstruction *struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"systemInstruction"`
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&captured)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{
					"content":      map[string]any{"role": "model", "parts": []map[string]string{{"text": "ok"}}},
					"finishReason": "STOP",
				},
			},
			"usageMetadata": map[string]int{
				"promptTokenCount":     3,
				"candidatesTokenCount": 1,
				"totalTokenCount":      4,
			},
		})
	}))
	defer srv.Close()

	p := provider.NewGemini("test-key", srv.URL, 5*time.Second, []string{"gemini-2.5-flash"})
	resp, err := p.Send(context.Background(), provider.ChatRequest{
		Model: "gemini-2.5-flash",
		Messages: []provider.ChatMessage{
			{Role: "system", Content: "Be concise"},
			{Role: "user", Content: "Hello"},
			{Role: "assistant", Content: "Hi"},
			{Role: "user", Content: "How are you?"},
		},
	})
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	if captured.SystemInstruction == nil {
		t.Fatal("expected systemInstruction to be set")
	}
	if captured.SystemInstruction.Parts[0].Text != "Be concise" {
		t.Errorf("systemInstruction text: got %q, want %q", captured.SystemInstruction.Parts[0].Text, "Be concise")
	}
	if len(captured.Contents) != 3 {
		t.Fatalf("got %d contents, want 3 (system message excluded)", len(captured.Contents))
	}
	if captured.Contents[1].Role != "model" {
		t.Errorf("assistant role: got %q, want %q", captured.Contents[1].Role, "model")
	}
	if resp.Usage.TotalTokens != 4 {
		t.Errorf("got total_tokens %d, want 4", resp.Usage.TotalTokens)
	}
}

// TestOpenAIResponseFormatJSONSchemaPassthrough verifies that a json_schema
// response_format is forwarded verbatim instead of being dropped.
func TestOpenAIResponseFormatJSONSchemaPassthrough(t *testing.T) {
	var captured struct {
		ResponseFormat struct {
			Type       string          `json:"type"`
			JSONSchema json.RawMessage `json:"json_schema"`
		} `json:"response_format"`
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&captured)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-1",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "gpt-4o",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]string{"role": "assistant", "content": "{}"},
				"finish_reason": "stop",
			}},
			"usage": map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
	defer srv.Close()

	p := provider.NewOpenAI("test-key", srv.URL, 5*time.Second, []string{"gpt-4o"})
	_, err := p.Send(context.Background(), provider.ChatRequest{
		Model:    "gpt-4o",
		Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
		ResponseFormat: &provider.ResponseFormat{
			Type:       "json_schema",
			JSONSchema: json.RawMessage(`{"name":"answer","strict":true,"schema":{"type":"object"}}`),
		},
	})
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if captured.ResponseFormat.Type != "json_schema" {
		t.Errorf("response_format.type = %q", captured.ResponseFormat.Type)
	}
	var schema struct {
		Name   string `json:"name"`
		Strict bool   `json:"strict"`
	}
	if err := json.Unmarshal(captured.ResponseFormat.JSONSchema, &schema); err != nil {
		t.Fatalf("json_schema = %s: %v", captured.ResponseFormat.JSONSchema, err)
	}
	if schema.Name != "answer" || !schema.Strict {
		t.Errorf("json_schema = %+v", schema)
	}
}

// TestProviderError_Retryable verifies that 429 and 5xx responses are marked
// retryable so the handler can fall back to another provider.
func TestProviderError_Retryable(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		retryable bool
	}{
		{name: "429 is retryable", status: http.StatusTooManyRequests, retryable: true},
		{name: "500 is retryable", status: http.StatusInternalServerError, retryable: true},
		{name: "503 is retryable", status: http.StatusServiceUnavailable, retryable: true},
		{name: "400 is not retryable", status: http.StatusBadRequest, retryable: false},
		{name: "401 is not retryable", status: http.StatusUnauthorized, retryable: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
			}))
			defer srv.Close()

			p := provider.NewOpenAI("test-key", srv.URL, 5*time.Second, []string{"gpt-4o"})
			_, err := p.Send(context.Background(), provider.ChatRequest{
				Model:    "gpt-4o",
				Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
			})
			if err == nil {
				t.Fatal("expected error")
			}
			if got := provider.IsRetryable(err); got != tc.retryable {
				t.Errorf("IsRetryable() = %v, want %v", got, tc.retryable)
			}
		})
	}
}

// TestGeminiRejectsMultipleCandidates fixes the gateway contract for n: the
// Gemini adapter returns one choice, so n>1 must fail with 400 instead of
// paying for candidates the gateway would silently drop.
func TestGeminiRejectsMultipleCandidates(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{{
				"content":      map[string]any{"parts": []map[string]string{{"text": "ok"}}},
				"finishReason": "STOP",
			}},
			"usageMetadata": map[string]int{"promptTokenCount": 1, "candidatesTokenCount": 1, "totalTokenCount": 2},
		})
	}))
	defer srv.Close()

	p := provider.NewGemini("test-key", srv.URL, 5*time.Second, []string{"gemini-test"})
	msgs := []provider.ChatMessage{{Role: "user", Content: "hi"}}
	n := 2

	_, err := p.Send(context.Background(), provider.ChatRequest{Model: "gemini-test", Messages: msgs, N: &n})
	var translationErr *translate.Error
	if !errors.As(err, &translationErr) || translationErr.Code != "unsupported_parameter" || translationErr.Parameter != "n" {
		t.Fatalf("Send n=2 error = %v, want unsupported_parameter for n", err)
	}

	chunks, errs := p.SendStream(context.Background(), provider.ChatRequest{Model: "gemini-test", Messages: msgs, N: &n})
	for range chunks {
	}
	var streamErr error
	for e := range errs {
		if e != nil {
			streamErr = e
		}
	}
	if !errors.As(streamErr, &translationErr) || translationErr.Code != "unsupported_parameter" || translationErr.Parameter != "n" {
		t.Fatalf("SendStream n=2 error = %v, want unsupported_parameter for n", streamErr)
	}
	if requests != 0 {
		t.Fatalf("n=2 reached the upstream %d times, want 0", requests)
	}

	one := 1
	if _, err := p.Send(context.Background(), provider.ChatRequest{Model: "gemini-test", Messages: msgs, N: &one}); err != nil {
		t.Fatalf("Send n=1 failed: %v", err)
	}
	chunks, errs = p.SendStream(context.Background(), provider.ChatRequest{Model: "gemini-test", Messages: msgs, N: &one})
	for range chunks {
	}
	for e := range errs {
		if e != nil {
			t.Fatalf("SendStream n=1 failed: %v", e)
		}
	}
	if requests != 2 {
		t.Fatalf("n=1 requests = %d, want 2 (one per call)", requests)
	}
}

// TestGeminiSafetyBlocksReturnContentFilter ensures policy refusals are a
// normal 200 completion with finish_reason=content_filter, not a 502 that
// looks like a gateway outage and triggers client retries.
func TestGeminiSafetyBlocksReturnContentFilter(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
	}{
		{
			name: "blocked prompt",
			body: map[string]any{"promptFeedback": map[string]any{"blockReason": "SAFETY"}},
		},
		{
			name: "malformed function call",
			body: map[string]any{"candidates": []map[string]any{{
				"content":      map[string]any{"parts": []any{}},
				"finishReason": "MALFORMED_FUNCTION_CALL",
			}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(tc.body)
			}))
			defer srv.Close()

			p := provider.NewGemini("test-key", srv.URL, 5*time.Second, []string{"gemini-test"})
			resp, err := p.Send(context.Background(), provider.ChatRequest{
				Model:    "gemini-test",
				Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
			})
			if err != nil {
				t.Fatalf("Send failed with %v, want a content_filter completion", err)
			}
			if len(resp.Choices) != 1 || resp.Choices[0].FinishReason != "content_filter" {
				t.Fatalf("choices = %+v, want one content_filter choice", resp.Choices)
			}
			if resp.ID == "" {
				t.Error("response id must not be empty")
			}
		})
	}
}

// TestGeminiMapsCachedPromptTokens keeps usage parity with OpenAI/Anthropic so
// cached input is billed and metered at the cache rate.
func TestGeminiMapsCachedPromptTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{{
				"content":      map[string]any{"parts": []map[string]string{{"text": "ok"}}},
				"finishReason": "STOP",
			}},
			"usageMetadata": map[string]int{
				"promptTokenCount":        100,
				"cachedContentTokenCount": 80,
				"candidatesTokenCount":    5,
				"totalTokenCount":         105,
			},
		})
	}))
	defer srv.Close()

	p := provider.NewGemini("test-key", srv.URL, 5*time.Second, []string{"gemini-test"})
	resp, err := p.Send(context.Background(), provider.ChatRequest{
		Model:    "gemini-test",
		Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if resp.ID == "" {
		t.Error("response id must not be empty")
	}
	if resp.Usage.PromptTokens != 100 || resp.Usage.TotalTokens != 105 {
		t.Errorf("usage = %+v, want prompt 100 total 105 unchanged", resp.Usage)
	}
	if resp.Usage.PromptTokensDetails == nil || resp.Usage.PromptTokensDetails.CachedTokens != 80 {
		t.Fatalf("cached tokens = %+v, want 80", resp.Usage.PromptTokensDetails)
	}
}
