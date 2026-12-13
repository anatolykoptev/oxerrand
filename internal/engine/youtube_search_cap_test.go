package engine

// youtube_search_cap_test.go — daily search-cap correctness tests.
//
// Reuses setupMiniRedis from brave_api_cap_test.go (same package engine).
// YouTubeSearchCheckAndIncrement shares braveAPIRedisClient — the test wires
// it the same way the Brave tests do.
//
// Falsification contracts:
//   TestYouTubeSearchCapUnderLimit:       returns false when impl patched to always-false → RED
//   TestYouTubeSearchCapAtLimit:          returns true when cap check removed → RED
//   TestYouTubeSearchCapRedisDown:        returns true when error handling removed → RED
//   TestYouTubeSearchCapRedisNil:         panics or returns true when nil guard removed → RED
//   TestYouTubeSearchCapUnlimited:        returns false when 0-limit guard removed → RED
//   TestYouTubeSearchCapFirstCallSetsExpiry: TTL not set → key never expires → RED (day boundary)
//   TestYouTubeSearchCapDailyBucket:      same key for different Pacific days → daily reset broken → RED
//   TestYouTubeSearchCapKey_PacificTZ:    UTC-midnight straddle produces same key → quota 2x overshoot → RED
//   TestYouTubeSearchCapReason:           capReached missing → metric conflation cap vs redis_down → RED

import (
	"context"
	"testing"
	"time"
)

// TestYouTubeSearchCapUnderLimit: under daily budget → allowed=true, counter incremented.
// Falsified: YouTubeSearchCheckAndIncrement patched to return false → test asserts true → RED.
func TestYouTubeSearchCapUnderLimit(t *testing.T) {
	_, cleanup := setupMiniRedis(t)
	defer cleanup()

	allowed, _ := YouTubeSearchCheckAndIncrement(context.Background(), 90)
	if !allowed {
		t.Fatal("expected allowed=true when under daily limit, got false")
	}

	// Counter must be 1 after the first allowed call.
	key := youtubeSearchCapKey(time.Now())
	val, err := braveAPIRedisClient.Get(context.Background(), key).Int64()
	if err != nil {
		t.Fatalf("GET after incr: %v", err)
	}
	if val != 1 {
		t.Errorf("counter = %d, want 1", val)
	}
}

// TestYouTubeSearchCapAtLimit: pre-seed 90 → 91st INCR gives newVal=91>90 → allowed=false.
// INCR-first semantics: counter IS incremented (to 91) even on cap-reject — gate stays correct.
// Falsified: removing the limit check → returns true at cap → RED.
func TestYouTubeSearchCapAtLimit(t *testing.T) {
	mr, cleanup := setupMiniRedis(t)
	defer cleanup()

	// Pre-seed counter at the daily cap (90 searches already done).
	key := youtubeSearchCapKey(time.Now())
	mr.Set(key, "90")

	allowed, capReached := YouTubeSearchCheckAndIncrement(context.Background(), 90)
	if allowed {
		t.Fatal("expected allowed=false when at daily cap (90/90), got true — 91st call must be blocked")
	}
	if !capReached {
		t.Fatal("expected capReached=true when limit exceeded, got false")
	}

	// INCR-first: counter is now 91 (real attempt count), not 90 (no-incr on reject).
	// Gate is still correct: newVal=91 > limit=90 → blocked.
	val, _ := braveAPIRedisClient.Get(context.Background(), key).Int64()
	if val != 91 {
		t.Errorf("counter = %d, want 91 (INCR-first: 91st attempt pushes counter to 91>90 → blocked)", val)
	}
}

// TestYouTubeSearchCapRedisDown: Redis unavailable → allowed=false, capReached=false (fail-closed, redis_down).
// Falsified: removing error check → returns true on Redis error → RED.
func TestYouTubeSearchCapRedisDown(t *testing.T) {
	mr, cleanup := setupMiniRedis(t)
	defer cleanup()

	// Shut down miniredis to simulate Redis connection failure.
	mr.Close()

	allowed, capReached := YouTubeSearchCheckAndIncrement(context.Background(), 90)
	if allowed {
		t.Fatal("expected allowed=false when Redis is down (fail-closed), got true")
	}
	if capReached {
		t.Fatal("expected capReached=false on Redis-down (redis_down, not cap_reached), got true")
	}
}

// TestYouTubeSearchCapRedisNil: nil client → fail-closed (never panics, returns false, false).
// Falsified: removing nil-client guard → panic or wrong return → RED.
func TestYouTubeSearchCapRedisNil(t *testing.T) {
	origClient := braveAPIRedisClient
	braveAPIRedisClient = nil
	defer func() { braveAPIRedisClient = origClient }()

	allowed, capReached := YouTubeSearchCheckAndIncrement(context.Background(), 90)
	if allowed {
		t.Fatal("expected allowed=false when braveAPIRedisClient=nil, got true")
	}
	if capReached {
		t.Fatal("expected capReached=false on nil Redis (redis_down, not cap_reached), got true")
	}
}

// TestYouTubeSearchCapUnlimited: limit=0 → always allowed when Redis is up.
// Falsified: removing 0-limit bypass → compare against 0 fails for any count → RED.
func TestYouTubeSearchCapUnlimited(t *testing.T) {
	mr, cleanup := setupMiniRedis(t)
	defer cleanup()

	// Pre-seed a large counter to confirm 0-limit means truly unlimited.
	key := youtubeSearchCapKey(time.Now())
	mr.Set(key, "999999")

	allowed, _ := YouTubeSearchCheckAndIncrement(context.Background(), 0) // 0 = unlimited
	if !allowed {
		t.Fatal("expected allowed=true for limit=0 (unlimited), got false")
	}
}

// TestYouTubeSearchCapFirstCallSetsExpiry: first INCR must set a 24h TTL.
// Falsified: removing Expire call → key persists across days → daily reset broken → RED.
func TestYouTubeSearchCapFirstCallSetsExpiry(t *testing.T) {
	_, cleanup := setupMiniRedis(t)
	defer cleanup()

	_, _ = YouTubeSearchCheckAndIncrement(context.Background(), 90)

	key := youtubeSearchCapKey(time.Now())
	ttl, err := braveAPIRedisClient.TTL(context.Background(), key).Result()
	if err != nil {
		t.Fatalf("TTL: %v", err)
	}
	// Expiry must be set (positive).
	if ttl <= 0 {
		t.Errorf("expected positive TTL after first INCR, got %v", ttl)
	}
	// At least 23h must remain (allow 1h slack for any test-timing drift).
	const minExpected = 23 * time.Hour
	if ttl < minExpected {
		t.Errorf("TTL %v < %v (expected ~24h for daily reset)", ttl, minExpected)
	}
}

// TestYouTubeSearchCapDailyBucket: different Pacific calendar days → different Redis keys (daily rotation).
// Same Pacific calendar day → same key (within-day idempotency).
// Falsified: using monthly bucket (YYYY-MM) → day1 and day2 of same month share the same key → RED.
//
// Time selection: June 2026 uses PDT (UTC-7), so Pacific midnight = 07:00 UTC.
// All chosen UTC times fall within distinct Pacific calendar days to avoid confusion.
func TestYouTubeSearchCapDailyBucket(t *testing.T) {
	// Pacific: 2026-06-25 08:00 PDT (UTC 15:00 Jun 25)
	day1 := time.Date(2026, 6, 25, 15, 0, 0, 0, time.UTC)
	// Pacific: 2026-06-26 08:00 PDT (UTC 15:00 Jun 26)
	day2 := time.Date(2026, 6, 26, 15, 0, 0, 0, time.UTC)
	// Pacific: 2026-06-25 15:00 PDT (UTC 22:00 Jun 25) — still same Pacific day as day1
	sameDay := time.Date(2026, 6, 25, 22, 0, 0, 0, time.UTC)

	key1 := youtubeSearchCapKey(day1)
	key2 := youtubeSearchCapKey(day2)
	keySameDay := youtubeSearchCapKey(sameDay)

	if key1 == key2 {
		t.Errorf("expected different keys for day1=%v and day2=%v, got same key %q", day1, day2, key1)
	}
	if key1 != keySameDay {
		t.Errorf("expected same key within the same Pacific calendar day: day1=%q sameDay=%q", key1, keySameDay)
	}
}

// TestYouTubeSearchCapKey_PacificTZ: bucket key must follow Pacific midnight, not UTC midnight.
// YouTube Data API v3 quota resets at Pacific midnight (Google documented).
// Falsified: using time.Now() UTC bucket → UTC-straddle times get same key → quota 2x overshoot → RED.
//
// In PDT (UTC-7, June 2026):
//
//	2026-06-26 06:59 UTC = 2026-06-25 23:59 PDT → quota day is Pacific June 25
//	2026-06-26 07:01 UTC = 2026-06-26 00:01 PDT → quota day is Pacific June 26
//
// Both are "June 26" in UTC, so UTC bucketing produces the SAME key for both —
// the cap resets 7h too early, allowing up to 2× the quota limit in one Google quota day.
func TestYouTubeSearchCapKey_PacificTZ(t *testing.T) {
	// 2026-06-26 06:59 UTC = 2026-06-25 23:59 PDT — still Pacific June 25
	beforePacificMidnight := time.Date(2026, 6, 26, 6, 59, 0, 0, time.UTC)
	// 2026-06-26 07:01 UTC = 2026-06-26 00:01 PDT — already Pacific June 26
	afterPacificMidnight := time.Date(2026, 6, 26, 7, 1, 0, 0, time.UTC)

	keyBefore := youtubeSearchCapKey(beforePacificMidnight)
	keyAfter := youtubeSearchCapKey(afterPacificMidnight)

	const wantBefore = "youtube:search:count:2026-06-25"
	const wantAfter = "youtube:search:count:2026-06-26"

	if keyBefore != wantBefore {
		t.Errorf("before Pacific midnight (UTC %v): got key %q, want %q\n"+
			"UTC bucketing gives wrong June 26 key → quota overshoot",
			beforePacificMidnight, keyBefore, wantBefore)
	}
	if keyAfter != wantAfter {
		t.Errorf("after Pacific midnight (UTC %v): got key %q, want %q",
			afterPacificMidnight, keyAfter, wantAfter)
	}
	if keyBefore == keyAfter {
		t.Errorf("straddle-midnight UTC times must produce different Pacific-day keys: both got %q", keyBefore)
	}
}

// TestYouTubeSearchCapReason: distinguish cap_reached vs redis_down so the metric is not conflated.
// Falsified: capReached always false (or always true) → caller cannot split metric → RED.
func TestYouTubeSearchCapReason(t *testing.T) {
	t.Run("cap_reached returns capReached=true", func(t *testing.T) {
		mr, cleanup := setupMiniRedis(t)
		defer cleanup()

		// Pre-seed counter at limit so next INCR → newVal=91>90 → cap_reached.
		key := youtubeSearchCapKey(time.Now())
		mr.Set(key, "90")

		allowed, capReached := YouTubeSearchCheckAndIncrement(context.Background(), 90)
		if allowed {
			t.Fatal("expected allowed=false at cap, got true")
		}
		if !capReached {
			t.Fatal("expected capReached=true (limit exceeded), got false — cannot emit reason=cap_reached metric")
		}
	})

	t.Run("redis_down returns capReached=false", func(t *testing.T) {
		mr, cleanup := setupMiniRedis(t)
		defer cleanup()

		mr.Close() // simulate Redis unavailability

		allowed, capReached := YouTubeSearchCheckAndIncrement(context.Background(), 90)
		if allowed {
			t.Fatal("expected allowed=false when Redis down, got true")
		}
		if capReached {
			t.Fatal("expected capReached=false (Redis down, not cap), got true — metric would blame quota not infra")
		}
	})
}
