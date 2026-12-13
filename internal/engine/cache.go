package engine

import (
	"context"
	"encoding/json"
	"time"

	"github.com/anatolykoptev/go-kit/cache"
)

// CacheTTL controls how long results stay cached.
var CacheTTL = 15 * time.Minute

// JobDetailsTTL controls how long job details stay cached (they rarely change).
var JobDetailsTTL = 24 * time.Hour

// cacheInst is the singleton cache instance.
var cacheInst *cache.Cache

// InitCache sets up the 2-tier cache. Call after Init().
// redisURL can be empty to disable L2. ctx is accepted for API compatibility.
func InitCache(_ context.Context, redisURL string, ttl time.Duration, maxEntries int, _ time.Duration) {
	CacheTTL = ttl
	cacheInst = cache.New(cache.Config{
		RedisURL:      redisURL,
		Prefix:        "gs:",
		L1MaxItems:    maxEntries,
		L1TTL:         ttl,
		L2TTL:         ttl,
		JitterPercent: 0.1,
	})
}

// CacheKey builds a deterministic cache key from parts.
func CacheKey(parts ...string) string {
	return cache.Key(parts...)
}

// CacheGet tries L1, then L2. On L2 hit, populates L1.
func CacheGet(ctx context.Context, key string) (SmartSearchOutput, bool) {
	if cacheInst == nil {
		return SmartSearchOutput{}, false
	}
	data, ok := cacheInst.Get(ctx, key)
	if !ok {
		return SmartSearchOutput{}, false
	}
	var out SmartSearchOutput
	if json.Unmarshal(data, &out) != nil {
		return SmartSearchOutput{}, false
	}
	return out, true
}

// CacheSet stores value in both L1 and L2.
func CacheSet(ctx context.Context, key string, value SmartSearchOutput) {
	if cacheInst == nil {
		return
	}
	data, err := json.Marshal(value)
	if err != nil {
		return
	}
	cacheInst.Set(ctx, key, data)
}

// CacheStats returns current cache hit/miss counters.
func CacheStats() (hits, misses int64) {
	if cacheInst == nil {
		return 0, 0
	}
	s := cacheInst.Stats()
	return s.L1Hits + s.L2Hits, s.L1Misses + s.L2Misses
}

// CacheGetJobDetails retrieves cached job details by URL.
func CacheGetJobDetails(ctx context.Context, jobURL string) (string, bool) {
	if cacheInst == nil {
		return "", false
	}
	key := cache.Key("jd", jobURL)
	data, ok := cacheInst.Get(ctx, key)
	if !ok {
		return "", false
	}
	return string(data), true
}

// CacheSetJobDetails stores job details by URL.
func CacheSetJobDetails(ctx context.Context, jobURL, details string) {
	if cacheInst == nil {
		return
	}
	key := cache.Key("jd", jobURL)
	cacheInst.SetWithTTL(ctx, key, []byte(details), JobDetailsTTL)
}

// ContentCacheTTL controls how long fetched URL content stays cached.
var ContentCacheTTL = 30 * time.Minute

// ContentCacheGet retrieves cached page content by URL.
func ContentCacheGet(ctx context.Context, url string) (string, bool) {
	if cacheInst == nil {
		return "", false
	}
	key := cache.Key("uc", url)
	data, ok := cacheInst.Get(ctx, key)
	if !ok {
		return "", false
	}
	return string(data), true
}

// ContentCacheSet stores fetched page content by URL.
func ContentCacheSet(ctx context.Context, url, content string) {
	if cacheInst == nil || content == "" {
		return
	}
	key := cache.Key("uc", url)
	cacheInst.SetWithTTL(ctx, key, []byte(content), ContentCacheTTL)
}

// CacheGetOrLoadJSON retrieves a typed value from cache, calling loader on miss.
// Concurrent loaders for the same key are deduplicated (singleflight).
func CacheGetOrLoadJSON[T any](ctx context.Context, key string, loader func(context.Context) (T, error)) (T, error) {
	if cacheInst == nil {
		return loader(ctx)
	}
	return cache.GetOrLoadJSON[T](cacheInst, ctx, key, loader)
}
