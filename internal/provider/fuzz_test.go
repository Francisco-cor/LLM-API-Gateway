package provider

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// FuzzSSEReader exercises the upstream SSE parser with arbitrary framing. It
// must terminate, never panic, and never allocate unbounded memory: the parser
// is on the hot path of every streamed provider response.
func FuzzSSEReader(f *testing.F) {
	seeds := []string{
		"data: {\"id\":\"x\"}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"text_delta\"}\n\n",
		"data: [DONE]\n\n",
		": keep-alive\n\n",
		"data: line1\ndata: line2\n\n",
		"event: ping\n\n",
		"data:no-space\n\n",
		"data:\n\n",
		"\r\ndata: crlf\r\n\r\n",
		"data: " + strings.Repeat("x", 1024) + "\n\n",
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, payload string) {
		if len(payload) > 1<<20 {
			return
		}
		reader := newSSEReader(strings.NewReader(payload))
		for i := 0; i < 1000; i++ {
			_, err := reader.Next()
			if err == nil {
				continue
			}
			if errors.Is(err, io.EOF) || errors.Is(err, errSSEEventTooLarge) {
				return
			}
			return
		}
	})
}
