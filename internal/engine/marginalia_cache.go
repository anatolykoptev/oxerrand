package engine

// marginalia_cache.go — Redis-backed response cache for the Marginalia search API.
//
// Injected as DirectConfig.MarginaliaCache. go-engine consults it BEFORE the budget
// gate, so a hit spends no daily budget and issues no upstream request. Entries live
// search.MarginaliaCacheTTL (24h).
//
// Fail-open, the opposite of marginaliaBudget: when Redis is nil or errors, Get reports
// a miss and Set does nothing. A cache outage costs one budgeted upstream request; the
// budget gate stays fail-closed, so an outage can never amplify spend.
//
// Redis client: shares braveAPIRedisClient (same Redis db as the spend caps).

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// marginaliaCacheTimeout bounds each Redis round trip; the interface passes the
// per-source context, which may be near its own deadline.
const marginaliaCacheTimeout = 500 * time.Millisecond

// marginaliaCache implements go-engine's search.MarginaliaCache on Redis.
type marginaliaCache struct{}

// Get returns the cached bytes for key, or (nil, false) on a miss or any Redis error.
func (marginaliaCache) Get(ctx context.Context, key string) ([]byte, bool) {
	if braveAPIRedisClient == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, marginaliaCacheTimeout)
	defer cancel()
	val, err := braveAPIRedisClient.Get(ctx, key).Bytes()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			slog.Warn("marginalia_cache: Redis GET error, treating as miss", slog.Any("error", err))
		}
		return nil, false
	}
	return val, true
}

// Set stores val under key for ttl; errors are logged and dropped.
func (marginaliaCache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) {
	if braveAPIRedisClient == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, marginaliaCacheTimeout)
	defer cancel()
	if err := braveAPIRedisClient.Set(ctx, key, val, ttl).Err(); err != nil {
		slog.Warn("marginalia_cache: Redis SET error, entry dropped", slog.Any("error", err))
	}
}
