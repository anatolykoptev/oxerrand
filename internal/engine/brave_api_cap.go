package engine

// brave_api_cap.go — Redis-backed monthly spend-cap for the Brave Search API.
//
// ADR-001 invariants enforced here:
//   1. Redis cap check BEFORE call (gate runs in Collect)
//   2. Redis down → fail-closed (never returns allowed=true on error)
//   3. INCR counter happens on every call attempt (including 429s handled in go-engine)
//   4. 0 limit = unlimited
//   5. Per-second rate limiter is in go-engine's SearchBraveAPI (1 q/s)

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// braveAPIRedisClient holds the Redis connection for Brave spend tracking.
// Separate logical concern from the search-result L2 cache; same Redis server,
// same db=8 (controlled by REDIS_URL which already includes /8).
// Nil = Redis not configured → fail-closed by ADR-001 invariant 2.
var braveAPIRedisClient *redis.Client

// InitBraveAPIRedis initializes the Redis client for Brave API spend tracking.
// Called from initEngine() after engine.Init() and engine.InitCache().
// Safe to call with empty redisURL — logs and leaves client nil (fail-closed).
func InitBraveAPIRedis(redisURL string) {
	if redisURL == "" {
		slog.Info("brave_api: REDIS_URL empty, Redis cap disabled (fail-closed)")
		return
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		slog.Warn("brave_api: Redis URL parse error, cap fail-closed", slog.Any("error", err))
		return
	}
	braveAPIRedisClient = redis.NewClient(opts)
}

// braveAPICapKey returns the Redis key for the current month's counter.
// Format: brave:api:count:YYYY-MM
func braveAPICapKey(now time.Time) string {
	return fmt.Sprintf("brave:api:count:%d-%02d", now.Year(), int(now.Month()))
}

// braveAPICheckAndIncrement checks the monthly cap BEFORE calling the API.
// Returns (allowed bool).
//
// ADR-001 invariants:
//  1. Redis down → fail-closed (returns false). An outage must never amplify spend.
//  2. 0 limit = unlimited (always returns true when Redis is up).
//  3. Check→incr is NOT atomic. go-search is single-process and the 1 q/s limiter
//     in SearchBraveAPI makes concurrent Brave calls impossible; we accept the
//     theoretical over-count under this design.
//  4. Counter expires in ~35 days so the next month starts fresh automatically.
func braveAPICheckAndIncrement(ctx context.Context, monthlyLimit int) bool {
	if braveAPIRedisClient == nil {
		// ADR-001 invariant 2: Redis unavailable → fail-closed.
		slog.Debug("brave_api: Redis nil, fail-closed")
		return false
	}

	key := braveAPICapKey(time.Now())

	// Fetch current count.
	val, err := braveAPIRedisClient.Get(ctx, key).Int64()
	if err != nil && err != redis.Nil {
		// Redis GET error (timeout, connection refused, etc.) → fail-closed.
		slog.Warn("brave_api: Redis GET error, fail-closed", slog.Any("error", err))
		return false
	}
	// err == redis.Nil: key doesn't exist yet (first call this month) → val=0.
	current := val

	if monthlyLimit > 0 && current >= int64(monthlyLimit) {
		slog.Info("brave_api: monthly cap reached, skip",
			slog.Int64("current", current),
			slog.Int("limit", monthlyLimit),
		)
		return false
	}

	// Under budget: increment the counter.
	newVal, err := braveAPIRedisClient.Incr(ctx, key).Result()
	if err != nil {
		slog.Warn("brave_api: Redis INCR error, fail-closed", slog.Any("error", err))
		return false
	}

	// Set TTL on first INCR of the month (~35 days).
	if newVal == 1 {
		if expErr := braveAPIRedisClient.Expire(ctx, key, 35*24*time.Hour).Err(); expErr != nil {
			slog.Warn("brave_api: Redis EXPIRE error (non-fatal)", slog.Any("error", expErr))
		}
	}

	// Export the monthly gauge for Prometheus alert rule.
	if reg != nil {
		reg.Gauge(MetricBraveAPIMonthlyCount).Set(float64(newVal))
	}

	slog.Debug("brave_api: cap OK", slog.Int64("count", newVal), slog.Int("limit", monthlyLimit))
	return true
}
