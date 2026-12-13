package engine

// pipeline_degrade.go — graceful degradation bundle assembly.
//
// When the pipeline cannot produce a synthesized answer (LLM chain exhausted
// or returned empty, OR reranker scored all docs at ≤ 0), it falls through
// to buildDegradedBundle instead of returning an empty / sentinel string.
//
// Contract for callers:
//   - LLMSkipped == true  → output is a degraded bundle, not a synthesized answer
//   - DegradeReason       → machine-readable cause ("rerank_scored_zero", "llm_unavailable", "llm_empty")
//   - Answer              → "⚠️ …" header + numbered markdown of gathered sources
//   - Sources             → populated from the pre-filter docs (never nil when docs existed)
//
// Happy path (successful synthesis) is not affected — buildDegradedBundle is
// only called on the two failure branches in runSearchPipeline / runLLM.

import (
	"fmt"
	"strings"
)

const (
	degradedHeaderRerank  = "> ⚠️ Reranker scored all results below threshold — raw research material below (reranker degraded or OOD query)"
	degradedHeaderLLM     = "> ⚠️ LLM synthesis unavailable — raw research material below"
	degradedHeaderEmpty   = "> ⚠️ LLM returned empty answer — raw research material below"
	degradedHeaderSources = "> ⚠️ All search sources unavailable — scraper legs were blocked or failed (censorship / DC-IP)"

	degradedSnippetLimit = 600 // max chars of snippet per source in the bundle
)

// buildDegradedBundle assembles a raw markdown document from search results
// when the pipeline cannot produce a synthesized answer. The result is a
// valid SmartSearchOutput with LLMSkipped=true and populated Sources so the
// caller has usable material.
//
// reason is a machine-readable tag written into DegradeReason:
//   - "rerank_scored_zero" — CE gate rejected all docs
//   - "llm_unavailable"   — LLM chain error / unavailable
//   - "llm_empty"         — LLM chain ok but returned empty answer
//   - "sources_failed"    — all direct scraper legs blocked (censorship / DC-IP)
func buildDegradedBundle(query string, results []SearxngResult, reason string) SmartSearchOutput {
	header := degradedHeaderLLM
	switch reason {
	case "rerank_scored_zero":
		header = degradedHeaderRerank
	case "llm_empty":
		header = degradedHeaderEmpty
	case DegradeReasonSourcesFailed:
		header = degradedHeaderSources
	}

	var sb strings.Builder
	sb.WriteString(header)
	sb.WriteString("\n\n")
	fmt.Fprintf(&sb, "**Query:** %s\n\n", query)

	var sources []SourceItem
	for i, r := range results {
		title := cleanSnippet(cleanAspectText(r.Title))
		snippet := cleanSnippet(sanitizeSnippetText(r.Content))
		if len([]rune(snippet)) > degradedSnippetLimit {
			rs := []rune(snippet)
			snippet = string(rs[:degradedSnippetLimit]) + "…"
		}

		sources = append(sources, SourceItem{
			Index:   i + 1,
			Title:   title,
			URL:     r.URL,
			Snippet: snippet,
		})

		fmt.Fprintf(&sb, "### [%d] %s\n", i+1, title)
		fmt.Fprintf(&sb, "**URL:** %s\n\n", r.URL)
		if snippet != "" {
			sb.WriteString(snippet)
			sb.WriteString("\n\n")
		}
		sb.WriteString("---\n\n")
	}

	return SmartSearchOutput{
		Query:         query,
		Answer:        sb.String(),
		Sources:       sources,
		LLMSkipped:    true,
		DegradeReason: reason,
	}
}
