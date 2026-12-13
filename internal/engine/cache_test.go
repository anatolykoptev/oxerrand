package engine

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestCacheKey(t *testing.T) {
	t.Run("deterministic", func(t *testing.T) {
		k1 := CacheKey("smart_search", "golang context")
		k2 := CacheKey("smart_search", "golang context")
		if k1 != k2 {
			t.Errorf("CacheKey not deterministic: %q != %q", k1, k2)
		}
	})

	t.Run("different inputs differ", func(t *testing.T) {
		k1 := CacheKey("smart_search", "golang")
		k2 := CacheKey("smart_search", "python")
		if k1 == k2 {
			t.Errorf("different inputs produced same key: %q", k1)
		}
	})

	t.Run("non-empty", func(t *testing.T) {
		k := CacheKey("test")
		if len(k) == 0 {
			t.Error("expected non-empty key")
		}
	})
}

func TestCacheGetSet(t *testing.T) {
	InitCache(context.Background(), "", 1*time.Minute, 100, 5*time.Minute)
	defer cacheInst.Close()

	ctx := context.Background()
	key := CacheKey("test", "round-trip")

	// Miss
	_, ok := CacheGet(ctx, key)
	if ok {
		t.Error("expected cache miss on empty cache")
	}

	// Set
	val := SmartSearchOutput{Query: "test", Answer: "hello"}
	CacheSet(ctx, key, val)

	// Hit
	got, ok := CacheGet(ctx, key)
	if !ok {
		t.Fatal("expected cache hit after set")
	}
	if got.Answer != "hello" {
		t.Errorf("got answer %q, want %q", got.Answer, "hello")
	}
}

func TestCacheExpiration(t *testing.T) {
	InitCache(context.Background(), "", 1*time.Millisecond, 100, 5*time.Minute)
	defer cacheInst.Close()

	ctx := context.Background()
	key := CacheKey("test", "expiry")

	CacheSet(ctx, key, SmartSearchOutput{Answer: "temp"})
	time.Sleep(5 * time.Millisecond)

	_, ok := CacheGet(ctx, key)
	if ok {
		t.Error("expected cache miss after TTL expiry")
	}
}

func TestCacheEviction(t *testing.T) {
	InitCache(context.Background(), "", 1*time.Minute, 3, 5*time.Minute)
	defer cacheInst.Close()

	ctx := context.Background()

	for i := 0; i < 5; i++ {
		key := CacheKey("evict", fmt.Sprintf("item-%d", i))
		CacheSet(ctx, key, SmartSearchOutput{Answer: fmt.Sprintf("v%d", i)})
	}

	hitCount := 0
	for i := 0; i < 5; i++ {
		key := CacheKey("evict", fmt.Sprintf("item-%d", i))
		if _, ok := CacheGet(ctx, key); ok {
			hitCount++
		}
	}
	if hitCount > 3 {
		t.Errorf("expected at most 3 entries after eviction, got %d", hitCount)
	}
}

func TestCacheStats(t *testing.T) {
	InitCache(context.Background(), "", 1*time.Minute, 100, 5*time.Minute)
	defer cacheInst.Close()

	ctx := context.Background()
	key := CacheKey("stats", "test")

	hitsBefore, missesBefore := CacheStats()

	// Miss
	CacheGet(ctx, key)
	_, missesAfter := CacheStats()
	if missesAfter <= missesBefore {
		t.Errorf("misses did not increase: before=%d, after=%d", missesBefore, missesAfter)
	}

	// Set and hit
	CacheSet(ctx, key, SmartSearchOutput{Answer: "x"})
	CacheGet(ctx, key)

	hitsAfter, _ := CacheStats()
	if hitsAfter <= hitsBefore {
		t.Errorf("hits did not increase: before=%d, after=%d", hitsBefore, hitsAfter)
	}
}

func TestContentCache_SetGet(t *testing.T) {
	InitCache(context.Background(), "", 15*time.Minute, 100, 0)
	ctx := context.Background()

	ContentCacheSet(ctx, "https://example.com/page", "cached content")
	content, ok := ContentCacheGet(ctx, "https://example.com/page")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if content != "cached content" {
		t.Errorf("got %q, want %q", content, "cached content")
	}

	_, ok = ContentCacheGet(ctx, "https://example.com/other")
	if ok {
		t.Fatal("expected cache miss")
	}
}

func TestCacheJobDetails(t *testing.T) {
	InitCache(context.Background(), "", 1*time.Minute, 100, 5*time.Minute)
	defer cacheInst.Close()

	ctx := context.Background()

	_, ok := CacheGetJobDetails(ctx, "https://example.com/job/1")
	if ok {
		t.Error("expected miss on empty cache")
	}

	CacheSetJobDetails(ctx, "https://example.com/job/1", "Go Developer at ACME")
	got, ok := CacheGetJobDetails(ctx, "https://example.com/job/1")
	if !ok {
		t.Fatal("expected hit after set")
	}
	if got != "Go Developer at ACME" {
		t.Errorf("got %q, want %q", got, "Go Developer at ACME")
	}
}

func TestCacheGetOrLoadJSON(t *testing.T) {
	InitCache(context.Background(), "", 1*time.Minute, 100, 5*time.Minute)
	defer cacheInst.Close()

	ctx := context.Background()
	key := CacheKey("loader", "test")

	calls := 0
	loader := func(context.Context) (int, error) {
		calls++
		return 42, nil
	}

	val, err := CacheGetOrLoadJSON(ctx, key, loader)
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	if val != 42 {
		t.Errorf("first val = %d, want 42", val)
	}
	if calls != 1 {
		t.Errorf("loader called %d times after first call, want 1", calls)
	}

	val, err = CacheGetOrLoadJSON(ctx, key, loader)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if val != 42 {
		t.Errorf("second val = %d, want 42", val)
	}
	if calls != 1 {
		t.Errorf("loader called %d times after cache hit, want 1", calls)
	}
}
