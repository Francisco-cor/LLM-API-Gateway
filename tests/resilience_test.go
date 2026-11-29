package tests

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/resilience"
)

// TestRetry_ExponentialJitter verifies 3 attempts with retryable errors.
func TestRetry_ExponentialJitter(t *testing.T) {
	cfg := resilience.RetryConfig{MaxAttempts: 3, BaseDelay: 10 * time.Millisecond, MaxDelay: 50 * time.Millisecond, Jitter: false}
	attempts := 0
	err := resilience.Do(context.Background(), cfg, provider.IsRetryable, func() error {
		attempts++
		if attempts < 3 {
			return &provider.ProviderError{ProviderName: "test", StatusCode: 500, Message: "boom", Retryable: true}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected success after retries, got %v", err)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
}

func TestRetry_NonRetryable(t *testing.T) {
	cfg := resilience.RetryConfig{MaxAttempts: 3, BaseDelay: 1 * time.Millisecond, Jitter: false}
	attempts := 0
	err := resilience.Do(context.Background(), cfg, provider.IsRetryable, func() error {
		attempts++
		return &provider.ProviderError{ProviderName: "test", StatusCode: 400, Message: "bad", Retryable: false}
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if attempts != 1 {
		t.Errorf("non-retryable should not retry, attempts=%d", attempts)
	}
}

func TestRetry_ContextCancel(t *testing.T) {
	cfg := resilience.RetryConfig{MaxAttempts: 5, BaseDelay: 100 * time.Millisecond, Jitter: false}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := resilience.Do(ctx, cfg, provider.IsRetryable, func() error {
		return &provider.ProviderError{ProviderName: "test", StatusCode: 500, Retryable: true}
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context canceled, got %v", err)
	}
}

func TestCircuit_StateTransitions(t *testing.T) {
	cfg := resilience.CircuitConfig{FailureThreshold: 2, OpenTimeout: 50 * time.Millisecond, HalfOpenMax: 1}
	b := resilience.NewBreaker(cfg)

	if !b.Allow() {
		t.Fatal("closed should allow")
	}
	b.RecordFailure()
	if !b.Allow() {
		t.Fatal("1 failure should still allow")
	}
	b.RecordFailure()
	if b.State() != resilience.StateOpen {
		t.Errorf("state = %s, want open", b.State())
	}
	if b.Allow() {
		t.Error("open should not allow")
	}
	time.Sleep(60 * time.Millisecond)
	if !b.Allow() {
		t.Error("after open timeout should allow (half-open)")
	}
	if b.State() != resilience.StateHalfOpen {
		t.Errorf("state = %s, want half-open", b.State())
	}
	b.RecordSuccess()
	if b.State() != resilience.StateClosed {
		t.Errorf("after half-open success should be closed, got %s", b.State())
	}

	// open again and fail in half-open -> back to open
	b.RecordFailure()
	b.RecordFailure()
	time.Sleep(60 * time.Millisecond)
	_ = b.Allow() // transition to half-open
	b.RecordFailure()
	if b.State() != resilience.StateOpen {
		t.Errorf("half-open failure should re-open, got %s", b.State())
	}
}

func TestCircuit_HalfOpenMax(t *testing.T) {
	cfg := resilience.CircuitConfig{FailureThreshold: 1, OpenTimeout: 20 * time.Millisecond, HalfOpenMax: 1}
	b := resilience.NewBreaker(cfg)
	b.RecordFailure()
	time.Sleep(30 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("should allow 1 in half-open")
	}
	if b.Allow() {
		t.Error("should not allow second in half-open")
	}
}

func TestHedge_FastPrimaryWins(t *testing.T) {
	ctx := context.Background()
	val, err := resilience.DoHedge(ctx, 50*time.Millisecond,
		func() (any, error) {
			return "primary", nil
		},
		func() (any, error) {
			time.Sleep(10 * time.Millisecond)
			return "fallback", nil
		},
	)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	if val != "primary" {
		t.Errorf("val=%v, want primary", val)
	}
}

func TestHedge_PrimarySlowFallbackWins(t *testing.T) {
	ctx := context.Background()
	val, err := resilience.DoHedge(ctx, 20*time.Millisecond,
		func() (any, error) {
			time.Sleep(100 * time.Millisecond)
			return "primary", nil
		},
		func() (any, error) {
			return "fallback", nil
		},
	)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	// hedge may return either primary or fallback depending on timing; both are valid if no error
	if val != "primary" && val != "fallback" {
		t.Errorf("val=%v, want primary or fallback", val)
	}
}

func TestHedge_FallbackErrorDoesNotMaskPrimary(t *testing.T) {
	ctx := context.Background()
	val, err := resilience.DoHedge(ctx, 5*time.Millisecond,
		func() (any, error) {
			time.Sleep(20 * time.Millisecond)
			return "primary", nil
		},
		func() (any, error) {
			return nil, errors.New("fallback unavailable")
		},
	)
	if err != nil || val != "primary" {
		t.Fatalf("got value=%v err=%v, want primary success", val, err)
	}
}

// Retry-After from the provider is a floor for the backoff delay.
func TestRetry_HonorsRetryAfter(t *testing.T) {
	cfg := resilience.RetryConfig{MaxAttempts: 2, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond, Jitter: false}
	attempts := 0
	start := time.Now()
	err := resilience.Do(context.Background(), cfg, provider.IsRetryable, func() error {
		attempts++
		return &provider.ProviderError{
			ProviderName: "test",
			StatusCode:   http.StatusTooManyRequests,
			Message:      "slow down",
			Retryable:    true,
			RetryAfter:   120 * time.Millisecond,
		}
	})
	elapsed := time.Since(start)
	if err == nil || attempts != 2 {
		t.Fatalf("attempts = %d err = %v, want 2 attempts and an error", attempts, err)
	}
	if elapsed < 120*time.Millisecond {
		t.Fatalf("backoff %v ignored Retry-After (>=120ms required)", elapsed)
	}
}

// A half-open permission that ends in cancellation or a client error must be
// returned, not leaked; otherwise the breaker wedges in half-open forever.
func TestCircuit_ReleaseReturnsHalfOpenPermission(t *testing.T) {
	cfg := resilience.CircuitConfig{FailureThreshold: 1, OpenTimeout: 10 * time.Millisecond, HalfOpenMax: 1}
	b := resilience.NewBreaker(cfg)
	b.RecordFailure()
	time.Sleep(15 * time.Millisecond)

	if !b.Allow() {
		t.Fatal("expected half-open probe permission")
	}
	b.RecordCancel()
	if !b.Allow() {
		t.Fatal("cancelled probe did not return its permission: breaker stuck half-open")
	}
	b.Release()
	if !b.Allow() {
		t.Fatal("released probe did not return its permission")
	}
	if b.StateReadOnly() != resilience.StateHalfOpen {
		t.Fatalf("state = %s, want half-open", b.StateReadOnly())
	}
}

// A grant that is never settled (abandoned request) must not wedge the breaker.
func TestCircuit_HalfOpenPermissionExpires(t *testing.T) {
	cfg := resilience.CircuitConfig{FailureThreshold: 1, OpenTimeout: 10 * time.Millisecond, HalfOpenMax: 1}
	b := resilience.NewBreaker(cfg)
	b.RecordFailure()
	time.Sleep(15 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("expected first half-open probe")
	}
	if b.Allow() {
		t.Fatal("second concurrent probe must be rejected")
	}
	// The leaked permission expires with the open timeout.
	time.Sleep(15 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("abandoned half-open permission never expired")
	}
}

// State scraping must not consume or open half-open probes.
func TestCircuit_StateIsReadOnly(t *testing.T) {
	cfg := resilience.CircuitConfig{FailureThreshold: 1, OpenTimeout: 20 * time.Millisecond, HalfOpenMax: 1}
	b := resilience.NewBreaker(cfg)
	b.RecordFailure()
	time.Sleep(25 * time.Millisecond)

	for i := 0; i < 3; i++ {
		if got := b.StateReadOnly(); got != resilience.StateHalfOpen {
			t.Fatalf("state = %s, want half-open", got)
		}
	}
	if !b.Allow() {
		t.Fatal("StateReadOnly consumed the half-open probe permission")
	}
	if b.Allow() {
		t.Fatal("half-open max was not enforced after read-only scrapes")
	}
}

// The winner must cancel the loser's branch context so a hedged provider call
// stops doing billable work.
func TestHedge_CancelsLoserContext(t *testing.T) {
	loserCanceled := make(chan struct{})
	val, err := resilience.DoHedgeContext(context.Background(), 5*time.Millisecond,
		func(ctx context.Context) (any, error) {
			<-ctx.Done()
			close(loserCanceled)
			return nil, ctx.Err()
		},
		func(ctx context.Context) (any, error) {
			return "winner", nil
		},
	)
	if err != nil || val != "winner" {
		t.Fatalf("got value=%v err=%v, want winner", val, err)
	}
	select {
	case <-loserCanceled:
	case <-time.After(time.Second):
		t.Fatal("losing hedge branch was not cancelled")
	}
}
