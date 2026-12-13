package engine

// Pipeline dedup + filter + limit helpers. These functions shape the
// candidate pool before and during the rerank stage — cutting duplicates,
// applying score floors, dropping non-informational domains, and
// enforcing fetch-size caps.

import (
	"log/slog"

	"github.com/anatolykoptev/go-engine/search"
)

// filterNonContentDomains drops results whose host matches any blacklisted
// domain suffix. Applied before URL dedup so non-content sites (IMDB,
// Instagram, TikTok, Pinterest, social networks) never waste a CE rerank
// slot or land in LLM context. Nil filter = no-op.
func filterNonContentDomains(results []SearxngResult, filter *DomainFilter) []SearxngResult {
	filtered := FilterByDomain(results, filter)
	if dropped := len(results) - len(filtered); dropped > 0 {
		slog.Info("pipeline: domain blacklist",
			slog.Int("dropped", dropped),
			slog.Int("remaining", len(filtered)),
		)
		AddResearchBlacklistDropped(dropped)
	}
	return filtered
}

// resolveFetchLimits returns the effective maxDomain and maxFetchURLs for the pipeline run.
func resolveFetchLimits(opts PipelineOpts) (maxDomain, maxFetchURLs int) {
	maxDomain = opts.MaxPerDomain
	if maxDomain == 0 {
		maxDomain = 2
	}
	maxFetchURLs = cfg.MaxFetchURLs
	if opts.Depth == "deep" {
		maxDomain = max(maxDomain, deepDomainMin)
		maxFetchURLs = maxFetchURLs * 3 / 2 // ×1.5
	}
	// Board-discovery mode: caller wants many results from the same ATS board
	// host (jobs.lever.co/<org-a>, jobs.lever.co/<org-b>, …). Raise per-domain
	// cap to the full fetch budget so domain dedup never truncates same-host
	// board entries. Also lift the pool cap to ceRerankPoolSize so board results
	// aren't cut before CE has a chance to rerank them.
	// This path is ONLY taken when the caller sets BoardDiscovery=true —
	// normal research queries are unaffected.
	if opts.BoardDiscovery {
		maxDomain = max(maxFetchURLs, ceRerankPoolSize)
		maxFetchURLs = ceRerankPoolSize
	}
	return
}

// resolveTokenBudget returns the effective token budget for the pipeline run.
func resolveTokenBudget(opts PipelineOpts) (maxTokens int, charsPerToken float64) {
	maxTokens, charsPerToken = TokenBudget()
	if opts.ContentLimit > 0 {
		maxTokens = int(float64(opts.ContentLimit) / charsPerToken)
	}
	return
}

// applyScoreFilter filters results by minimum score when configured.
func applyScoreFilter(results []SearxngResult, opts PipelineOpts) []SearxngResult {
	if opts.MinScore <= 0 {
		return results
	}
	minKeep := opts.MinKeep
	if minKeep == 0 {
		minKeep = 3
	}
	return FilterByScore(results, opts.MinScore, minKeep)
}

// ceRerankPoolSize caps the pre-CE candidate pool. CE reranks up to this many
// unique deduped results; downstream steps cut to maxFetchURLs using the
// CE-informed ordering (not the raw WRR order from source fusion).
const ceRerankPoolSize = 25

// deduplicateAndLimitWithOpts adds the includeMedia flag that callers can use
// to skip the non-content domain blacklist on entertainment/celebrity queries
// where IMDB/Instagram/social are legitimate sources.
func deduplicateAndLimitWithOpts(merged []SearxngResult, maxDomain, maxFetchURLs int, includeMedia bool) []SearxngResult {
	// Drop non-informational domains (IMDB, Instagram, TikTok, social) before
	// any downstream work — they waste CE slots and poison LLM context with
	// image/video metadata instead of text. Caller opts out via IncludeMedia.
	if !includeMedia {
		merged = filterNonContentDomains(merged, cfg.ResearchDomainFilter)
	}

	seen := make(map[string]bool, len(merged))
	deduped := make([]SearxngResult, 0, len(merged))
	for _, r := range merged {
		if !seen[r.URL] {
			seen[r.URL] = true
			deduped = append(deduped, r)
		}
	}
	afterURL := len(deduped)
	deduped = search.DedupSnippets(deduped, 0.85)
	top := DedupByDomain(deduped, maxDomain, 0.85)

	// Cap the pool. With CE active: use ceRerankPoolSize (≥ maxFetchURLs) so
	// CE can rescue good candidates that raw WRR placed in the tail. Without
	// CE: cut to maxFetchURLs directly (no point hauling extras through cosine
	// if nothing will use them).
	cap := maxFetchURLs
	if CEAvailable() {
		cap = max(cap, ceRerankPoolSize, ceSnippetPool())
	}
	if len(top) > cap {
		top = top[:cap]
	}

	slog.Info("pipeline: dedup",
		slog.Int("raw", len(merged)),
		slog.Int("after_url", afterURL),
		slog.Int("after_snippet", len(deduped)),
		slog.Int("after_domain", len(top)),
		slog.Int("pool_cap", cap),
	)
	return top
}
