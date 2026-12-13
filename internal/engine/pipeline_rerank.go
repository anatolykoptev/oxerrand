package engine

// Cosine-based rerank stage of the pipeline. Embeds query + candidate
// snippets, caches snippet vectors across queries, scores by cosine, and
// returns skip/tier decision signals for the downstream gate logic.

import (
	"context"
	"log/slog"
	"sync"

	kitembed "github.com/anatolykoptev/go-kit/embed"
)

// snippetEmbedMaxRunes caps a snippet before embedding (e5 max_tokens=256 anyway).
const snippetEmbedMaxRunes = 400

// snippetEmbedCache caches snippet embeddings by URL to avoid redundant
// embed calls for URLs that appear across different queries.
var snippetEmbedCache sync.Map // url -> []float32

// embedBatchCap bounds the number of result passages sent to the ARM embed
// server per query. Brave render escalation can yield 20-25 docs from a
// 300KB SERP; without this cap, 4 concurrent research queries send ~100
// texts simultaneously to the e5-large ARM embedder, saturating it and
// causing context-deadline failures (~2m27s).
//
// Normal (non-escalation) queries produce ≤12 docs after domain dedup
// (DDG ~10 + Startpage ~10 → dedup + maxDomain=2 + maxFetch=8), so this
// cap is inert for them. Invariant: embedBatchCap ≥ normal post-dedup
// result count (12), so non-escalation behaviour is byte-identical.
//
// Under 4 concurrent queries: 4 × (embedBatchCap+1) = 4×16 = 64 texts
// (vs the pre-fix 4×26 = 104). e5-large on ARM 4-core Neoverse-N1 handles
// this without context-deadline failure.
//
// Re-evaluate when the embed server is upgraded to a GPU or multi-worker
// setup, or when the typical non-escalation result count approaches 15.
//
// With the CE available the cap rises to ceSnippetPool: the CE pool needs a
// cosine vector per candidate (fallback + MMR), and embedBatchCap=15 was the
// cut that held the production pool at 14-15 docs. Embed cache hits are free,
// so the extra texts per query are the uncached tail only.
const embedBatchCap = 15

// embedBatchLimit is the number of snippets embedded per query.
func embedBatchLimit() int {
	if CEAvailable() {
		return max(embedBatchCap, ceSnippetPool())
	}
	return embedBatchCap
}

// embedAndRerank embeds query + snippets and reranks by cosine similarity.
// Returns scored results, skip decision, snippet embeddings (for MMR), and
// the query vector (for MathReranker fallback when CE is unavailable).
func embedAndRerank(ctx context.Context, query string, results []SearxngResult) ([]ScoredResult, SkipDecision, map[string][]float32, []float32) {
	// Cap passages before touching the embed server. Brave render escalation
	// inflates result counts to 20-25; cap to embedBatchCap so concurrent
	// queries don't saturate the ARM embedder. Non-escalation queries are
	// unaffected (they produce ≤12 docs after dedup, well below the cap).
	if limit := embedBatchLimit(); len(results) > limit {
		results = results[:limit]
	}

	if !EmbedderAvailable() || len(results) == 0 {
		return originalOrderResult(results, "no-embedder")
	}

	// Check cache: split into cached and uncached.
	embeddings, uncachedTexts, uncachedURLs := splitCachedEmbeddings(results)

	// Always embed the query (not cacheable).
	textsToEmbed := []string{kitembed.E5QueryPrefix + query}
	textsToEmbed = append(textsToEmbed, uncachedTexts...)

	totalChars := 0
	for _, t := range textsToEmbed {
		totalChars += len(t)
	}
	slog.Info("rerank: embed batch", slog.Int("texts", len(textsToEmbed)), slog.Int("total_chars", totalChars))

	// Bound embed work across all pipelines: the CE pool is 24 wide, but the
	// embedder must not see more than the configured texts in flight.
	vecs, busy, err := embedBounded(ctx, textsToEmbed)
	if busy {
		slog.Warn("pipeline: embed capacity wait expired, using original order",
			slog.Int("texts", len(textsToEmbed)))
		return originalOrderResult(results, "embed-busy")
	}
	if err != nil {
		slog.Warn("pipeline: embed failed, using original order", slog.Any("error", err))
		return originalOrderResult(results, "embed-error")
	}

	queryVec := vecs[0]

	// Store new embeddings in cache.
	for i, url := range uncachedURLs {
		vec := vecs[i+1] // +1 because [0] is query
		embeddings[url] = vec
		snippetEmbedCache.Store(url, vec)
	}

	// Log cache stats.
	cached := len(results) - len(uncachedURLs)
	if cached > 0 {
		slog.Info("rerank: embed cache",
			slog.Int("cached", cached),
			slog.Int("computed", len(uncachedURLs)),
			slog.Int("total", len(results)))
	}

	scored := RerankByEmbedding(queryVec, results, embeddings)
	decision := ShouldSkipLLM(scored)
	return scored, decision, embeddings, queryVec
}

// originalOrderResult is the embedAndRerank degrade result: results kept in
// their original order, no skip, no embeddings.
func originalOrderResult(results []SearxngResult, reason string) ([]ScoredResult, SkipDecision, map[string][]float32, []float32) {
	scored := make([]ScoredResult, len(results))
	for i, r := range results {
		scored[i] = ScoredResult{SearxngResult: r}
	}
	return scored, SkipDecision{Skip: false, Reason: reason}, nil, nil
}

// splitCachedEmbeddings returns the cached embeddings by URL plus the passage
// texts and URLs that still need embedding, in results order.
func splitCachedEmbeddings(results []SearxngResult) (embeddings map[string][]float32, uncachedTexts, uncachedURLs []string) {
	embeddings = make(map[string][]float32, len(results))
	for _, r := range results {
		if cached, ok := snippetEmbedCache.Load(r.URL); ok {
			embeddings[r.URL] = cached.([]float32)
			continue
		}
		snippet := r.Title
		if r.Content != "" {
			snippet += " " + r.Content
		}
		// Truncate long snippets to reduce embed latency (e5 max_tokens=256 anyway).
		if rs := []rune(snippet); len(rs) > snippetEmbedMaxRunes {
			snippet = string(rs[:snippetEmbedMaxRunes])
		}
		uncachedTexts = append(uncachedTexts, kitembed.E5PassagePrefix+snippet)
		uncachedURLs = append(uncachedURLs, r.URL)
	}
	return embeddings, uncachedTexts, uncachedURLs
}
