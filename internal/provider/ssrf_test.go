package provider

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testChatRequest() ChatRequest {
	return ChatRequest{Model: "gpt-test", Messages: []ChatMessage{{Role: "user", Content: "hi"}}}
}

func TestProviderRefusesRedirects(t *testing.T) {
	var redirectedHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectedHits.Add(1)
		_, _ = w.Write([]byte(`{"id":"leak","choices":[]}`))
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	p := NewOpenAICompatible(OpenAICompatibleOptions{
		Name:     "redirecting",
		BaseURL:  origin.URL,
		Timeout:  time.Second,
		ChatPath: "/chat/completions",
	})
	_, err := p.Send(context.Background(), testChatRequest())
	if err == nil || !errors.Is(err, ErrRedirectNotAllowed) {
		t.Fatalf("error = %v, want %v", err, ErrRedirectNotAllowed)
	}
	if got := redirectedHits.Load(); got != 0 {
		t.Fatalf("redirect target was contacted %d times, want 0", got)
	}
}

func TestProviderBlocksDNSResolutionToLoopback(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"id":"local","choices":[]}`))
	}))
	defer srv.Close()

	restore := stubLookup(t, map[string]string{"rebind.test": "127.0.0.1"})
	defer restore()

	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	p := NewOpenAICompatible(OpenAICompatibleOptions{
		Name:     "rebinding",
		BaseURL:  "http://rebind.test:" + port,
		Timeout:  time.Second,
		ChatPath: "/chat/completions",
	})
	_, err = p.Send(context.Background(), testChatRequest())
	if err == nil || !errors.Is(err, ErrBlockedEndpoint) {
		t.Fatalf("error = %v, want %v", err, ErrBlockedEndpoint)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("loopback upstream was contacted %d times, want 0", got)
	}
}

func TestProviderAllowPrivateDialsResolvedAddress(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"local","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer srv.Close()

	restore := stubLookup(t, map[string]string{"private.llm.test": "127.0.0.1"})
	defer restore()

	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	p := NewOpenAICompatible(OpenAICompatibleOptions{
		Name:         "private",
		BaseURL:      "http://private.llm.test:" + port,
		Timeout:      2 * time.Second,
		ChatPath:     "/chat/completions",
		AllowPrivate: true,
	})
	resp, err := p.Send(context.Background(), testChatRequest())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if resp.ID != "local" {
		t.Fatalf("response id = %q, want local", resp.ID)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("private upstream hits = %d, want 1", got)
	}
}

func TestProviderAlwaysBlocksMetadataAddresses(t *testing.T) {
	cases := []string{"169.254.169.254", "100.100.100.200"}
	for _, host := range cases {
		t.Run(host, func(t *testing.T) {
			p := NewOpenAICompatible(OpenAICompatibleOptions{
				Name:         "metadata",
				BaseURL:      "http://" + host + ":" + strconv.Itoa(80),
				Timeout:      200 * time.Millisecond,
				ChatPath:     "/chat/completions",
				AllowPrivate: true,
			})
			_, err := p.Send(context.Background(), testChatRequest())
			if err == nil || !errors.Is(err, ErrBlockedEndpoint) {
				t.Fatalf("error = %v, want %v", err, ErrBlockedEndpoint)
			}
		})
	}
}

// stubLookup replaces the resolver for the duration of a test. Provider tests
// in this package do not run in parallel, so a package variable is safe.
func stubLookup(t *testing.T, hosts map[string]string) func() {
	t.Helper()
	previous := providerLookupIP
	providerLookupIP = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if ip, ok := hosts[host]; ok {
			return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
		}
		return previous(ctx, host)
	}
	return func() { providerLookupIP = previous }
}
