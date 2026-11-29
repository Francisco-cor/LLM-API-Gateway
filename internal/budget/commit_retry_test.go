package budget

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/redisstore"
	"github.com/redis/go-redis/v9"
)

type failingStore struct {
	calls int32
	err   error
}

func (s *failingStore) Active() bool { return true }

func (s *failingStore) WithClient(func(*redis.Client) error) error {
	atomic.AddInt32(&s.calls, 1)
	return s.err
}

func (s *failingStore) Calls() int { return int(atomic.LoadInt32(&s.calls)) }

func newBareReservation(t *testing.T, store redisstore.Store) *Reservation {
	t.Helper()
	mgr := NewConfiguredWithStoreOptions(true, 1000, 0, 0, nil, Options{Store: store})
	return &Reservation{
		manager:        mgr,
		tenant:         "tenant-budget",
		month:          monthKeyAt(mgr.clock()),
		id:             "reservation-under-test",
		reservedTokens: 10,
	}
}

// A timeout after the command was dispatched may have applied the charge. The
// settle-once guard makes a replay harmless, but the result is still unknown,
// so CommitWithRetry must not run the script again.
func TestCommitWithRetryStopsOnAmbiguousOutcome(t *testing.T) {
	store := &failingStore{err: context.DeadlineExceeded}
	reservation := newBareReservation(t, store)

	err := reservation.CommitWithRetry(10, 0, 3)
	if err == nil {
		t.Fatal("ambiguous commit returned nil")
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
	if !errors.Is(err, errCommitAmbiguous) {
		t.Fatalf("error = %v, want errCommitAmbiguous", err)
	}
	if got := store.Calls(); got != 1 {
		t.Fatalf("commit attempts = %d, want 1 (no retry after dispatch)", got)
	}
}

// Errors that prove the command never reached Redis are retried.
func TestCommitWithRetryRetriesPreExecutionFailures(t *testing.T) {
	store := &failingStore{err: redisstore.ErrUnavailable}
	reservation := newBareReservation(t, store)

	if err := reservation.CommitWithRetry(10, 0, 3); err == nil {
		t.Fatal("pre-execution commit error returned nil")
	}
	if got := store.Calls(); got != 3 {
		t.Fatalf("commit attempts = %d, want 3", got)
	}
}

func TestPreExecutionErrorClassification(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"store inactive", redisstore.ErrUnavailable, true},
		{"client closed", redis.ErrClosed, true},
		{"pool timeout", redis.ErrPoolTimeout, true},
		{"connection refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, true},
		{"timeout after dispatch", context.DeadlineExceeded, false},
		{"connection reset", errors.New("read tcp: connection reset by peer"), false},
		{"explicit ambiguous", errCommitAmbiguous, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isPreExecutionError(tt.err); got != tt.want {
				t.Fatalf("isPreExecutionError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
