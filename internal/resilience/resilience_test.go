package resilience

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRetryDoStopsOnNonRetryable(t *testing.T) {
	calls := 0
	err := Do(context.Background(), RetryConfig{MaxAttempts: 3, BaseDelay: time.Millisecond},
		func(error) bool { return false },
		func() error { calls++; return errors.New("permanent") })
	if err == nil {
		t.Fatal("expected error")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

func TestRetryDoExhaustsAttempts(t *testing.T) {
	calls := 0
	err := Do(context.Background(), RetryConfig{MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond},
		func(error) bool { return true },
		func() error { calls++; return errors.New("transient") })
	if err == nil {
		t.Fatal("expected error")
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
}

func TestRetryDoHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := Do(ctx, RetryConfig{MaxAttempts: 3, BaseDelay: time.Millisecond},
		func(error) bool { return true },
		func() error { calls++; return errors.New("transient") })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls != 0 {
		t.Fatalf("calls = %d, want 0", calls)
	}
}

func TestBreakerOpensAndRecoversAfterHalfOpen(t *testing.T) {
	b := NewBreaker(CircuitConfig{FailureThreshold: 2, OpenTimeout: 5 * time.Millisecond, HalfOpenMax: 1})
	if !b.Allow() {
		t.Fatal("closed breaker rejected request")
	}
	b.RecordFailure()
	b.RecordFailure()
	if b.StateReadOnly() != StateOpen {
		t.Fatalf("state = %v, want open", b.StateReadOnly())
	}
	if b.Allow() {
		t.Fatal("open breaker admitted request")
	}
	time.Sleep(8 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("half-open breaker rejected probe")
	}
	if b.StateReadOnly() != StateHalfOpen {
		t.Fatalf("state = %v, want half-open", b.StateReadOnly())
	}
	b.RecordSuccess()
	if b.StateReadOnly() != StateClosed {
		t.Fatalf("state = %v, want closed", b.StateReadOnly())
	}
	if !b.Allow() {
		t.Fatal("recovered breaker rejected request")
	}
}

func TestBreakerReleaseReturnsHalfOpenPermission(t *testing.T) {
	b := NewBreaker(CircuitConfig{FailureThreshold: 1, OpenTimeout: 5 * time.Millisecond, HalfOpenMax: 1})
	b.RecordFailure()
	time.Sleep(8 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("half-open probe rejected")
	}
	b.Release()
	if !b.Allow() {
		t.Fatal("released probe not reusable")
	}
	b.Release()
}
