//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/idempotency"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/redisstore"
	"github.com/redis/go-redis/v9"
)

// Two managers sharing Redis model two gateway replicas. The in-flight lock
// must prevent the second replica from calling the provider, and the completed
// response must be replayable from Redis even when the local store is empty.
func TestIdempotencyRedisCrossReplica(t *testing.T) {
	client := newRedisClient(t)
	store := redisstore.NewStatic(client)
	cfg := idempotency.Defaults()
	cfg.WaitTimeout = 150 * time.Millisecond

	replicaA := idempotency.New(cfg, store)
	replicaB := idempotency.New(cfg, store)

	key := idempotency.Key("tenant-a", "/v1/chat/completions", fmt.Sprintf("itest-%d", time.Now().UnixNano()))
	fingerprint := idempotency.Fingerprint([]byte(`{"model":"gpt-4o"}`))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = client.Del(ctx, "gw:idempotency:data:"+key, "gw:idempotency:lock:"+key).Err()
	})

	ctx := context.Background()
	reservation, outcome, _ := replicaA.Begin(ctx, key, fingerprint)
	if outcome != idempotency.Proceed {
		t.Fatalf("replica A begin = %v, want Proceed", outcome)
	}

	if _, outcome, _ := replicaB.Begin(ctx, key, fingerprint); outcome != idempotency.InProgress {
		t.Fatalf("replica B begin = %v, want InProgress while A owns the lock", outcome)
	}

	reservation.Complete(ctx, idempotency.Entry{Status: 200, Body: []byte(`{"ok":true}`)})

	_, outcome, entry := replicaB.Begin(ctx, key, fingerprint)
	if outcome != idempotency.Replay {
		t.Fatalf("replica B replay = %v, want Replay", outcome)
	}
	if entry.Status != 200 || string(entry.Body) != `{"ok":true}` {
		t.Fatalf("replayed entry = %+v", entry)
	}

	if _, outcome, _ := replicaB.Begin(ctx, key, "different-body"); outcome != idempotency.Conflict {
		t.Fatalf("different body = %v, want Conflict", outcome)
	}
}

// A request that outlives LockTTL must keep its lease: the heartbeat renews it
// so a second replica cannot start a duplicate provider call.
func TestIdempotencyLeaseHeartbeatCoversLongRequests(t *testing.T) {
	client := newRedisClient(t)
	store := redisstore.NewStatic(client)
	cfg := idempotency.Defaults()
	cfg.LockTTL = 100 * time.Millisecond
	cfg.WaitTimeout = 100 * time.Millisecond

	replicaA := idempotency.New(cfg, store)
	replicaB := idempotency.New(cfg, store)

	key := idempotency.Key("tenant-heartbeat", "/v1/chat/completions", fmt.Sprintf("itest-hb-%d", time.Now().UnixNano()))
	fingerprint := idempotency.Fingerprint([]byte(`{"model":"gpt-4o","prompt":"slow"}`))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = client.Del(ctx, "gw:idempotency:data:"+key, "gw:idempotency:lock:"+key).Err()
	})

	ctx := context.Background()
	leader, outcome, _ := replicaA.Begin(ctx, key, fingerprint)
	if outcome != idempotency.Proceed {
		t.Fatalf("leader begin = %v, want Proceed", outcome)
	}
	// Hold the request well past the 100 ms lease. Without renewal the lock
	// would be gone by now.
	time.Sleep(400 * time.Millisecond)

	second, outcome, _ := replicaB.Begin(ctx, key, fingerprint)
	if second != nil {
		second.Abort()
	}
	if outcome != idempotency.InProgress {
		t.Fatalf("second replica begin = %v, want InProgress while the lease is renewed", outcome)
	}

	leader.Complete(ctx, idempotency.Entry{Status: 200, Body: []byte(`{"ok":true}`)})
	if _, outcome, entry := replicaB.Begin(ctx, key, fingerprint); outcome != idempotency.Replay || entry.Status != 200 {
		t.Fatalf("replica B after complete = %v %+v, want Replay/200", outcome, entry)
	}
}

// A response stored between the initial lookup and SETNX must be replayed, not
// re-executed: the recheck after acquiring the lock closes that race.
func TestIdempotencyReplaysEntryStoredAfterSetNX(t *testing.T) {
	client := newRedisClient(t)
	key := idempotency.Key("tenant-recheck", "/v1/chat/completions", fmt.Sprintf("itest-recheck-%d", time.Now().UnixNano()))
	fingerprint := idempotency.Fingerprint([]byte(`{"model":"gpt-4o"}`))
	payload, err := json.Marshal(idempotency.Entry{
		Fingerprint: fingerprint,
		Status:      201,
		Body:        []byte(`{"from":"winner"}`),
		CreatedAt:   time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = client.Del(ctx, "gw:idempotency:data:"+key, "gw:idempotency:lock:"+key).Err()
	})

	// The wrapper injects the winner's response after the SETNX call (#2),
	// i.e. after Begin's initial lookup and before its post-acquire recheck.
	store := &injectAfterCallStore{
		inner:   redisstore.NewStatic(client),
		at:      2,
		key:     key,
		payload: payload,
	}
	manager := idempotency.New(idempotency.Defaults(), store)

	ctx := context.Background()
	reservation, outcome, entry := manager.Begin(ctx, key, fingerprint)
	if reservation != nil {
		reservation.Abort()
	}
	if outcome != idempotency.Replay {
		t.Fatalf("begin = %v, want Replay from the post-SETNX recheck", outcome)
	}
	if entry.Status != 201 || string(entry.Body) != `{"from":"winner"}` {
		t.Fatalf("replayed entry = %+v", entry)
	}
	lock := client.Get(ctx, "gw:idempotency:lock:"+key).Err()
	if lock != redis.Nil {
		t.Fatalf("lock left behind after replay: %v", lock)
	}
}

// A SETNX whose reply is lost must be resolved by probing the lock token, not
// by assuming the lock was not acquired.
func TestIdempotencyResolvesAmbiguousSetNX(t *testing.T) {
	client := newRedisClient(t)
	store := redisstore.NewStatic(client)
	cfg := idempotency.Defaults()
	cfg.WaitTimeout = 100 * time.Millisecond
	key := idempotency.Key("tenant-ambiguous", "/v1/chat/completions", fmt.Sprintf("itest-ambiguous-%d", time.Now().UnixNano()))
	fingerprint := idempotency.Fingerprint([]byte(`{"model":"gpt-4o"}`))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = client.Del(ctx, "gw:idempotency:data:"+key, "gw:idempotency:lock:"+key).Err()
	})

	flaky := &failReplyAfterCallStore{inner: store, at: 2}
	replicaA := idempotency.New(cfg, flaky)
	replicaB := idempotency.New(cfg, store)

	ctx := context.Background()
	leader, outcome, _ := replicaA.Begin(ctx, key, fingerprint)
	if outcome != idempotency.Proceed || leader == nil {
		t.Fatalf("replica A begin = %v, want Proceed after resolving the lost SETNX reply", outcome)
	}
	if _, outcome, _ := replicaB.Begin(ctx, key, fingerprint); outcome != idempotency.InProgress {
		t.Fatalf("replica B begin = %v, want InProgress (A still owns the lock)", outcome)
	}
	leader.Complete(ctx, idempotency.Entry{Status: 200, Body: []byte(`{"ok":true}`)})
	if _, outcome, entry := replicaB.Begin(ctx, key, fingerprint); outcome != idempotency.Replay || entry.Status != 200 {
		t.Fatalf("replica B after complete = %v %+v, want Replay/200", outcome, entry)
	}
}

type injectAfterCallStore struct {
	inner   redisstore.Store
	at      int32
	key     string
	payload []byte
	calls   atomic.Int32
}

func (s *injectAfterCallStore) Active() bool { return true }

func (s *injectAfterCallStore) WithClient(fn func(*redis.Client) error) error {
	calls := s.calls.Add(1)
	err := s.inner.WithClient(fn)
	if calls == s.at {
		_ = s.inner.WithClient(func(client *redis.Client) error {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			return client.Set(ctx, "gw:idempotency:data:"+s.key, s.payload, time.Minute).Err()
		})
	}
	return err
}

type failReplyAfterCallStore struct {
	inner redisstore.Store
	at    int32
	calls atomic.Int32
}

func (s *failReplyAfterCallStore) Active() bool { return true }

func (s *failReplyAfterCallStore) WithClient(fn func(*redis.Client) error) error {
	calls := s.calls.Add(1)
	if err := s.inner.WithClient(fn); err != nil {
		return err
	}
	if calls == s.at {
		return context.DeadlineExceeded
	}
	return nil
}
