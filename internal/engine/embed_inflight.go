package engine

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

const (
	// defaultEmbedMaxInflightTexts bounds snippet texts being embedded at once
	// across every pipeline in the process. 64 is the old effective maximum:
	// 4 concurrent queries x (embedBatchCap+1) texts, which the ARM e5-large
	// embedder handles; ~104 texts in flight is documented to saturate it.
	defaultEmbedMaxInflightTexts = 64
	// embedAcquireWait caps how long a pipeline waits for embed capacity
	// (on top of the caller's own deadline) before skipping the embed.
	embedAcquireWait = 5 * time.Second
)

var (
	embedSemMu   sync.Mutex
	embedSem     *semaphore.Weighted
	embedSemSize int64
)

// embedInflightLimit is the configured process-wide embed-text budget.
func embedInflightLimit() int64 {
	n := cfg.EmbedMaxInflightTexts
	if n <= 0 {
		n = defaultEmbedMaxInflightTexts
	}
	return int64(n)
}

// embedBounded embeds texts in chunks of at most the in-flight budget, each
// chunk holding its own slots only while it runs, and returns the vectors in
// input order. busy=true means capacity never came for some chunk (ctx or
// embedAcquireWait expired): the whole batch is abandoned and the caller skips
// the embed. A single call never has more than the budget in flight.
func embedBounded(ctx context.Context, texts []string) (vecs [][]float32, busy bool, err error) {
	limit := int(embedInflightLimit())
	vecs = make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += limit {
		chunk := texts[start:min(start+limit, len(texts))]
		got, chunkBusy, cerr := embedChunk(ctx, chunk)
		if chunkBusy {
			return nil, true, nil
		}
		if cerr != nil {
			return nil, false, cerr
		}
		vecs = append(vecs, got...)
	}
	return vecs, false, nil
}

// embedChunk reserves len(chunk) slots, embeds, and releases via defer so a
// panic in the embedder cannot leak capacity.
func embedChunk(ctx context.Context, chunk []string) (vecs [][]float32, busy bool, err error) {
	sem := embedSemaphore()
	wctx, cancel := context.WithTimeout(ctx, embedAcquireWait)
	defer cancel()
	w := int64(len(chunk))
	if aerr := sem.Acquire(wctx, w); aerr != nil {
		return nil, true, nil
	}
	defer sem.Release(w)
	vecs, err = EmbedBatch(ctx, chunk)
	return vecs, false, err
}

// embedSemaphore returns the process-wide semaphore for the current budget.
func embedSemaphore() *semaphore.Weighted {
	limit := embedInflightLimit()
	embedSemMu.Lock()
	defer embedSemMu.Unlock()
	if embedSem == nil || embedSemSize != limit {
		embedSem, embedSemSize = semaphore.NewWeighted(limit), limit
	}
	return embedSem
}
