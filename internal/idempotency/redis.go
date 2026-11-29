package idempotency

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	redisDataPrefix = "gw:idempotency:data:"
	redisLockPrefix = "gw:idempotency:lock:"
	redisTimeout    = 300 * time.Millisecond

	// minRedisLockTTL keeps the heartbeat interval short enough to renew the
	// lease several times even with a misconfigured sub-millisecond LockTTL.
	minRedisLockTTL = 100 * time.Millisecond
)

func (m *Manager) redisGet(ctx context.Context, key string) ([]byte, error) {
	if m.redis == nil {
		return nil, errRedisUnavailable
	}
	var value []byte
	err := m.redis.WithClient(func(client *redis.Client) error {
		opCtx, cancel := context.WithTimeout(ctx, redisTimeout)
		defer cancel()
		var err error
		value, err = client.Get(opCtx, redisDataPrefix+key).Bytes()
		return err
	})
	return value, err
}

func (m *Manager) redisSet(ctx context.Context, key string, value []byte, ttl time.Duration) {
	if m.redis == nil {
		return
	}
	_ = m.redis.WithClient(func(client *redis.Client) error {
		opCtx, cancel := context.WithTimeout(ctx, redisTimeout)
		defer cancel()
		return client.Set(opCtx, redisDataPrefix+key, value, ttl).Err()
	})
}

// acquireRedisLock uses SET NX so exactly one replica executes the request.
func (m *Manager) acquireRedisLock(ctx context.Context, key, token string, ttl time.Duration) (bool, error) {
	if m.redis == nil {
		return false, errRedisUnavailable
	}
	var acquired bool
	err := m.redis.WithClient(func(client *redis.Client) error {
		opCtx, cancel := context.WithTimeout(ctx, redisTimeout)
		defer cancel()
		ok, err := client.SetNX(opCtx, redisLockPrefix+key, token, ttl).Result()
		acquired = ok
		return err
	})
	return acquired, err
}

// redisKeyState is the data key and lock owner read in one round trip. It is
// used after SETNX to detect a completed response that appeared between the
// initial lookup and lock acquisition, and to resolve an ambiguous SETNX reply.
type redisKeyState struct {
	data      []byte
	dataFound bool
	lockOwner string
}

func (m *Manager) inspectRedisKey(ctx context.Context, key string) (redisKeyState, error) {
	if m.redis == nil {
		return redisKeyState{}, errRedisUnavailable
	}
	var state redisKeyState
	err := m.redis.WithClient(func(client *redis.Client) error {
		opCtx, cancel := context.WithTimeout(ctx, redisTimeout)
		defer cancel()
		values, err := client.MGet(opCtx, redisLockPrefix+key, redisDataPrefix+key).Result()
		if err != nil {
			return err
		}
		if len(values) > 0 && values[0] != nil {
			state.lockOwner = fmt.Sprint(values[0])
		}
		if len(values) > 1 && values[1] != nil {
			switch value := values[1].(type) {
			case string:
				state.data = []byte(value)
			case []byte:
				state.data = value
			}
			state.dataFound = len(state.data) > 0
		}
		return nil
	})
	return state, err
}

// renewRedisLock extends the lease only while token still owns it, so a
// request that overruns LockTTL cannot renew a successor's lock.
func (m *Manager) renewRedisLock(key, token string, ttl time.Duration) bool {
	if m.redis == nil {
		return false
	}
	const script = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("PEXPIRE", KEYS[1], ARGV[2]) end return 0`
	var renewed bool
	err := m.redis.WithClient(func(client *redis.Client) error {
		// The heartbeat outlives the client connection: a disconnected caller
		// must still keep its lease alive until Complete/Abort runs.
		opCtx, cancel := context.WithTimeout(context.Background(), redisTimeout)
		defer cancel()
		value, err := client.Eval(opCtx, script, []string{redisLockPrefix + key}, token, ttl.Milliseconds()).Int()
		renewed = value == 1
		return err
	})
	return err == nil && renewed
}

// leaseHeartbeat renews a Redis lock while its reservation is live. Stop must
// be called before releasing the lock.
type leaseHeartbeat struct {
	stop chan struct{}
	done chan struct{}
}

func (m *Manager) startLeaseHeartbeat(key, token string, ttl time.Duration) *leaseHeartbeat {
	hb := &leaseHeartbeat{stop: make(chan struct{}), done: make(chan struct{})}
	interval := ttl / 4
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	go func() {
		defer close(hb.done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hb.stop:
				return
			case <-ticker.C:
				if !m.renewRedisLock(key, token, ttl) {
					return // lock lost or Redis unavailable; release is token-checked
				}
			}
		}
	}()
	return hb
}

func (h *leaseHeartbeat) Stop() {
	if h == nil {
		return
	}
	close(h.stop)
	<-h.done
}

// releaseRedisLock only deletes the lock if it still belongs to token, so a
// leader whose lock expired cannot release a successor's lock.
func (m *Manager) releaseRedisLock(ctx context.Context, key, token string) {
	if m.redis == nil {
		return
	}
	const script = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) end return 0`
	_ = m.redis.WithClient(func(client *redis.Client) error {
		opCtx, cancel := context.WithTimeout(ctx, redisTimeout)
		defer cancel()
		return client.Eval(opCtx, script, []string{redisLockPrefix + key}, token).Err()
	})
}
