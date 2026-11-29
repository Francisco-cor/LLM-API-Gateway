package ratelimit

import (
	"hash/fnv"
	"math"
	"strconv"
	"sync"
	"time"
)

// MaxIdentityBytes bounds the rate-limit identity. Multi-tenant identities are
// tenant, model and URL-scoped strings; anything longer is not a legitimate
// key and would only grow the bucket maps and Redis keyspace.
//
// Proxy call sites still derive the identity from the wire Authorization
// header when auth is off, so a client can mint fresh buckets by varying it.
// Switching them to auth.TenantFromContext/remote host is proxy-owned follow-up
// work; the caps below bound the damage in the meantime.
const MaxIdentityBytes = 256

const (
	// maxBuckets caps the in-process bucket map per Limiter. Each of the 16
	// shards is capped independently so one hot shard cannot exhaust the map.
	maxBuckets         = 100_000
	maxBucketsPerShard = maxBuckets / 16
)

// Limiter is a per-key token bucket rate limiter with sharded mutexes (16 shards)
// and TTL expiration (10m) to avoid unbounded memory and contention.
type Limiter struct {
	shards [16]*shard
	mu     sync.RWMutex
	rate   float64
	burst  float64
	ttl    time.Duration
	stop   chan struct{}
	done   chan struct{}
	close  sync.Once
}

// Backend is the rate-limit contract used by HTTP middleware and handlers.
// Both the in-process and Redis implementations satisfy it, which keeps the
// storage choice from being silently ignored by the gateway wiring.
type Backend interface {
	Allow(key string) bool
	AllowN(key string, n int) bool
	AllowWithLimits(key string, n, requestsPerMinute, burst int) bool
	// AllowWithLimitsInfo is AllowWithLimits plus the token bucket state needed
	// for X-RateLimit-* headers: remaining whole requests and the wait until
	// one request can be admitted (zero when the bucket has capacity).
	AllowWithLimitsInfo(key string, n, requestsPerMinute, burst int) (allowed bool, remaining int, retryAfter time.Duration)
	GetLimits() (requestsPerMinute, burst int)
	RetryAfter(key string) time.Duration
	RetryAfterWithLimits(key string, requestsPerMinute, burst int) time.Duration
	UpdateLimits(requestsPerMinute, burst int)
}

type shard struct {
	mu        sync.Mutex
	buckets   map[string]*bucket
	lastEvict time.Time
}

type bucket struct {
	tokens     float64
	lastRefill time.Time
	lastSeen   time.Time
}

// New creates a Limiter allowing requestsPerMinute sustained requests per
// key, with up to burst requests allowed instantaneously.
func New(requestsPerMinute, burst int) *Limiter {
	l := &Limiter{
		rate:  float64(requestsPerMinute) / 60.0,
		burst: float64(burst),
		ttl:   10 * time.Minute,
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	for i := range l.shards {
		l.shards[i] = &shard{buckets: make(map[string]*bucket)}
	}
	go l.cleanupLoop()
	return l
}

func (l *Limiter) shardFor(key string) *shard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return l.shards[h.Sum32()%16]
}

// Allow reports whether a request for key may proceed, consuming one token
// if so.
func (l *Limiter) Allow(key string) bool {
	return l.AllowN(key, 1)
}

// AllowN consumes n tokens if available (token-aware, Fase 6).
func (l *Limiter) AllowN(key string, n int) bool {
	rpm, burst := l.GetLimits()
	return l.AllowWithLimits(key, n, rpm, burst)
}

// AllowWithLimits consumes n tokens using a per-key override. The override is
// evaluated at request time so hot-reloaded tenant/model limits take effect
// without creating a second limiter per tenant.
func (l *Limiter) AllowWithLimits(key string, n, requestsPerMinute, burst int) bool {
	allowed, _, _ := l.AllowWithLimitsInfo(key, n, requestsPerMinute, burst)
	return allowed
}

// AllowWithLimitsInfo is AllowWithLimits with the state used for response
// headers.
func (l *Limiter) AllowWithLimitsInfo(key string, n, requestsPerMinute, burst int) (bool, int, time.Duration) {
	if n <= 0 {
		n = 1
	}
	if requestsPerMinute <= 0 || burst <= 0 || len(key) > MaxIdentityBytes {
		return false, 0, time.Second
	}
	rate := float64(requestsPerMinute) / 60.0
	maxTokens := float64(burst)
	key = limitKey(key, requestsPerMinute, burst)
	sh := l.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	b := l.refillLocked(sh, key, rate, maxTokens)
	if b.tokens < float64(n) {
		return false, int(math.Floor(b.tokens)), waitForToken(b.tokens, rate)
	}
	b.tokens -= float64(n)
	return true, int(math.Floor(b.tokens)), waitForToken(b.tokens, rate)
}

// waitForToken is zero when at least one request is available and otherwise
// the time until the bucket refills to one token.
func waitForToken(tokens, rate float64) time.Duration {
	if tokens >= 1 {
		return 0
	}
	if rate <= 0 {
		return time.Second
	}
	return time.Duration((1 - tokens) / rate * float64(time.Second))
}

// UpdateLimits atomically updates rate and burst (for hot-reload via admin).
func (l *Limiter) UpdateLimits(requestsPerMinute, burst int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if requestsPerMinute > 0 {
		l.rate = float64(requestsPerMinute) / 60.0
	}
	if burst > 0 {
		l.burst = float64(burst)
	}
}

// GetLimits returns current RPM and burst.
func (l *Limiter) GetLimits() (int, int) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return int(math.Round(l.rate * 60)), int(math.Round(l.burst))
}

// SetBurstForTesting allows tests to set burst directly.
func (l *Limiter) SetBurstForTesting(burst int) {
	l.mu.Lock()
	l.burst = float64(burst)
	l.mu.Unlock()
}

// RetryAfter returns how long the caller should wait before key's bucket has
// at least one token available again.
func (l *Limiter) RetryAfter(key string) time.Duration {
	rpm, burst := l.GetLimits()
	return l.RetryAfterWithLimits(key, rpm, burst)
}

// RetryAfterWithLimits returns the wait time for one token using an override.
func (l *Limiter) RetryAfterWithLimits(key string, requestsPerMinute, burst int) time.Duration {
	if requestsPerMinute <= 0 || burst <= 0 || len(key) > MaxIdentityBytes {
		return time.Second
	}
	sh := l.shardFor(limitKey(key, requestsPerMinute, burst))
	sh.mu.Lock()
	defer sh.mu.Unlock()

	rate := float64(requestsPerMinute) / 60.0
	key = limitKey(key, requestsPerMinute, burst)
	b := l.refillLocked(sh, key, rate, float64(burst))
	if b.tokens >= 1 {
		return 0
	}
	seconds := (1 - b.tokens) / rate
	return time.Duration(seconds * float64(time.Second))
}

// Tokens returns current available tokens (for testing/metrics).
func (l *Limiter) Tokens(key string) float64 {
	if len(key) > MaxIdentityBytes {
		return 0
	}
	l.mu.RLock()
	rate := l.rate
	burst := l.burst
	rpm := int(math.Round(rate * 60))
	l.mu.RUnlock()
	key = limitKey(key, rpm, int(math.Round(burst)))
	sh := l.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	b := l.refillLocked(sh, key, rate, burst)
	return b.tokens
}

// refillLocked applies elapsed-time refill to key's bucket. Callers must hold shard mu.
func (l *Limiter) refillLocked(sh *shard, key string, rate, burst float64) *bucket {
	now := time.Now()
	b, ok := sh.buckets[key]
	if !ok {
		if len(sh.buckets) >= maxBucketsPerShard && now.Sub(sh.lastEvict) >= l.ttl/4 {
			l.evictExpiredLocked(sh, now)
			sh.lastEvict = now
		}
		if len(sh.buckets) >= maxBucketsPerShard {
			// Keep the map bounded: an unknown identity gets an empty,
			// uninserted bucket instead of a fresh full burst.
			return &bucket{tokens: 0, lastRefill: now, lastSeen: now}
		}
		b = &bucket{tokens: burst, lastRefill: now, lastSeen: now}
		sh.buckets[key] = b
		return b
	}

	elapsed := now.Sub(b.lastRefill).Seconds()
	b.tokens += elapsed * rate
	if b.tokens > burst {
		b.tokens = burst
	}
	b.lastRefill = now
	b.lastSeen = now
	return b
}

func (l *Limiter) cleanupLoop() {
	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()
	defer close(l.done)
	for {
		select {
		case <-ticker.C:
			l.cleanup()
		case <-l.stop:
			return
		}
	}
}

// Close stops the background cleanup goroutine. It is safe to call multiple
// times and prevents limiter goroutines from surviving server shutdown.
func (l *Limiter) Close() error {
	l.close.Do(func() { close(l.stop) })
	<-l.done
	return nil
}

func (l *Limiter) cleanup() {
	now := time.Now()
	for _, sh := range l.shards {
		sh.mu.Lock()
		l.evictExpiredLocked(sh, now)
		sh.mu.Unlock()
	}
}

// evictExpiredLocked drops idle buckets from one shard so a full map can still
// admit new identities. Callers must hold sh.mu.
func (l *Limiter) evictExpiredLocked(sh *shard, now time.Time) {
	cutoff := now.Add(-l.ttl)
	for k, b := range sh.buckets {
		if b.lastSeen.Before(cutoff) {
			delete(sh.buckets, k)
		}
	}
}

// bucketCount reports the live bucket count (tests and future metrics).
func (l *Limiter) bucketCount() int {
	total := 0
	for _, sh := range l.shards {
		sh.mu.Lock()
		total += len(sh.buckets)
		sh.mu.Unlock()
	}
	return total
}

// limitKey fingerprints the effective limits into the bucket key. Without
// this, changing a limit (hot reload, override, token budget) would reuse a
// bucket sized for the old limit and reject valid traffic until it refills.
func limitKey(key string, requestsPerMinute, burst int) string {
	return key + "|" + strconv.Itoa(requestsPerMinute) + "|" + strconv.Itoa(burst)
}

// EstimateTokens estimates tokens for a ChatRequest (4 chars ~ 1 token).
func EstimateTokens(messagesChars int) int {
	if messagesChars <= 0 {
		return 1
	}
	tokens := messagesChars / 4
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}
