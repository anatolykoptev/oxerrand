package engine

// pipeline_dedup_shared.go — shared dedup utilities used by both raw_web_search
// and research paths. Extracted from tool_raw_search.go:dedupByURL to eliminate
// the duplication between the two tool paths.

// DedupByURL removes duplicate results by URL, keeping the highest-scored
// copy. This prevents the same page from appearing twice when multiple sources
// (e.g. GitHub search + SERP) return the same URL. Results with empty URL are
// kept as-is (they are not dedupable).
//
// Used by:
//   - raw_web_search (tool_raw_search.go) — post-merge dedup
//   - research pipeline (pipeline_dedup.go) — via deduplicateAndLimitWithOpts
func DedupByURL(results []SearxngResult) []SearxngResult {
	if len(results) <= 1 {
		return results
	}
	// First pass: find the best score per URL.
	best := make(map[string]float64, len(results))
	for _, r := range results {
		if r.URL == "" {
			continue
		}
		if s, ok := best[r.URL]; !ok || r.Score > s {
			best[r.URL] = r.Score
		}
	}
	// Second pass: keep only results whose score matches the best for their URL.
	seen := make(map[string]bool, len(best))
	out := make([]SearxngResult, 0, len(results))
	for _, r := range results {
		if r.URL == "" {
			out = append(out, r)
			continue
		}
		if seen[r.URL] {
			continue
		}
		if r.Score >= best[r.URL] {
			seen[r.URL] = true
			out = append(out, r)
		}
	}
	return out
}
