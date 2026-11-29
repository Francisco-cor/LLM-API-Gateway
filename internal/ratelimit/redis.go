package ratelimit

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/redisstore"
	"github.com/redis/go-redis/v9"
)

// RedisLimiter implements distributed rate limiting via a Redis Lua token
// bucket. It falls back to an in-process limiter if Redis becomes unavailable.
type RedisLimiter struct {
	store    redisstore.Store
	ownStore bool
	mu       sync.RWMutex
	rate     float64
	burst    float64
	script   *redis.Script
	fallback *Limiter
	degraded atomic.Bool
}

var luaScript = redis.NewScript(`
local key = KEYS[1]
local rate = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local t = redis.call("TIME")
local now = tonumber(t[1]) + tonumber(t[2]) / 1000000
local ttl = tonumber(ARGV[4])
local requested = tonumber(ARGV[5]) or 1

local bucket = redis.call("HMGET", key, "tokens", "last_refill")
local tokens = tonumber(bucket[1])
local last_refill = tonumber(bucket[2])

if tokens == nil then
  tokens = burst
  last_refill = now
else
  local elapsed = now - last_refill
  tokens = tokens + elapsed * rate
  if tokens > burst then tokens = burst end
end

local allowed = 0
if tokens >= requested then
  tokens = tokens - requested
  allowed = 1
end

redis.call("HMSET", key, "tokens", tokens, "last_refill", now)
redis.call("EXPIRE", key, ttl)

return {allowed, tostring(tokens)}
`)

// NewRedis creates a RedisLimiter. redisURL e.g. "redis://localhost:6379/0".
func NewRedis(redisURL string, requestsPerMinute, burst int) (*RedisLimiter, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	client := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return &RedisLimiter{
		store:    redisstore.NewStatic(client),
		ownStore: true,
		rate:     float64(requestsPerMinute) / 60.0,
		burst:    float64(burst),
		script:   luaScript,
		fallback: New(requestsPerMinute, burst),
	}, nil
}

// Allow reports whether key may proceed (atomic Lua).
func (r *RedisLimiter) Allow(key string) bool {
	return r.AllowN(key, 1)
}

func (r *RedisLimiter) AllowN(key string, n int) bool {
	r.mu.RLock()
	rpm := int(math.Round(r.rate * 60))
	burst := int(math.Round(r.burst))
	r.mu.RUnlock()
	return r.AllowWithLimits(key, n, rpm, burst)
}

// AllowWithLimits performs one atomic Redis operation for the requested token
// count, unlike the old sequential AllowN implementation.
func (r *RedisLimiter) AllowWithLimits(key string, n, requestsPerMinute, burst int) bool {
	allowed, _, _ := r.AllowWithLimitsInfo(key, n, requestsPerMinute, burst)
	return allowed
}

// AllowWithLimitsInfo is AllowWithLimits with the bucket state returned by the
// Lua script. The script returns the fractional token count so the reset hint
// does not need a second round trip.
func (r *RedisLimiter) AllowWithLimitsInfo(key string, n, requestsPerMinute, burst int) (bool, int, time.Duration) {
	if n <= 0 {
		n = 1
	}
	if requestsPerMinute <= 0 || burst <= 0 || len(key) > MaxIdentityBytes {
		return false, 0, time.Second
	}
	rate := float64(requestsPerMinute) / 60.0
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var res interface{}
	var err error
	if r.store == nil {
		err = redisstore.ErrUnavailable
	} else {
		err = r.store.WithClient(func(client *redis.Client) error {
			var err error
			res, err = r.script.Run(ctx, client, []string{"ratelimit:" + limitKey(key, requestsPerMinute, burst)}, rate, float64(burst), float64(time.Now().UnixNano())/1e9, 600, n).Result()
			return err
		})
	}
	if err != nil {
		// Preserve availability while retaining local protection during a Redis
		// outage. The next successful Redis operation leaves degraded mode.
		r.degraded.Store(true)
		return r.fallback.AllowWithLimitsInfo(key, n, requestsPerMinute, burst)
	}
	r.degraded.Store(false)
	if arr, ok := res.([]interface{}); ok && len(arr) >= 2 {
		allowed, ok := luaInt(arr[0])
		if !ok {
			r.degraded.Store(true)
			return r.fallback.AllowWithLimitsInfo(key, n, requestsPerMinute, burst)
		}
		tokens, _ := luaFloat(arr[1])
		return allowed == 1, int(math.Floor(tokens)), waitForToken(tokens, rate)
	}
	r.degraded.Store(true)
	return r.fallback.AllowWithLimitsInfo(key, n, requestsPerMinute, burst)
}

func luaInt(value interface{}) (int64, bool) {
	switch v := value.(type) {
	case int64:
		return v, true
	case string:
		parsed, err := strconv.ParseInt(v, 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func luaFloat(value interface{}) (float64, bool) {
	switch v := value.(type) {
	case int64:
		return float64(v), true
	case string:
		parsed, err := strconv.ParseFloat(v, 64)
		return parsed, err == nil
	case float64:
		return v, true
	default:
		return 0, false
	}
}

// GetLimits returns the default bucket limits, which hot reload keeps current.
func (r *RedisLimiter) GetLimits() (int, int) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return int(math.Round(r.rate * 60)), int(math.Round(r.burst))
}

// NewRedisWithStore creates a Redis limiter using a shared, replaceable Redis
// store. The store is allowed to have no active connection; requests then use
// the local fallback until the store is connected.
func NewRedisWithStore(store redisstore.Store, requestsPerMinute, burst int) *RedisLimiter {
	return &RedisLimiter{
		store:    store,
		rate:     float64(requestsPerMinute) / 60.0,
		burst:    float64(burst),
		script:   luaScript,
		fallback: New(requestsPerMinute, burst),
	}
}

// RetryAfter approximates; Redis Lua returns tokens, but we estimate 1/rate.
func (r *RedisLimiter) RetryAfter(key string) time.Duration {
	r.mu.RLock()
	rpm := int(math.Round(r.rate * 60))
	burst := int(math.Round(r.burst))
	r.mu.RUnlock()
	return r.RetryAfterWithLimits(key, rpm, burst)
}

func (r *RedisLimiter) RetryAfterWithLimits(key string, requestsPerMinute, burst int) time.Duration {
	if requestsPerMinute <= 0 || len(key) > MaxIdentityBytes {
		return time.Second
	}
	if r.degraded.Load() {
		return r.fallback.RetryAfterWithLimits(key, requestsPerMinute, burst)
	}
	return time.Duration((60 / float64(requestsPerMinute)) * float64(time.Second))
}

// UpdateLimits changes the default Redis bucket settings for future requests.
func (r *RedisLimiter) UpdateLimits(requestsPerMinute, burst int) {
	if requestsPerMinute <= 0 || burst <= 0 {
		return
	}
	r.mu.Lock()
	r.rate = float64(requestsPerMinute) / 60.0
	r.burst = float64(burst)
	r.mu.Unlock()
	r.fallback.UpdateLimits(requestsPerMinute, burst)
}

// Close releases redis client.
func (r *RedisLimiter) Close() error {
	if r.fallback != nil {
		_ = r.fallback.Close()
	}
	if r.ownStore {
		if closer, ok := r.store.(interface{ Close() error }); ok {
			return closer.Close()
		}
	}
	return nil
}
