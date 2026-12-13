package engine

import (
	"context"
	"sync"

	"github.com/anatolykoptev/go-kit/embed"
)

// embedCacheLRU is a process-local in-memory cache for embed results, keyed
// by the deterministic key go-kit/embed computes (hash of model + dim +
// prefixes + text). Lives behind the embed.Cache interface so embed.Client
// shorts the backend call when a hit lands.
//
// Why in-memory and not Redis L2: every embed/Set call serializes []float32
// → 4N bytes (1024-dim model = 4KB per entry). At 5000 entries that is 20MB
// of process RAM, dwarfed by the embed-server itself. Redis would add a
// network round-trip on every cache miss inside a hot loop, and the search
// pipeline already L1-caches snippet vectors per-URL elsewhere. This cache
// targets duplicate query embeddings, which are highly skewed (Zipfian).
type embedCacheLRU struct {
	mu      sync.Mutex
	items   map[string][]float32
	order   []string // insertion order for FIFO eviction
	maxSize int
}

func newEmbedCache(maxSize int) *embedCacheLRU {
	if maxSize <= 0 {
		maxSize = 1024
	}
	return &embedCacheLRU{
		items:   make(map[string][]float32, maxSize),
		order:   make([]string, 0, maxSize),
		maxSize: maxSize,
	}
}

// Get implements embed.Cache.
func (c *embedCacheLRU) Get(_ context.Context, key string) ([]float32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.items[key]
	return v, ok
}

// Set implements embed.Cache.
func (c *embedCacheLRU) Set(_ context.Context, key string, vector []float32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.items[key]; exists {
		return
	}
	if len(c.order) >= c.maxSize {
		// Evict oldest.
		evict := c.order[0]
		c.order = c.order[1:]
		delete(c.items, evict)
	}
	// Defensive copy: callers may reuse the backing slice.
	v := make([]float32, len(vector))
	copy(v, vector)
	c.items[key] = v
	c.order = append(c.order, key)
}

// Compile-time check.
var _ embed.Cache = (*embedCacheLRU)(nil)
