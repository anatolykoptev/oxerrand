package engine

// youtube_search_cap.go — Redis-backed daily cap for YouTube Data API search.list calls.
//
// ADR-001 invariants (mirrored from brave_api_cap.go, daily variant):
//  1. Redis cap check BEFORE call (gate runs in sources.SearchYouTube).
//  2. Redis down → fail-closed (returns false, false). An outage must never amplify quota spend.
//  3. INCR counter happens on every allowed call (INCR-first; counter may exceed limit under
//     sustained cap-reached — gate stays correct at newVal>limit, no false-allow possible).
//  4. 0 dailyLimit = unlimited.
//  5. Counter key is per-Pacific-calendar-day (YYYY-MM-DD Pacific); TTL = 24h for automatic
//     reset aligned to YouTube's quota-reset boundary (Pacific midnight, per Google docs).
//
// Redis client: reuses braveAPIRedisClient (same Redis db8 controlled by REDIS_URL).
// Rationale: sharing one Redis connection pool for all API spend caps reduces resource
// usage and init complexity. Cap isolation is preserved — the Redis keys are distinct:
//   Brave:   "brave:api:count:YYYY-MM"
//   YouTube: "youtube:search:count:YYYY-MM-DD" (Pacific calendar day)
//
// Ordering invariant: InitBraveAPIRedis must be called before the first SearchYouTube
// invocation. config.go initEngine guarantees this by calling InitBraveAPIRedis when
// either BraveAPIKey or YouTubeAPIKey is non-empty.

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// capLocation is the time zone used for daily-bucket key generation.
// YouTube Data API v3 quota resets at Pacific midnight (documented by Google).
// If timezone data is unavailable (scratch containers without tzdata), falls back
// to UTC with a logged warning — the bucket is slightly misaligned but never panics.
var capLocation = func() *time.Location {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		slog.Warn("youtube_search_cap: cannot load America/Los_Angeles timezone, falling back to UTC (bucket may misalign with quota reset)",
			slog.Any("error", err))
		return time.UTC
	}
	return loc
}()

// youtubeSearchCapKey returns the Redis key for the current Pacific-calendar-day search counter.
// Format: youtube:search:count:YYYY-MM-DD (Pacific daily bucket).
// Counter expires after 24h (set on first INCR) for automatic day-boundary reset.
func youtubeSearchCapKey(now time.Time) string {
	d := now.In(capLocation)
	return fmt.Sprintf("youtube:search:count:%d-%02d-%02d", d.Year(), int(d.Month()), d.Day())
}

// YouTubeSearchCheckAndIncrement checks the daily cap BEFORE calling the Data API.
// Returns (allowed, capReached):
//   - allowed=true,  capReached=false → within budget; counter was incremented.
//   - allowed=false, capReached=true  → daily limit hit (newVal>dailyLimit).
//   - allowed=false, capReached=false → Redis unavailable, fail-closed (reason=redis_down).
//
// ADR-001 invariants:
//  1. Redis down → fail-closed (false, false). Quota must not be burned during an outage.
//  2. nil client → fail-closed (false, false). Safety net for misconfiguration / early startup.
//  3. dailyLimit=0 → unlimited (always returns true, false when Redis is up).
//  4. Counter expires after 24h so the next Pacific calendar day starts fresh automatically.
//  5. INCR-first (atomic single-command): counter is incremented unconditionally; gate checks
//     newVal>limit. Counter may exceed limit under sustained cap-reached — that is intentional
//     (shows real attempt count). Gate stays correct: no false-allow is ever possible.
//     "Atomic INCR-first, non-re-entrant serial queue" — not a mutex; not re-entrant-safe.
func YouTubeSearchCheckAndIncrement(ctx context.Context, dailyLimit int) (allowed bool, capReached bool) {
	if braveAPIRedisClient == nil {
		// ADR-001 invariant 2: client nil → fail-closed.
		slog.Debug("youtube_search_cap: Redis nil, fail-closed")
		return false, false
	}

	key := youtubeSearchCapKey(time.Now())

	// INCR-first: increment unconditionally, then decide whether the gate allows.
	// This is atomic at the Redis level — no TOCTOU window between read and write.
	newVal, err := braveAPIRedisClient.Incr(ctx, key).Result()
	if err != nil {
		// Redis INCR error (timeout, connection refused, etc.) → fail-closed.
		slog.Warn("youtube_search_cap: Redis INCR error, fail-closed", slog.Any("error", err))
		return false, false
	}

	// Set TTL on first INCR of the Pacific day (24h → automatic reset at day boundary).
	if newVal == 1 {
		if expErr := braveAPIRedisClient.Expire(ctx, key, 24*time.Hour).Err(); expErr != nil {
			slog.Warn("youtube_search_cap: Redis EXPIRE error (non-fatal)", slog.Any("error", expErr))
		}
	}

	// Export the daily gauge for Prometheus alert rule.
	if reg != nil {
		reg.Gauge(MetricYTSearchDailyCount).Set(float64(newVal))
	}

	if dailyLimit > 0 && newVal > int64(dailyLimit) {
		slog.Info("youtube_search_cap: daily cap reached, skip",
			slog.Int64("count", newVal),
			slog.Int("limit", dailyLimit),
		)
		return false, true
	}

	slog.Debug("youtube_search_cap: cap OK", slog.Int64("count", newVal), slog.Int("limit", dailyLimit))
	return true, false
}
