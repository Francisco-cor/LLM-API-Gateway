package cache

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
)

// TestChatRequestFieldChangesKey asserts that every response-shaping field of
// ChatRequest changes the exact cache key. Semantic lookups must also isolate
// on the field, except message content (which is what semantic matching
// compares) and stream (streaming bypasses the cache).
func TestChatRequestFieldChangesKey(t *testing.T) {
	base := provider.ChatRequest{
		Model:    "gpt-4o",
		Messages: []provider.ChatMessage{{Role: "user", Content: "hello"}},
	}
	baseExact := BuildKey(base)
	baseIdentity := BuildKeyForIdentity(base, "tenant-a")
	baseSemantic := BuildSemanticNamespace(base, "tenant-a")

	tests := []struct {
		name             string
		mutate           func(*provider.ChatRequest)
		semanticRelevant bool
	}{
		{"top_k", func(r *provider.ChatRequest) { r.TopK = intPtr(40) }, true},
		{"model", func(r *provider.ChatRequest) { r.Model = "gpt-4o-mini" }, true},
		{"messages", func(r *provider.ChatRequest) {
			r.Messages = []provider.ChatMessage{{Role: "user", Content: "goodbye"}}
		}, false},
		{"temperature", func(r *provider.ChatRequest) { r.Temperature = floatPtr(0.2) }, true},
		{"max_tokens", func(r *provider.ChatRequest) { r.MaxTokens = intPtr(100) }, true},
		{"max_completion_tokens", func(r *provider.ChatRequest) { r.MaxCompletionTokens = intPtr(200) }, true},
		{"top_p", func(r *provider.ChatRequest) { r.TopP = floatPtr(0.9) }, true},
		{"presence_penalty", func(r *provider.ChatRequest) { r.PresencePenalty = floatPtr(0.1) }, true},
		{"frequency_penalty", func(r *provider.ChatRequest) { r.FrequencyPenalty = floatPtr(0.1) }, true},
		{"logprobs", func(r *provider.ChatRequest) { r.Logprobs = boolPtr(true) }, true},
		{"top_logprobs", func(r *provider.ChatRequest) { r.TopLogprobs = intPtr(2) }, true},
		{"seed", func(r *provider.ChatRequest) { r.Seed = intPtr(42) }, true},
		{"tools", func(r *provider.ChatRequest) {
			r.Tools = []provider.Tool{{Type: "function", Function: provider.ToolFunc{Name: "lookup"}}}
		}, true},
		{"tool_choice", func(r *provider.ChatRequest) { r.ToolChoice = "required" }, true},
		{"parallel_tool_calls", func(r *provider.ChatRequest) { r.ParallelToolCalls = boolPtr(false) }, true},
		{"response_format", func(r *provider.ChatRequest) {
			r.ResponseFormat = &provider.ResponseFormat{Type: "json_object"}
		}, true},
		{"stop", func(r *provider.ChatRequest) { r.Stop = []string{"STOP"} }, true},
		{"n", func(r *provider.ChatRequest) { r.N = intPtr(2) }, true},
		{"stream_options", func(r *provider.ChatRequest) {
			r.StreamOptions = &provider.StreamOptions{IncludeUsage: true}
		}, true},
		{"user", func(r *provider.ChatRequest) { r.User = "user-1" }, true},
		{"service_tier", func(r *provider.ChatRequest) { r.ServiceTier = "auto" }, true},
		{"reasoning_effort", func(r *provider.ChatRequest) { r.ReasoningEffort = "high" }, true},
		{"modalities", func(r *provider.ChatRequest) { r.Modalities = []string{"text"} }, true},
		{"audio", func(r *provider.ChatRequest) {
			r.Audio = &provider.AudioRequest{Voice: "alloy", Format: "mp3"}
		}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changed := base
			tt.mutate(&changed)

			if got := BuildKey(changed); got == baseExact {
				t.Errorf("BuildKey did not change for %s", tt.name)
			}
			if got := BuildKeyForIdentity(changed, "tenant-a"); got == baseIdentity {
				t.Errorf("BuildKeyForIdentity did not change for %s", tt.name)
			}
			same := BuildSemanticNamespace(changed, "tenant-a") == baseSemantic
			if tt.semanticRelevant && same {
				t.Errorf("BuildSemanticNamespace did not change for %s", tt.name)
			}
			if !tt.semanticRelevant && !same {
				t.Errorf("BuildSemanticNamespace changed for %s, which is deliberately excluded", tt.name)
			}
		})
	}
}

// TestCacheKeyPayloadCoversChatRequestFields guards against a future
// ChatRequest field being added without updating cacheKeyPayload.
func TestCacheKeyPayloadCoversChatRequestFields(t *testing.T) {
	// Stream is excluded on purpose: streaming requests never reach the cache,
	// and BuildSemanticNamespace normalizes it off.
	excluded := map[string]bool{"Stream": true}

	payloadTags := map[string]bool{}
	payloadType := reflect.TypeOf(cacheKeyPayload{})
	for i := 0; i < payloadType.NumField(); i++ {
		tag := strings.Split(payloadType.Field(i).Tag.Get("json"), ",")[0]
		payloadTags[tag] = true
	}

	requestType := reflect.TypeOf(provider.ChatRequest{})
	for i := 0; i < requestType.NumField(); i++ {
		field := requestType.Field(i)
		if excluded[field.Name] {
			continue
		}
		tag := strings.Split(field.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			t.Errorf("ChatRequest.%s has no JSON tag; cache key completeness cannot be checked", field.Name)
			continue
		}
		if !payloadTags[tag] {
			t.Errorf("ChatRequest.%s (%q) is missing from cacheKeyPayload", field.Name, tag)
		}
	}
}

func intPtr(v int) *int           { return &v }
func boolPtr(v bool) *bool        { return &v }
func floatPtr(v float64) *float64 { return &v }
