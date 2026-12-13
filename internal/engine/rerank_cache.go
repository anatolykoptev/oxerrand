package engine

import (
	"context"
	"sync"

	"github.com/anatolykoptev/go-kit/rerank"
)

// rerankCacheLRU is a process-local cache for CE-rerank scores keyed by
// (model, query, doc.Text). Same shape as embedCacheLRU but stores a single
// float32 instead of a vector — much cheaper per entry.
//
// Why useful: pipeline often reranks the same {query, snippet} pairs across
// the snippet and fulltext stages within a single search, and across very
// similar follow-up queries (e.g. result deduplication, paginated digs).
// Each cache hit saves a CE inference (~1.84s avg per metrics).
type rerankCacheLRU struct {
	mu      sync.Mutex
	items   map[string]float32
	order   []string
	maxSize int
}

func newRerankCache(maxSize int) *rerankCacheLRU {
	if maxSize <= 0 {
		maxSize = 4096
	}
	return &rerankCacheLRU{
		items:   make(map[string]float32, maxSize),
		order:   make([]string, 0, maxSize),
		maxSize: maxSize,
	}
}

// Get implements rerank.Cache.
func (c *rerankCacheLRU) Get(_ context.Context, key string) (float32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.items[key]
	return v, ok
}

// Set implements rerank.Cache.
func (c *rerankCacheLRU) Set(_ context.Context, key string, score float32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.items[key]; exists {
		return
	}
	if len(c.order) >= c.maxSize {
		evict := c.order[0]
		c.order = c.order[1:]
		delete(c.items, evict)
	}
	c.items[key] = score
	c.order = append(c.order, key)
}

var _ rerank.Cache = (*rerankCacheLRU)(nil)
