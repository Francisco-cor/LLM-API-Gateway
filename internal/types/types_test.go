package types

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestChatMessageSupportsTextAndMultimodalContent(t *testing.T) {
	var req ChatRequest
	body := `{"model":"gpt-4o","messages":[{"role":"user","name":"Ada","content":[{"type":"text","text":"Describe this"},{"type":"image_url","image_url":{"url":"https://example.test/image.png","detail":"high"}}],"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]}],"max_completion_tokens":32,"parallel_tool_calls":true}`
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	message := req.Messages[0]
	if message.Content != "" || len(message.ContentParts) != 2 || message.Text() != "Describe this" {
		t.Fatalf("unexpected message: %+v", message)
	}
	if message.ContentParts[1].ImageURL == nil || message.ContentParts[1].ImageURL.Detail != "high" {
		t.Fatalf("image part not preserved: %+v", message.ContentParts[1])
	}
	if len(message.ToolCalls) != 1 || message.ToolCalls[0].Function.Arguments != `{"q":"x"}` {
		t.Fatalf("tool call not preserved: %+v", message.ToolCalls)
	}
	if req.EffectiveMaxTokens() == nil || *req.EffectiveMaxTokens() != 32 || req.ParallelToolCalls == nil || !*req.ParallelToolCalls {
		t.Fatalf("request options not preserved: %+v", req)
	}

	encoded, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	encodedText := string(encoded)
	if !strings.Contains(encodedText, `"content":[`) || !strings.Contains(encodedText, `"tool_calls"`) {
		t.Fatalf("multimodal request was not preserved: %s", encodedText)
	}
}

func TestChatMessageToleratesUnknownFields(t *testing.T) {
	var message ChatMessage
	body := `{"role":"assistant","content":"hi","unknown":true,"provider_specific_fields":{"cache_hit":true},"reasoning_content":"because","annotations":[{"type":"url_citation","url":"https://example.test/doc"}]}`
	if err := json.Unmarshal([]byte(body), &message); err != nil {
		t.Fatalf("unknown chat message field was rejected: %v", err)
	}
	if message.Role != "assistant" || message.Content != "hi" {
		t.Fatalf("known fields not preserved: %+v", message)
	}
	if message.ReasoningContent != "because" {
		t.Errorf("reasoning_content = %q, want because", message.ReasoningContent)
	}
	if len(message.Annotations) != 1 {
		t.Fatalf("annotations = %v, want one entry", message.Annotations)
	}
	annotation, ok := message.Annotations[0].(map[string]any)
	if !ok || annotation["url"] != "https://example.test/doc" {
		t.Errorf("annotation not preserved: %v", message.Annotations[0])
	}

	encoded, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	encodedText := string(encoded)
	for _, want := range []string{`"reasoning_content":"because"`, `"url":"https://example.test/doc"`} {
		if !strings.Contains(encodedText, want) {
			t.Errorf("marshaled message is missing %s: %s", want, encodedText)
		}
	}
	if strings.Contains(encodedText, "unknown") || strings.Contains(encodedText, "provider_specific_fields") {
		t.Errorf("unknown fields were not dropped: %s", encodedText)
	}
}
