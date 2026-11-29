package ratelimit

import (
	"strconv"
	"strings"
	"testing"
)

func TestLimiterRejectsOversizedIdentity(t *testing.T) {
	limiter := New(60, 1)
	defer func() { _ = limiter.Close() }()

	oversized := strings.Repeat("x", MaxIdentityBytes+1)
	if limiter.Allow(oversized) {
		t.Fatal("oversized identity was admitted")
	}
	if got := limiter.RetryAfterWithLimits(oversized, 60, 1); got <= 0 {
		t.Fatalf("RetryAfter oversized identity = %v, want a positive retry hint", got)
	}
	if got := limiter.Tokens(oversized); got != 0 {
		t.Fatalf("Tokens oversized identity = %v, want 0", got)
	}

	atLimit := strings.Repeat("y", MaxIdentityBytes)
	if !limiter.Allow(atLimit) {
		t.Fatal("identity at MaxIdentityBytes was rejected")
	}
}

func TestLimiterCapsBucketCount(t *testing.T) {
	limiter := New(60, 1) // one admission per new bucket
	defer func() { _ = limiter.Close() }()

	allowed := 0
	for i := 0; i < maxBuckets+maxBucketsPerShard; i++ {
		if limiter.Allow("identity-" + strconv.Itoa(i)) {
			allowed++
		}
	}

	if got := limiter.bucketCount(); got > maxBuckets {
		t.Fatalf("bucket count = %d, want <= %d", got, maxBuckets)
	}
	if allowed > maxBuckets {
		t.Fatalf("admitted %d fresh identities, want <= %d buckets", allowed, maxBuckets)
	}
	// The cap must not collapse the limiter into rejecting everything.
	if allowed < maxBuckets*9/10 {
		t.Fatalf("admitted only %d of %d buckets", allowed, maxBuckets)
	}
}

func TestRedisLimiterRejectsOversizedIdentity(t *testing.T) {
	limiter := NewRedisWithStore(nil, 60, 1)
	defer func() { _ = limiter.Close() }()

	oversized := strings.Repeat("z", MaxIdentityBytes+1)
	if limiter.AllowWithLimits(oversized, 1, 60, 1) {
		t.Fatal("oversized identity was admitted by the Redis limiter")
	}
	if got := limiter.RetryAfterWithLimits(oversized, 60, 1); got <= 0 {
		t.Fatalf("RetryAfter oversized identity = %v, want a positive retry hint", got)
	}
}
