package translate

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFromAnthropicUsageCarriesCacheWriteTokens(t *testing.T) {
	resp := AnthropicResponse{
		ID:         "msg_cache",
		Model:      "claude-sonnet-4-6",
		Content:    []AnthropicContentBlock{{Type: "text", Text: "hello"}},
		StopReason: "end_turn",
	}
	resp.Usage.InputTokens = 10
	resp.Usage.CacheCreationInputTokens = 100
	resp.Usage.CacheReadInputTokens = 50
	resp.Usage.OutputTokens = 10

	got := FromAnthropic(resp)
	if got.Usage.PromptTokens != 160 {
		t.Errorf("prompt tokens = %d, want 160 (10 input + 50 read + 100 write)", got.Usage.PromptTokens)
	}
	if got.Usage.CompletionTokens != 10 || got.Usage.TotalTokens != 170 {
		t.Errorf("usage = %+v, want completion 10 total 170", got.Usage)
	}
	details := got.Usage.PromptTokensDetails
	if details == nil {
		t.Fatal("prompt token details missing")
	}
	if details.CachedTokens != 50 {
		t.Errorf("cached tokens = %d, want 50", details.CachedTokens)
	}
	if details.CacheCreationTokens != 100 {
		t.Errorf("cache creation tokens = %d, want 100", details.CacheCreationTokens)
	}

	// Cache writes are internal accounting: the OpenAI-compatible response must
	// not grow a new field for them.
	body, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	wire := string(body)
	for _, field := range []string{"cache_creation_tokens", "cache_creation_input_tokens"} {
		if strings.Contains(wire, field) {
			t.Errorf("wire response leaks %q: %s", field, wire)
		}
	}
	var decoded struct {
		Usage struct {
			PromptTokensDetails map[string]any `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := decoded.Usage.PromptTokensDetails["cached_tokens"]; !ok {
		t.Errorf("cached_tokens missing from wire usage: %s", wire)
	}
}
