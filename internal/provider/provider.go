package provider

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/types"
)

// Re-export types from internal/types for backward compatibility.
// New code may import internal/types directly; existing code using
// provider.ChatRequest continues to work because these are type aliases.
type ChatMessage = types.ChatMessage
type ChatRequest = types.ChatRequest
type ChatResponse = types.ChatResponse
type Choice = types.Choice
type Usage = types.Usage
type PromptTokensDetails = types.PromptTokensDetails
type CompletionTokensDetails = types.CompletionTokensDetails
type StreamChunk = types.StreamChunk
type StreamChoice = types.StreamChoice
type Tool = types.Tool
type ToolFunc = types.ToolFunc
type ResponseFormat = types.ResponseFormat
type StreamOptions = types.StreamOptions
type AudioRequest = types.AudioRequest
type ContentPart = types.ContentPart
type ImageURL = types.ImageURL
type InputAudio = types.InputAudio
type ToolCall = types.ToolCall
type ToolCallFunction = types.ToolCallFunction
type FunctionCall = types.FunctionCall
type Audio = types.Audio
type Error = types.Error
type ErrorResponse = types.ErrorResponse
type EmbeddingRequest = types.EmbeddingRequest
type EmbeddingResponse = types.EmbeddingResponse
type EmbeddingData = types.EmbeddingData
type EmbeddingUsage = types.EmbeddingUsage

// Provider is the contract every LLM backend must implement.
type Provider interface {
	Name() string
	Send(ctx context.Context, req ChatRequest) (ChatResponse, error)
	SendStream(ctx context.Context, req ChatRequest) (<-chan StreamChunk, <-chan error)
	Models() []string
	HealthCheck(ctx context.Context) error
}

// Embedder is optionally implemented by providers that support embeddings.
type Embedder interface {
	Embed(ctx context.Context, req EmbeddingRequest) (EmbeddingResponse, error)
}

// ErrNoProvider is returned when no provider is configured for a model.
var ErrNoProvider = fmt.Errorf("no provider configured")

// ProviderError carries provider-specific error context, including whether
// the gateway should attempt a fallback provider.
type ProviderError struct {
	ProviderName string
	StatusCode   int
	Message      string
	Retryable    bool
	RetryAfter   time.Duration
	// Cause preserves the transport error so callers can classify it (for
	// example, a refused redirect is not retryable).
	Cause error
}

func (e *ProviderError) Error() string {
	return fmt.Sprintf("[%s] %s (HTTP %d)", e.ProviderName, e.Message, e.StatusCode)
}

// Unwrap exposes the underlying transport error to errors.Is/As.
func (e *ProviderError) Unwrap() error { return e.Cause }

// IsRetryable reports whether err signals that another provider should be tried.
func IsRetryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pe *ProviderError
	return errors.As(err, &pe) && pe.Retryable
}

// IsNoProvider reports whether err indicates an unknown model.
func IsNoProvider(err error) bool {
	return errors.Is(err, ErrNoProvider)
}

// parseRetryAfter accepts the two RFC 9110 forms plus the fractional seconds
// some gateways emit. Anything else (including trailing garbage) is ignored
// rather than guessed at.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(v, 10, 64); err == nil {
		return retryAfterDuration(float64(seconds))
	}
	if seconds, err := strconv.ParseFloat(v, 64); err == nil {
		return retryAfterDuration(seconds)
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func retryAfterDuration(seconds float64) time.Duration {
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return 0
	}
	// Saturate instead of overflowing into a negative duration.
	maxSeconds := float64(math.MaxInt64) / float64(time.Second)
	if seconds >= maxSeconds {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(seconds * float64(time.Second))
}
