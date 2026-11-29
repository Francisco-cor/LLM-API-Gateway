package types

import (
	"encoding/json"
	"testing"
)

// FuzzChatMessageUnmarshal ensures the tolerant wire decoder never panics and
// that accepted messages can be re-marshaled. Response decoding must not turn
// a malformed upstream payload into a gateway crash.
func FuzzChatMessageUnmarshal(f *testing.F) {
	seeds := []string{
		`{"role":"assistant","content":"hello"}`,
		`{"role":"assistant","content":[{"type":"text","text":"hi"}]}`,
		`{"role":"assistant","content":null}`,
		`{"role":"tool","tool_call_id":"call_1","content":"{}"}`,
		`{"role":"assistant","reasoning_content":"think","annotations":[{"type":"url_citation"}]}`,
		`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]}`,
		`{"role":""}`,
		`[]`,
		`null`,
		`{"content":{"unexpected":"object"}}`,
	}
	for _, seed := range seeds {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var msg ChatMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			return
		}
		if _, err := json.Marshal(msg); err != nil {
			t.Fatalf("marshal after successful unmarshal: %v", err)
		}
	})
}
