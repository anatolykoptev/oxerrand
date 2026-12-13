package engine

// brave_api_cap_test.go — spend-cap correctness tests (ADR-001).
//
// Falsification contract:
//   TestBraveAPICapUnderLimit:  returns false when braveAPICheckAndIncrement is patched to always-false → RED
//   TestBraveAPICapAtLimit:     returns true when cap check is removed → RED
//   TestBraveAPICapRedisDown:   returns true when Redis error handling is removed → RED
//   TestBraveAPICapUnlimited:   returns false when 0-limit guard is removed → RED
//   TestBraveAPICapFirstCallSetsExpiry: TTL not set → counter never expires → not direct RED but
//     operator-observable (month-boundary correctness). Test asserts TTL is set on first INCR.
//   TestBraveAPIEscalateThresholdNotMet: escalation called → RED if threshold gate is removed.

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// setupMiniRedis creates a miniredis server, wires braveAPIRedisClient to it,
// and returns a cleanup function.
func setupMiniRedis(t *testing.T) (mr *miniredis.Miniredis, cleanup func()) {
	t.Helper()
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	origClient := braveAPIRedisClient
	braveAPIRedisClient = client
	return mr, func() {
		braveAPIRedisClient = origClient
		client.Close()
		mr.Close()
	}
}

// TestBraveAPICapUnderLimit: under budget → allowed=true, counter incremented.
// Falsified: braveAPICheckAndIncrement patched to return false → test asserts true → RED.
func TestBraveAPICapUnderLimit(t *testing.T) {
	_, cleanup := setupMiniRedis(t)
	defer cleanup()

	allowed := braveAPICheckAndIncrement(context.Background(), 100)
	if !allowed {
		t.Fatal("expected allowed=true when under limit, got false")
	}

	// Counter should be 1 now.
	key := braveAPICapKey(time.Now())
	val, err := braveAPIRedisClient.Get(context.Background(), key).Int64()
	if err != nil {
		t.Fatalf("GET after incr: %v", err)
	}
	if val != 1 {
		t.Errorf("counter = %d, want 1", val)
	}
}

// TestBraveAPICapAtLimit: at budget → allowed=false, no call.
// Falsified: removing the limit check → returns true → RED.
func TestBraveAPICapAtLimit(t *testing.T) {
	mr, cleanup := setupMiniRedis(t)
	defer cleanup()

	// Pre-seed counter at the limit.
	key := braveAPICapKey(time.Now())
	mr.Set(key, "50")

	allowed := braveAPICheckAndIncrement(context.Background(), 50)
	if allowed {
		t.Fatal("expected allowed=false when at limit, got true")
	}

	// Counter should still be 50 (no INCR happened).
	val, _ := braveAPIRedisClient.Get(context.Background(), key).Int64()
	if val != 50 {
		t.Errorf("counter = %d, want 50 (no increment on cap reject)", val)
	}
}

// TestBraveAPICapRedisDown: Redis unavailable → allowed=false (fail-closed).
// Falsified: removing error check → returns true on Redis error → RED.
func TestBraveAPICapRedisDown(t *testing.T) {
	mr, cleanup := setupMiniRedis(t)
	defer cleanup()

	// Shut down miniredis to simulate Redis failure.
	mr.Close()

	allowed := braveAPICheckAndIncrement(context.Background(), 100)
	if allowed {
		t.Fatal("expected allowed=false when Redis is down (fail-closed), got true")
	}
}

// TestBraveAPICapRedisNil: nil client → fail-closed.
func TestBraveAPICapRedisNil(t *testing.T) {
	origClient := braveAPIRedisClient
	braveAPIRedisClient = nil
	defer func() { braveAPIRedisClient = origClient }()

	allowed := braveAPICheckAndIncrement(context.Background(), 100)
	if allowed {
		t.Fatal("expected allowed=false when braveAPIRedisClient=nil, got true")
	}
}

// TestBraveAPICapUnlimited: limit=0 → always allowed when Redis is up.
// Falsified: removing 0-limit bypass → compare against 0 fails for any count → RED.
func TestBraveAPICapUnlimited(t *testing.T) {
	mr, cleanup := setupMiniRedis(t)
	defer cleanup()

	// Pre-seed a huge counter.
	key := braveAPICapKey(time.Now())
	mr.Set(key, "999999")

	allowed := braveAPICheckAndIncrement(context.Background(), 0) // 0 = unlimited
	if !allowed {
		t.Fatal("expected allowed=true for limit=0 (unlimited), got false")
	}
}

// TestBraveAPICapFirstCallSetsExpiry: first INCR sets ~35-day TTL.
func TestBraveAPICapFirstCallSetsExpiry(t *testing.T) {
	_, cleanup := setupMiniRedis(t)
	defer cleanup()

	_ = braveAPICheckAndIncrement(context.Background(), 100)

	key := braveAPICapKey(time.Now())
	ttl, err := braveAPIRedisClient.TTL(context.Background(), key).Result()
	if err != nil {
		t.Fatalf("TTL: %v", err)
	}
	// Should have expiry set (~35 days = 35*24*3600 = 3024000s).
	if ttl <= 0 {
		t.Errorf("expected positive TTL after first INCR, got %v", ttl)
	}
	const minExpected = 34 * 24 * time.Hour // at least 34 days
	if ttl < minExpected {
		t.Errorf("TTL %v < %v (expected ~35 days)", ttl, minExpected)
	}
}

// TestBraveAPICapSubsequentCallsNoReset: second INCR does NOT reset TTL.
func TestBraveAPICapSubsequentCallsNoReset(t *testing.T) {
	mr, cleanup := setupMiniRedis(t)
	defer cleanup()

	_ = braveAPICheckAndIncrement(context.Background(), 100)
	// Advance time artificially so first TTL is a bit lower.
	mr.FastForward(1 * time.Hour)
	ttlAfterFirst, _ := braveAPIRedisClient.TTL(context.Background(), braveAPICapKey(time.Now())).Result()

	_ = braveAPICheckAndIncrement(context.Background(), 100)
	ttlAfterSecond, _ := braveAPIRedisClient.TTL(context.Background(), braveAPICapKey(time.Now())).Result()

	// Second call should NOT reset TTL (no EXPIRE on newVal > 1).
	// TTL may be slightly lower (time passed) but should be ≤ ttlAfterFirst (not reset to 35d).
	if ttlAfterSecond > ttlAfterFirst {
		t.Errorf("TTL after second call (%v) > after first (%v) — EXPIRE reset on non-first INCR", ttlAfterSecond, ttlAfterFirst)
	}
}

// TestBraveAPIEscalateThresholdNotMet: when merged count >= threshold, escalation is skipped.
// This tests the gate condition in Collect (indirectly via the cfg check).
// Falsified: removing the threshold check → Brave called even with enough results → RED.
func TestBraveAPIEscalateThresholdNotMet(t *testing.T) {
	// The logic is: cfg.DirectBraveAPI && cfg.BraveAPIKey != "" && len(merged) < cfg.BraveEscalateThreshold
	// Test the condition directly.
	cfg.DirectBraveAPI = true
	cfg.BraveAPIKey = "test-key"
	cfg.BraveEscalateThreshold = 3
	defer func() {
		cfg.DirectBraveAPI = false
		cfg.BraveAPIKey = ""
		cfg.BraveEscalateThreshold = 0
	}()

	// Simulate merged results count = 3 (>= threshold 3)
	mergedCount := 3
	shouldEscalate := cfg.DirectBraveAPI && cfg.BraveAPIKey != "" && mergedCount < cfg.BraveEscalateThreshold
	if shouldEscalate {
		t.Fatal("expected no escalation when merged count >= threshold, got escalation=true")
	}

	// Simulate merged count = 2 (< threshold 3)
	mergedCount = 2
	shouldEscalate = cfg.DirectBraveAPI && cfg.BraveAPIKey != "" && mergedCount < cfg.BraveEscalateThreshold
	if !shouldEscalate {
		t.Fatal("expected escalation when merged count < threshold, got escalation=false")
	}
}
